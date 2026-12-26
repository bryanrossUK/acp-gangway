// Package about describes acp-gangway for the about command: what it is,
// where it lives, and the notices for the third-party code built into it,
// which their licences require to accompany every copy of the binary.
package about

import (
	"embed"
	"runtime"
	"runtime/debug"
	"strings"
)

const (
	Description = "Run ACP agents on one machine and use them from another, with TLS, pairing and a token per pairing."
	Project     = "https://github.com/bryanrossuk/acp-gangway"
	Licence     = "Apache-2.0"
)

// Notice is one piece of third-party code built into the binary.
type Notice struct {
	Name    string // module path, or "Go" for the standard library and runtime
	Version string
	Licence string // SPDX identifier
	Text    string // the copyright notice and licence, as published
}

//go:embed notices/*.txt
var notices embed.FS

// sources lists everything compiled in besides acp-gangway itself. Adding a
// module to go.mod means adding it here, with its licence file in notices/.
var sources = []struct {
	name, licence, file string
}{
	{"Go", "BSD-3-Clause", "go.txt"},
	{"github.com/BurntSushi/toml", "MIT", "BurntSushi-toml.txt"},
	{"github.com/coder/websocket", "ISC", "coder-websocket.txt"},
	{"rsc.io/qr", "BSD-3-Clause", "rsc-qr.txt"},
}

// Notices returns the third-party notices, with versions from the build.
func Notices() []Notice {
	versions := map[string]string{"Go": strings.TrimPrefix(runtime.Version(), "go")}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			versions[d.Path] = d.Version
		}
	}
	out := make([]Notice, 0, len(sources))
	for _, s := range sources {
		text, err := notices.ReadFile("notices/" + s.file)
		if err != nil {
			panic(err) // embedded at build time; a missing file is a build bug
		}
		out = append(out, Notice{Name: s.name, Version: versions[s.name], Licence: s.licence, Text: string(text)})
	}
	return out
}
