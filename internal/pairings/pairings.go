// Package pairings keeps the relay's pairings (pairings.json), one-time
// pairing codes (memory only) and the pairing rate limits. A pairing is one
// client with one agent.
package pairings

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	TokenPrefix = "agw_"
	CodeTTL     = 5 * time.Minute

	// codeMemory is how long used and expired codes are remembered, so the
	// log can say why a code was refused. Codes are never written to disk.
	codeMemory    = time.Hour
	lastSeenFlush = time.Minute
	maxFrom       = 64
)

var (
	ErrNotFound = errors.New("no pairing with that ID")
	// ErrBadCode is all a client is ever told about a refused code.
	ErrBadCode     = errors.New("pairing code is wrong, used or expired")
	ErrRateLimited = errors.New("too many pairing attempts; try again shortly")
)

// Pairing is one record in pairings.json.
type Pairing struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent"`
	From        string    `json:"from,omitempty"` // the client's own label; not unique
	TokenSHA256 string    `json:"token_sha256"`
	PairedAt    time.Time `json:"paired_at"`
	LastSeen    time.Time `json:"last_seen,omitzero"`
}

// Label is how a pairing is shown in logs: "7k2q (macbook)".
func (p Pairing) Label() string {
	if p.From == "" {
		return p.ID
	}
	return p.ID + " (" + p.From + ")"
}

type file struct {
	Version  int       `json:"version"`
	Pairings []Pairing `json:"pairings"`
}

type pending struct {
	id      string
	agent   string
	expires time.Time
	usedAt  time.Time
	pairing Pairing
	done    chan struct{} // closed when redeemed
}

// PairCode is a newly issued one-time code.
type PairCode struct {
	ID      string // for Wait; not secret, never accepted as a code
	Code    string // formatted XXXXX-XXXXX
	Agent   string
	Expires time.Time
}

// CodeError is a refused code with the real reason, for the relay's log.
// errors.Is(err, ErrBadCode) holds; clients only ever see ErrBadCode.
type CodeError struct{ Reason string }

func (e *CodeError) Error() string { return "pairing code " + e.Reason }
func (e *CodeError) Unwrap() error { return ErrBadCode }

// Store is safe for concurrent use. Only the running relay (or an offline CLI
// command when the relay is down) should hold one for a given file.
type Store struct {
	path string
	now  func() time.Time

	mu       sync.Mutex
	pairings []Pairing
	codes    map[string]*pending // normalised code -> pairing, live or remembered
	byID     map[string]*pending
	flushed  map[string]time.Time
	dirty    bool
	limiter  *Limiter
}

// Open loads path, or starts empty if it doesn't exist.
func Open(path string) (*Store, error) {
	s := &Store{
		path:    path,
		now:     time.Now,
		codes:   map[string]*pending{},
		byID:    map[string]*pending{},
		flushed: map[string]time.Time{},
		limiter: NewLimiter(5, 30, time.Minute),
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, err
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported version %d", path, f.Version)
	}
	s.pairings = f.Pairings
	return s, nil
}

// List returns a copy of the pairings, by agent and then by age.
func (s *Store) List() []Pairing {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Pairing(nil), s.pairings...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].PairedAt.Before(out[j].PairedAt)
	})
	return out
}

// NewCode creates a one-time code that pairs a client with agent. The caller
// checks that the agent exists.
func (s *Store) NewCode(agent string) (PairCode, error) {
	if agent == "" {
		return PairCode{}, errors.New("a pairing needs an agent")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	raw := make([]byte, 10)
	if _, err := rand.Read(raw); err != nil {
		return PairCode{}, err
	}
	code := make([]byte, 10)
	for i, b := range raw {
		code[i] = crockford[b&31]
	}
	idRaw := make([]byte, 8)
	if _, err := rand.Read(idRaw); err != nil {
		return PairCode{}, err
	}
	p := &pending{id: "p_" + hex.EncodeToString(idRaw), agent: agent, expires: s.now().Add(CodeTTL), done: make(chan struct{})}
	s.codes[string(code)] = p
	s.byID[p.id] = p
	return PairCode{ID: p.id, Code: string(code[:5]) + "-" + string(code[5:]), Agent: agent, Expires: p.expires}, nil
}

// Pending reports whether any code is waiting to be redeemed. The public
// /pair endpoint only answers while one is.
func (s *Store) Pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, p := range s.codes {
		if p.usedAt.IsZero() && !now.After(p.expires) {
			return true
		}
	}
	return false
}

// Wait blocks until the code with this id is redeemed (returning the new
// pairing), it expires, or ctx ends.
func (s *Store) Wait(ctx context.Context, id string) (Pairing, error) {
	s.mu.Lock()
	p := s.byID[id]
	s.mu.Unlock()
	if p == nil {
		return Pairing{}, errors.New("no such pairing code")
	}
	timer := time.NewTimer(p.expires.Sub(s.now()))
	defer timer.Stop()
	select {
	case <-p.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		return p.pairing, nil
	case <-timer.C:
		// The timer and done can be ready together (a Wait that starts after
		// the expiry time, for a code that was redeemed in time): paired wins.
		select {
		case <-p.done:
			s.mu.Lock()
			defer s.mu.Unlock()
			return p.pairing, nil
		default:
		}
		return Pairing{}, &CodeError{Reason: "expired before it was used"}
	case <-ctx.Done():
		return Pairing{}, ctx.Err()
	}
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// normaliseCode upper-cases, drops hyphens and spaces, and maps the Crockford
// look-alikes (O→0, I/L→1).
func normaliseCode(c string) string {
	r := strings.NewReplacer("-", "", " ", "", "O", "0", "I", "1", "L", "1")
	return r.Replace(strings.ToUpper(c))
}

// CleanFrom makes a client's label safe to show: printable characters only,
// trimmed, at most 64 characters.
func CleanFrom(from string) string {
	from = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, from)
	from = strings.Join(strings.Fields(from), " ")
	if r := []rune(from); len(r) > maxFrom {
		from = string(r[:maxFrom])
	}
	return from
}

