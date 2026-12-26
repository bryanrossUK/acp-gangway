// Package tlsx loads or generates the relay's certificate and computes the
// fingerprint that clients pin.
package tlsx

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"time"
)

// MismatchError means the server's certificate isn't the pinned one.
type MismatchError struct{ Got, Want string }

func (e *MismatchError) Error() string {
	return fmt.Sprintf("certificate fingerprint %s does not match the pinned %s", e.Got, e.Want)
}

// Fingerprint is the lowercase hex SHA-256 of a DER certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// ShortFingerprint is what pairing links carry and clients pin: the first
// 128 bits of the SHA-256, base64url without padding (22 characters).
func ShortFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

// MatchFingerprint reports whether der has the pinned fingerprint, given in
// either the short form or the full hex form (older pairings).
func MatchFingerprint(der []byte, pinned string) bool {
	var got, want []byte
	switch len(pinned) {
	case 22:
		got, want = []byte(ShortFingerprint(der)), []byte(pinned)
	case 64:
		got, want = []byte(Fingerprint(der)), []byte(strings.ToLower(pinned))
	default:
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ValidFingerprint reports whether s looks like a pin MatchFingerprint takes.
func ValidFingerprint(s string) bool {
	switch len(s) {
	case 22:
		_, err := base64.RawURLEncoding.DecodeString(s)
		return err == nil
	case 64:
		_, err := hex.DecodeString(s)
		return err == nil
	}
	return false
}

// EnsureSelfSigned generates keyPath and certPath if either is missing. It
// reports whether it generated them.
func EnsureSelfSigned(certPath, keyPath string, hosts []string) (bool, error) {
	_, errC := os.Stat(certPath)
	_, errK := os.Stat(keyPath)
	if errC == nil && errK == nil {
		return false, nil
	}
	if (errC == nil) != (errK == nil) {
		return false, fmt.Errorf("only one of %s and %s exists; remove it to regenerate both", certPath, keyPath)
	}
	if !errors.Is(errC, os.ErrNotExist) || !errors.Is(errK, os.ErrNotExist) {
		return false, errors.Join(errC, errK)
	}
	certPEM, keyPEM, err := Generate(hosts, time.Now())
	if err != nil {
		return false, err
	}
	if err := writeNew(keyPath, keyPEM, 0o600); err != nil {
		return false, err
	}
	if err := writeNew(certPath, certPEM, 0o644); err != nil {
		os.Remove(keyPath)
		return false, err
	}
	return true, nil
}

func writeNew(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Generate makes an ECDSA P-256 self-signed certificate valid for ten years,
// with SANs for hosts, localhost, the machine's hostname and its addresses.
func Generate(hosts []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	hostname, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "acp-gangway " + hostname},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	names := append([]string{"localhost", hostname}, hosts...)
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				names = append(names, ipn.IP.String())
			}
		}
	}
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// Load reads a certificate and key pair and returns it with the leaf's
// fingerprint.
func Load(certPath, keyPath string) (tls.Certificate, string, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return cert, Fingerprint(cert.Certificate[0]), nil
}

// PinnedConfig returns a client TLS config that accepts only a server whose
// leaf certificate has the given fingerprint. Hostname and CA checks don't
// apply: the pin is the trust.
func PinnedConfig(fingerprint string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server sent no certificate")
			}
			if !MatchFingerprint(cs.PeerCertificates[0].Raw, fingerprint) {
				return &MismatchError{Got: ShortFingerprint(cs.PeerCertificates[0].Raw), Want: fingerprint}
			}
			return nil
		},
	}
}
