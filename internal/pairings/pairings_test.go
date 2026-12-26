package pairings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pairings.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)}
	s.now = c.now
	return s, c, path
}

func TestPairAuthenticateRevoke(t *testing.T) {
	s, _, path := newStore(t)
	pc, err := s.NewCode("hermes")
	if err != nil {
		t.Fatal(err)
	}
	code := pc.Code
	if len(code) != 11 || code[5] != '-' || pc.Agent != "hermes" {
		t.Fatalf("code %+v", pc)
	}
	if _, err := s.NewCode(""); err == nil {
		t.Fatal("a code needs an agent")
	}
	// Case and hyphen don't matter; the label is cleaned up.
	token, p, err := s.Redeem(strings.ToLower(strings.ReplaceAll(code, "-", "")), "  Sam's\tMacBook\x07 ", "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, TokenPrefix) || p.Agent != "hermes" || p.From != "Sam's MacBook" || len(p.ID) != 4 {
		t.Fatalf("bad pairing %+v token %q", p, token)
	}
	if p.Label() != p.ID+" (Sam's MacBook)" {
		t.Fatalf("label %q", p.Label())
	}
	// Single use.
	if _, _, err := s.Redeem(code, "x", "1.2.3.4"); !errors.Is(err, ErrBadCode) {
		t.Fatalf("second redeem: %v", err)
	}
	// The file holds the hash, never the token, and is 0600.
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), token) || !strings.Contains(string(data), hashToken(token)) {
		t.Fatal("pairings.json must store only the token hash")
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil || f.Version != 1 || f.Pairings[0].Agent != "hermes" {
		t.Fatalf("file format: %v %+v", err, f)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	// Reopen and authenticate.
	s2, _ := Open(path)
	if got, ok := s2.Authenticate(token); !ok || got.ID != p.ID {
		t.Fatal("token not accepted after reload")
	}
	if _, ok := s2.Authenticate(token + "x"); ok {
		t.Fatal("wrong token accepted")
	}
	if _, ok := s2.Authenticate("nope"); ok {
		t.Fatal("unprefixed token accepted")
	}
	// The same client can pair with the same agent again: a second, separate
	// pairing, with its own ID.
	pc2, _ := s2.NewCode("hermes")
	token2, p2, err := s2.Redeem(pc2.Code, "Sam's MacBook", "1.2.3.4")
	if err != nil || p2.ID == p.ID || len(s2.List()) != 2 {
		t.Fatalf("second pairing: %+v %v", p2, err)
	}
	// Revoking is one pairing at a time, by ID (case doesn't matter).
	if _, err := s2.Revoke(strings.ToUpper(p.ID)); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Authenticate(token); ok {
		t.Fatal("revoked token accepted")
	}
	if _, ok := s2.Authenticate(token2); !ok {
		t.Fatal("revoking one pairing affected another")
	}
	if _, err := s2.Revoke(p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice: %v", err)
	}
	// A client can unpair itself with its own token.
	if got, err := s2.Unpair(token2); err != nil || got.ID != p2.ID {
		t.Fatalf("unpair: %+v %v", got, err)
	}
	if _, err := s2.Unpair(token2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpair twice: %v", err)
	}
	if len(s2.List()) != 0 {
		t.Fatal("pairings left over")
	}
}

func TestCleanFrom(t *testing.T) {
	if got := CleanFrom(strings.Repeat("é", 100)); len([]rune(got)) != 64 {
		t.Fatalf("long label kept %d runes", len([]rune(got)))
	}
	if got := CleanFrom("a\nb\x1b[31m"); got != "a b [31m" {
		t.Fatalf("control characters: %q", got)
	}
}

func TestCodeExpires(t *testing.T) {
	s, c, _ := newStore(t)
	pc, _ := s.NewCode("hermes")
	if !s.Pending() {
		t.Fatal("a fresh code should be pending")
	}
	c.t = c.t.Add(CodeTTL + 34*time.Second)
	if s.Pending() {
		t.Fatal("an expired code isn't pending")
	}
	_, _, err := s.Redeem(pc.Code, "laptop", "ip")
	if !errors.Is(err, ErrBadCode) || err.Error() != "pairing code expired 34s ago" {
		t.Fatalf("expired code: %v", err)
	}
	// Forgotten after an hour: then it's just unknown.
	c.t = c.t.Add(2 * time.Hour)
	if _, _, err := s.Redeem(pc.Code, "laptop", "ip2"); err == nil || err.Error() != "pairing code is unknown" {
		t.Fatalf("long-expired code: %v", err)
	}
}

func TestRedeemRateLimited(t *testing.T) {
	s, c, _ := newStore(t)
	pc, _ := s.NewCode("hermes")
	code := pc.Code
	for i := 0; i < 5; i++ {
		if _, _, err := s.Redeem("WRONG-CODE"+fmt.Sprint(i), "", "9.9.9.9"); !errors.Is(err, ErrBadCode) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	// Even the right code is refused once the client is over its limit.
	if _, _, err := s.Redeem(code, "", "9.9.9.9"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("6th attempt: %v", err)
	}
	// Successful pairings don't count: one client can pair with many agents.
	for i := 0; i < 8; i++ {
		pc, _ := s.NewCode("hermes")
		if _, _, err := s.Redeem(pc.Code, "", "8.8.8.8"); err != nil {
			t.Fatalf("pairing %d from one address: %v", i, err)
		}
	}
	// Another client is still fine, and the window slides.
	c.t = c.t.Add(time.Minute + time.Second)
	if _, _, err := s.Redeem(code, "", "9.9.9.9"); err != nil {
		t.Fatalf("after window: %v", err)
	}
}

func TestLimiterGlobal(t *testing.T) {
	l := NewLimiter(5, 3, time.Minute)
	now := time.Now()
	for i := 0; i < 3; i++ {
		if !l.Allow(fmt.Sprint(i), now) {
			t.Fatal("refused under the limit")
		}
	}
	if l.Allow("fresh", now) {
		t.Fatal("global limit not applied")
	}
}

func TestLastSeenFlush(t *testing.T) {
	s, c, path := newStore(t)
	pc, _ := s.NewCode("hermes")
	token, _, _ := s.Redeem(pc.Code, "laptop", "ip")
	s.Authenticate(token) // first sighting is written straight away
	c.t = c.t.Add(10 * time.Second)
	s.Authenticate(token) // throttled
	s2, _ := Open(path)
	if got := s2.List()[0].LastSeen; !got.Equal(c.t.Add(-10 * time.Second)) {
		t.Fatalf("last seen on disk %v", got)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	s3, _ := Open(path)
	if got := s3.List()[0].LastSeen; !got.Equal(c.t) {
		t.Fatalf("after flush %v want %v", got, c.t)
	}
}

func TestRefusalReasons(t *testing.T) {
	s, c, _ := newStore(t)
	pc, _ := s.NewCode("hermes")
	if _, _, err := s.Redeem("ZZZZZ-ZZZZZ", "", "ip"); err == nil || err.Error() != "pairing code is unknown" {
		t.Fatalf("unknown: %v", err)
	}
	if _, _, err := s.Redeem(pc.Code, "laptop", "ip"); err != nil {
		t.Fatal(err)
	}
	if s.Pending() {
		t.Fatal("a used code isn't pending")
	}
	c.t = c.t.Add(90 * time.Second)
	_, _, err := s.Redeem(pc.Code, "phone", "ip")
	if !errors.Is(err, ErrBadCode) || err.Error() != "pairing code was already used by pairing "+s.List()[0].Label()+" 2m ago" {
		t.Fatalf("used: %v", err)
	}
}

func TestWait(t *testing.T) {
	s, _, _ := newStore(t)
	pc, _ := s.NewCode("hermes")
	got := make(chan Pairing, 1)
	go func() {
		d, err := s.Wait(context.Background(), pc.ID)
		if err != nil {
			t.Error(err)
		}
		got <- d
	}()
	time.Sleep(20 * time.Millisecond)
	if _, _, err := s.Redeem(pc.Code, "laptop", "ip"); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-got:
		if d.Agent != "hermes" || d.From != "laptop" {
			t.Fatalf("waited for %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait didn't return after redeem")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pc2, _ := s.NewCode("hermes")
	if _, err := s.Wait(ctx, pc2.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
	if _, err := s.Wait(context.Background(), "p_nope"); err == nil {
		t.Fatal("unknown id")
	}
}