// Redeem swaps a code for a new pairing and its token. from is the client's
// label for itself; remote identifies it for rate limiting (an IP address).
func (s *Store) Redeem(code, from, remote string) (token string, p Pairing, err error) {
	now := s.now()
	if !s.limiter.Allow(remote, now) {
		return "", Pairing{}, ErrRateLimited
	}
	defer func() {
		if err == nil {
			s.limiter.Refund(remote, now) // only failed attempts count
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	pc, ok := s.codes[normaliseCode(code)]
	switch {
	case !ok:
		return "", Pairing{}, &CodeError{Reason: "is unknown"}
	case !pc.usedAt.IsZero():
		return "", Pairing{}, &CodeError{Reason: fmt.Sprintf("was already used by pairing %s %s ago", pc.pairing.Label(), ago(now.Sub(pc.usedAt)))}
	case now.After(pc.expires):
		return "", Pairing{}, &CodeError{Reason: fmt.Sprintf("expired %s ago", ago(now.Sub(pc.expires)))}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", Pairing{}, err
	}
	token = TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	id, err := s.newIDLocked()
	if err != nil {
		return "", Pairing{}, err
	}
	p = Pairing{
		ID:          id,
		Agent:       pc.agent,
		From:        CleanFrom(from),
		TokenSHA256: hashToken(token),
		PairedAt:    now.UTC().Truncate(time.Second),
	}
	s.pairings = append(s.pairings, p)
	if err := s.saveLocked(); err != nil {
		s.pairings = s.pairings[:len(s.pairings)-1]
		return "", Pairing{}, err
	}
	pc.usedAt, pc.pairing = now, p
	close(pc.done)
	return token, p, nil
}

const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// newIDLocked makes a short ID people can type: four Crockford characters,
// unique among the current pairings.
func (s *Store) newIDLocked() (string, error) {
	for range 100 {
		raw := make([]byte, 4)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		id := make([]byte, 4)
		for i, b := range raw {
			id[i] = idAlphabet[b&31]
		}
		if s.indexLocked(string(id)) < 0 {
			return string(id), nil
		}
	}
	return "", errors.New("couldn't find a free pairing ID")
}

// Authenticate returns the pairing that owns token and records it as seen.
func (s *Store) Authenticate(token string) (Pairing, bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return Pairing{}, false
	}
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pairings {
		if matchHash(s.pairings[i].TokenSHA256, h) {
			now := s.now().UTC().Truncate(time.Second)
			s.pairings[i].LastSeen = now
			s.dirty = true
			if now.Sub(s.flushed[s.pairings[i].ID]) >= lastSeenFlush {
				s.flushed[s.pairings[i].ID] = now
				_ = s.saveLocked()
			}
			return s.pairings[i], true
		}
	}
	return Pairing{}, false
}

// Revoke removes the pairing with this ID and returns it.
func (s *Store) Revoke(id string) (Pairing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeLocked(s.indexLocked(strings.ToLower(strings.TrimSpace(id))))
}

// Unpair removes the pairing that owns token: a client unpairing itself.
func (s *Store) Unpair(token string) (Pairing, error) {
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pairings {
		if matchHash(s.pairings[i].TokenSHA256, h) {
			return s.removeLocked(i)
		}
	}
	return Pairing{}, ErrNotFound
}

// Exists reports whether a pairing with this ID is still present. The relay
// re-checks it once a new connection is tracked, closing the race with a
// revoke that lands between authentication and tracking.
func (s *Store) Exists(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.indexLocked(id) >= 0
}

func (s *Store) removeLocked(i int) (Pairing, error) {
	if i < 0 {
		return Pairing{}, ErrNotFound
	}
	p := s.pairings[i]
	s.pairings = append(s.pairings[:i:i], s.pairings[i+1:]...)
	if err := s.saveLocked(); err != nil {
		s.pairings = append(s.pairings[:i], append([]Pairing{p}, s.pairings[i:]...)...)
		return Pairing{}, err
	}
	return p, nil
}

// Flush writes pending last-seen times.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	return s.saveLocked()
}

func (s *Store) indexLocked(id string) int {
	for i, p := range s.pairings {
		if p.ID == id {
			return i
		}
	}
	return -1
}

// expireLocked forgets codes once they've been dead for codeMemory.
func (s *Store) expireLocked() {
	now := s.now()
	for k, p := range s.codes {
		dead := p.expires
		if !p.usedAt.IsZero() {
			dead = p.usedAt
		}
		if now.Sub(dead) > codeMemory {
			delete(s.codes, k)
			delete(s.byID, p.id)
		}
	}
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// saveLocked writes the file atomically: temp file, fsync, rename.
func (s *Store) saveLocked() error {
	ps := s.pairings
	if ps == nil {
		ps = []Pairing{}
	}
	data, err := json.MarshalIndent(file{Version: 1, Pairings: ps}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".pairings-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// matchHash compares two token hashes in constant time.
func matchHash(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
