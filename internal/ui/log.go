package ui

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Log formats for serve's --log-format.
const (
	LogAuto   = "auto"   // pretty in a terminal, text otherwise
	LogPretty = "pretty" // readable event lines
	LogText   = "text"   // slog key=value, for journald and files
	LogJSON   = "json"
)

// NewLogger builds the relay's logger for w. It reports whether it chose
// the pretty format, so callers can print a start-up summary instead of log
// lines.
func NewLogger(w io.Writer, format string, verbose bool) (*slog.Logger, bool, error) {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	if format == "" || format == LogAuto {
		format = LogText
		if IsTerminal(w) {
			format = LogPretty
		}
	}
	switch format {
	case LogPretty:
		return slog.New(&prettyHandler{u: New(w), level: level, mu: &sync.Mutex{}, verbose: verbose}), true, nil
	case LogText:
		return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})), false, nil
	case LogJSON:
		return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})), false, nil
	}
	return nil, false, fmt.Errorf("--log-format %q: want auto, pretty, text or json", format)
}

// prettyHandler renders log records as short, readable lines:
//
//	21:26:06  7k2q (macbook) connected to hermes  from 192.168.1.20
//	21:26:09  7k2q (macbook) disconnected from hermes
type prettyHandler struct {
	u       *UI
	level   slog.Level
	attrs   []slog.Attr
	mu      *sync.Mutex
	verbose bool
}

func (h *prettyHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *prettyHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr(nil), h.attrs...), as...)
	return &c
}

func (h *prettyHandler) WithGroup(string) slog.Handler { return h }

// templates turn known events into sentences. {key} is replaced by that
// attribute; a part after "|" is shown dimmed.
var templates = map[string]string{
	"client connected":        "{pairing} connected to {agent}|from {remote}",
	"client disconnected":     "{pairing} disconnected from {agent}",
	"client paired":           "Paired {pairing} with {agent}|from {remote}",
	"pairing revoked":         "Revoked {pairing}|was for {agent}",
	"client unpaired itself":  "{pairing} unpaired itself from {agent}",
	"pairing code issued":     "Pairing code issued for {agent}|expires {expires}",
	"pairing attempt refused": "Refused a pairing attempt from {remote}: {reason}",
	"agent ended the session": "{agent} ended {pairing}'s session",
	"agent stderr":            "{agent} │ {line}",
	"config reloaded":         "Reloaded the config|{summary}",
	"agents available":        "Agents available: {agents}",
}

// hidden attributes are detail for the text/json logs, not for people.
var hidden = map[string]bool{"conn": true}

func (h *prettyHandler) Handle(_ context.Context, r slog.Record) error {
	vals := map[string]string{}
	var order []string
	add := func(a slog.Attr) {
		v := a.Value.Resolve()
		s := v.String()
		if v.Kind() == slog.KindTime {
			s = v.Time().Local().Format("15:04:05")
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			s = t.Local().Format("15:04:05")
		}
		if _, seen := vals[a.Key]; !seen {
			order = append(order, a.Key)
		}
		vals[a.Key] = s
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(func(a slog.Attr) bool { add(a); return true })

	var main, extra string
	used := map[string]bool{}
	if tpl, ok := templates[r.Message]; ok {
		fill := func(s string) string {
			for k, v := range vals {
				if strings.Contains(s, "{"+k+"}") {
					s = strings.ReplaceAll(s, "{"+k+"}", v)
					used[k] = true
				}
			}
			return s
		}
		m, e, _ := strings.Cut(tpl, "|")
		main, extra = fill(m), fill(e)
		if strings.Contains(extra, "{") {
			extra = ""
		}
	} else if r.Message != "" {
		// Plain messages are written lower-case for the text log.
		main = strings.ToUpper(r.Message[:1]) + r.Message[1:]
	}
	// Anything the template didn't use is shown as key=value detail.
	var rest []string
	for _, k := range order {
		if used[k] || (hidden[k] && !h.verbose) {
			continue
		}
		if _, templated := templates[r.Message]; templated && !h.verbose {
			continue // known events stay terse unless --verbose
		}
		rest = append(rest, k+"="+vals[k])
	}
	if len(rest) > 0 {
		extra = strings.TrimSpace(extra + "  " + strings.Join(rest, " "))
	}

	ts := h.u.Dim(r.Time.Local().Format("15:04:05"))
	var mark string
	switch {
	case r.Level >= slog.LevelError:
		mark = h.u.paint(red+bold, "✗") + " "
	case r.Level >= slog.LevelWarn:
		mark = h.u.paint(yellow+bold, "!") + " "
	case r.Level < slog.LevelInfo:
		main = h.u.Dim(main)
	}
	line := ts + "  " + mark + main
	if extra != "" {
		line += "  " + h.u.Dim(extra)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := fmt.Fprintln(h.u.W, line)
	return err
}
