// Package remote keeps this machine's pairings, as a client, in servers.json
// (mode 0600, because it holds each token). Each entry is one agent on one
// relay.
package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/config"
)

var (
	ErrNotFound = errors.New("nothing saved with that name")
	ErrExists   = errors.New("something is already saved with that name")
)

// Server is one remembered pairing: an agent on a relay.
type Server struct {
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	Agent       string    `json:"agent"`
	Pairing     string    `json:"pairing"`       // the relay's ID for it
	Cwd         string    `json:"cwd,omitempty"` // the agent's folder on the relay's machine
	Added       time.Time `json:"added"`
	Token       string    `json:"token,omitempty"`
}

// version is the servers.json format: one agent per entry.
const version = 1

type file struct {
	Version int      `json:"version"`
	Servers []Server `json:"servers"`
}

// Store is servers.json.
type Store struct {
	Path string
}

// Open returns the store in the config folder.
func Open(p config.Paths) *Store {
	return &Store{Path: filepath.Join(p.Dir, "servers.json")}
}

func (s *Store) load() ([]Server, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	if f.Version != version {
		return nil, fmt.Errorf("%s: unsupported version %d", s.Path, f.Version)
	}
	return f.Servers, nil
}

func (s *Store) save(list []Server) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if list == nil {
		list = []Server{}
	}
	data, err := json.MarshalIndent(file{Version: version, Servers: list}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".servers-*.json")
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
	return os.Rename(tmp.Name(), s.Path)
}

// List returns the saved servers (tokens stripped).
func (s *Store) List() ([]Server, error) {
	list, err := s.load()
	for i := range list {
		list[i].Token = ""
	}
	return list, err
}

// Get returns a server with its token.
func (s *Store) Get(name string) (Server, error) {
	list, err := s.load()
	if err != nil {
		return Server{}, err
	}
	for _, sv := range list {
		if sv.Name == name {
			if sv.Token == "" {
				return Server{}, fmt.Errorf("no token saved for %q; pair again with acp-gangway connect", name)
			}
			return sv, nil
		}
	}
	return Server{}, ErrNotFound
}

// Add saves sv and its token. With replace, an existing entry of the same
// name is overwritten.
func (s *Store) Add(sv Server, token string, replace bool) error {
	if !config.ValidAgentName(sv.Name) {
		return fmt.Errorf("name %q: use letters, digits, '.', '_' or '-' (choose one with --as)", sv.Name)
	}
	list, err := s.load()
	if err != nil {
		return err
	}
	out := list[:0]
	for _, old := range list {
		if old.Name == sv.Name {
			if !replace {
				return ErrExists
			}
			continue
		}
		out = append(out, old)
	}
	sv.Token = token
	return s.save(append(out, sv))
}

// Remove forgets a server and deletes its token.
func (s *Store) Remove(name string) error {
	list, err := s.load()
	if err != nil {
		return err
	}
	out := list[:0]
	found := false
	for _, sv := range list {
		if sv.Name == name {
			found = true
			continue
		}
		out = append(out, sv)
	}
	if !found {
		return ErrNotFound
	}
	return s.save(out)
}
