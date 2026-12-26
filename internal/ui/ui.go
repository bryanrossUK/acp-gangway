// Package ui is the one place that decides how acp-gangway talks to people.
// In a terminal it prints readable output: ✓/✗/! marks, aligned details and
// colour (unless NO_COLOR is set or TERM=dumb). Anywhere else (pipes,
// systemd, scripts) it prints the same content plainly, with stable prefixes.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// UI writes to one stream.
type UI struct {
	W      io.Writer
	TTY    bool
	Colour bool
}

// New inspects w: a terminal gets the interactive style.
func New(w io.Writer) *UI {
	tty := IsTerminal(w)
	return &UI{W: w, TTY: tty, Colour: tty && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"}
}

// IsTerminal reports whether w is a character device such as a terminal.
func IsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

const (
	reset  = "\x1b[0m"
	bold   = "\x1b[1m"
	dim    = "\x1b[2m"
	red    = "\x1b[31m"
	green  = "\x1b[32m"
	yellow = "\x1b[33m"
	cyan   = "\x1b[36m"
)

func (u *UI) paint(code, s string) string {
	if !u.Colour || s == "" {
		return s
	}
	return code + s + reset
}

func (u *UI) Bold(s string) string  { return u.paint(bold, s) }
func (u *UI) Dim(s string) string   { return u.paint(dim, s) }
func (u *UI) Green(s string) string { return u.paint(green, s) }
func (u *UI) Red(s string) string   { return u.paint(red, s) }
func (u *UI) Cyan(s string) string  { return u.paint(cyan, s) }

// Line prints a plain line.
func (u *UI) Line(format string, a ...any) { fmt.Fprintf(u.W, format+"\n", a...) }

// Blank prints an empty line, but only in a terminal (plain output stays
// compact for scripts and logs).
func (u *UI) Blank() {
	if u.TTY {
		fmt.Fprintln(u.W)
	}
}

// Title prints a heading.
func (u *UI) Title(format string, a ...any) { u.Line("%s", u.Bold(fmt.Sprintf(format, a...))) }

// OK reports something that worked.
func (u *UI) OK(format string, a ...any) { u.mark(green, "✓", "", format, a...) }

// Warn reports something to look at.
func (u *UI) Warn(format string, a ...any) { u.mark(yellow, "!", "warning: ", format, a...) }

// Fail reports an error.
func (u *UI) Fail(format string, a ...any) { u.mark(red, "✗", "error: ", format, a...) }

// mark prints a marked message. Later lines of a multi-line message are
// indented under the first.
func (u *UI) mark(colour, glyph, plainPrefix, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if !u.TTY {
		u.Line("%s%s", plainPrefix, msg)
		return
	}
	first, rest, _ := strings.Cut(msg, "\n")
	u.Line("%s %s", u.paint(colour+bold, glyph), first)
	for _, l := range strings.Split(rest, "\n") {
		if rest != "" {
			u.Line("  %s", l)
		}
	}
}

// Field is a label and its value for Fields.
type Field struct{ Label, Value string }

// Fields prints aligned label/value pairs, indented. Empty values are skipped.
func (u *UI) Fields(fs ...Field) {
	width := 0
	for _, f := range fs {
		if f.Value != "" && len(f.Label) > width {
			width = len(f.Label)
		}
	}
	for _, f := range fs {
		if f.Value == "" {
			continue
		}
		if u.TTY {
			u.Line("  %s  %s", u.Dim(fmt.Sprintf("%-*s", width, f.Label)), f.Value)
		} else {
			u.Line("%s: %s", strings.ToLower(f.Label), f.Value)
		}
	}
}

// Cmd prints a command the user can run next.
func (u *UI) Cmd(cmd string) {
	if u.TTY {
		u.Line("  %s", u.Cyan(cmd))
	} else {
		u.Line("  %s", cmd)
	}
}
