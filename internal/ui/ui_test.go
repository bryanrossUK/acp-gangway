package ui

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlainVersusTerminal(t *testing.T) {
	var b bytes.Buffer
	plain := &UI{W: &b}
	plain.OK("Paired %q", "bob")
	plain.Fail("no route\nCheck the firewall.")
	plain.Fields(Field{"Server", "hermes"}, Field{"Skipped", ""})
	want := "Paired \"bob\"\nerror: no route\nCheck the firewall.\nserver: hermes\n"
	if b.String() != want {
		t.Fatalf("plain output:\n%q\nwant\n%q", b.String(), want)
	}

	b.Reset()
	tty := &UI{W: &b, TTY: true} // no colour, so the text is easy to check
	tty.OK("Paired %q", "bob")
	tty.Fail("no route\nCheck the firewall.")
	tty.Fields(Field{"Server", "hermes"}, Field{"Fingerprint", "abc"})
	want = "✓ Paired \"bob\"\n✗ no route\n  Check the firewall.\n  Server       hermes\n  Fingerprint  abc\n"
	if b.String() != want {
		t.Fatalf("terminal output:\n%q\nwant\n%q", b.String(), want)
	}
}

func TestColourOnlyWhenAsked(t *testing.T) {
	var b bytes.Buffer
	(&UI{W: &b, TTY: true}).OK("x")
	if strings.Contains(b.String(), "\x1b[") {
		t.Fatal("colour without Colour set")
	}
	b.Reset()
	(&UI{W: &b, TTY: true, Colour: true}).OK("x")
	if !strings.Contains(b.String(), "\x1b[") {
		t.Fatal("no colour with Colour set")
	}
}

func TestPrettyLog(t *testing.T) {
	var b bytes.Buffer
	h := &prettyHandler{u: &UI{W: &b, TTY: true}, level: slog.LevelInfo, mu: &sync.Mutex{}}
	log := slog.New(h).With("agent", "hermes", "conn", "abc123")
	log.Info("client connected", "pairing", "7k2q (macbook)", "remote", "192.168.1.20:60298")
	log.Warn("pairing attempt refused", "remote", "192.168.1.20", "reason", "pairing code expired 34s ago")
	log.Debug("agent stderr", "line", "noise") // hidden without --verbose
	log.Info("something else", "k", "v")
	out := b.String()
	for _, want := range []string{
		"  7k2q (macbook) connected to hermes  from 192.168.1.20:60298\n",
		"! Refused a pairing attempt from 192.168.1.20: pairing code expired 34s ago\n",
		"  Something else  agent=hermes k=v\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "noise") || strings.Contains(out, "abc123") {
		t.Errorf("debug lines and connection ids should be hidden:\n%s", out)
	}
	if _, err := time.Parse("15:04:05", out[:8]); err != nil {
		t.Errorf("lines should start with a time: %q", out[:8])
	}
}
