package remote

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileStore(t *testing.T) {
	s := &Store{Path: filepath.Join(t.TempDir(), "servers.json")}
	sv := Server{Name: "hermes-vm", URL: "https://h:7443", Fingerprint: strings.Repeat("a", 64), Agent: "hermes", Pairing: "7k2q"}
	if err := s.Add(sv, "agw_tok1", false); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(sv, "agw_tok2", false); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.Add(sv, "agw_tok2", true); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("hermes-vm")
	if err != nil || got.Token != "agw_tok2" || got.URL != sv.URL {
		t.Fatalf("get: %+v %v", got, err)
	}
	list, _ := s.List()
	if len(list) != 1 || list[0].Token != "" {
		t.Fatalf("list should strip tokens: %+v", list)
	}
	if fi, _ := os.Stat(s.Path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if err := s.Add(Server{Name: "bad name"}, "x", false); err == nil {
		t.Fatal("bad name accepted")
	}
	if err := s.Remove("hermes-vm"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("hermes-vm"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after remove: %v", err)
	}
	if err := s.Remove("hermes-vm"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove twice: %v", err)
	}
	// A format this build doesn't know is refused.
	os.WriteFile(s.Path, []byte(`{"version":9,"servers":[]}`), 0o600)
	if _, err := s.List(); err == nil || !strings.Contains(err.Error(), "unsupported version 9") {
		t.Fatalf("old file: %v", err)
	}
}
