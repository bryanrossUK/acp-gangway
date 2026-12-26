package server

import (
	"strings"
	"testing"
)

const fp = "q7Bomp2prTrb9e8U7UB_CA"

func TestLinkRoundTrip(t *testing.T) {
	for _, l := range []Link{
		{Host: "hermes.example.com", Port: "7443", Agent: "hermes", Fingerprint: fp, Code: "ABCDE-12345"},
		{Host: "192.168.1.50", Port: "7443", Agent: "hermes-a", Fingerprint: fp, Code: "ABCDE-12345"},
		{Host: "fe80::1", Port: "9000", Agent: "claude", Code: "AAAAA-BBBBB", TLSOff: true},
	} {
		s := l.String()
		got, err := ParseLink(s)
		if err != nil || got != l {
			t.Fatalf("%s: got %+v, %v", s, got, err)
		}
		if strings.ContainsAny(s, "?&*") {
			t.Fatalf("%s: must need no shell quoting", s)
		}
	}
	want := "acp-gangway://192.168.1.50:7443/hermes/ABCDE-12345/" + fp
	if s := (Link{Host: "192.168.1.50", Port: "7443", Agent: "hermes", Fingerprint: fp, Code: "ABCDE-12345"}).String(); s != want {
		t.Fatalf("link %s, want %s", s, want)
	}
	if s := (Link{Host: "h", Port: "1", Agent: "a", Code: "C", TLSOff: true}).String(); s != "acp-gangway://h:1/a/C/tls-off" {
		t.Fatalf("tls-off link %s", s)
	}
	if l, err := ParseLink("acp-gangway://hermes/hermes/X/" + fp); err != nil || l.Port != DefaultPort {
		t.Fatalf("default port: %+v %v", l, err)
	}
}

func TestParseLinkRefuses(t *testing.T) {
	for _, bad := range []string{
		"https://hermes:7443/hermes/X/" + fp,
		"acp-gangway://hermes:7443/X/" + fp,                   // no agent
		"acp-gangway://hermes:7443/hermes/X",                  // no fingerprint
		"acp-gangway://hermes:7443/hermes/X/q7Bomp2prT",       // cut short
		"acp-gangway://hermes:7443/a/b/c/d",                   // too many parts
		"acp-gangway://hermes:7443/bad%20name/X/" + fp,        // not an agent name
		"acp-gangway://192.168.1.50:7443/pair?code=X&fp=" + fp, // query string
	} {
		if _, err := ParseLink(bad); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
}
