package tlsx

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureSelfSignedIsStable(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	made, err := EnsureSelfSigned(crt, key, []string{"example.lan", "10.0.0.9"})
	if err != nil || !made {
		t.Fatalf("first run: made=%v err=%v", made, err)
	}
	fi, _ := os.Stat(key)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode().Perm())
	}
	_, fp1, err := Load(crt, key)
	if err != nil {
		t.Fatal(err)
	}
	if made, err = EnsureSelfSigned(crt, key, nil); err != nil || made {
		t.Fatalf("second run regenerated: made=%v err=%v", made, err)
	}
	cert, fp2, _ := Load(crt, key)
	if fp1 != fp2 || len(fp1) != 64 {
		t.Fatalf("fingerprint changed or malformed: %s %s", fp1, fp2)
	}
	if cert.Leaf == nil || cert.Leaf.VerifyHostname("example.lan") != nil || cert.Leaf.VerifyHostname("10.0.0.9") != nil {
		t.Fatal("extra hosts missing from SANs")
	}
}

func TestEnsureSelfSignedRefusesHalfPair(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	os.WriteFile(key, []byte("x"), 0o600)
	if _, err := EnsureSelfSigned(crt, key, nil); err == nil {
		t.Fatal("expected an error with only the key present")
	}
}

func TestPinnedConfig(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if _, err := EnsureSelfSigned(crt, key, nil); err != nil {
		t.Fatal(err)
	}
	cert, fp, _ := Load(crt, key)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	ok := &http.Client{Transport: &http.Transport{TLSClientConfig: PinnedConfig(fp)}}
	if _, err := ok.Get(srv.URL); err != nil {
		t.Fatalf("matching pin rejected: %v", err)
	}
	wrong := &http.Client{Transport: &http.Transport{TLSClientConfig: PinnedConfig(Fingerprint([]byte("other")))}}
	if _, err := wrong.Get(srv.URL); err == nil {
		t.Fatal("wrong pin accepted")
	}
}

func TestShortFingerprint(t *testing.T) {
	der := []byte("certificate")
	short := ShortFingerprint(der)
	if len(short) != 22 || !ValidFingerprint(short) || !ValidFingerprint(Fingerprint(der)) {
		t.Fatalf("short %q", short)
	}
	if !MatchFingerprint(der, short) || !MatchFingerprint(der, Fingerprint(der)) {
		t.Fatal("both forms should match")
	}
	if MatchFingerprint([]byte("other"), short) || MatchFingerprint(der, "x") {
		t.Fatal("mismatch accepted")
	}
}
