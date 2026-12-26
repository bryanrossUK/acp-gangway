// Package config loads config.toml and resolves the relay's file locations.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	DefaultListen          = ":7443"
	DefaultMaxMessageBytes = 16 << 20

	TLSSelfSigned  = "self-signed"
	TLSLetsEncrypt = "letsencrypt"
	TLSOff         = "off"
)

// Config is the parsed config.toml. The relay never writes it back.
type Config struct {
	Listen          string           `toml:"listen"`
	Name            string           `toml:"name"`
	PublicHost      string           `toml:"public_host"`
	MaxMessageBytes int64            `toml:"max_message_bytes"`
	TLS             TLS              `toml:"tls"`
	Agents          map[string]Agent `toml:"agents"`
}

type TLS struct {
	Mode     string   `toml:"mode"`
	Cert     string   `toml:"cert"`
	Key      string   `toml:"key"`
	Hosts    []string `toml:"hosts"`
	Hostname string   `toml:"hostname"` // letsencrypt
}

// Agent is one [agents.<name>] block.
type Agent struct {
	Command []string          `toml:"command"`
	Cwd     string            `toml:"cwd"`
	Env     map[string]string `toml:"env"`
}

// Workdir is the folder the agent runs in, as an absolute path: cwd with ~
// expanded, or the relay's own folder when cwd isn't set.
func (a Agent) Workdir() string {
	dir := Expand(a.Cwd)
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

var agentName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidAgentName reports whether name is usable in /acp/<name>.
func ValidAgentName(name string) bool { return agentName.MatchString(name) }

// Default returns a config with no agents and every default applied.
func Default() *Config {
	c := &Config{}
	c.applyDefaults()
	return c
}

// Load reads path. A missing file is reported with os.ErrNotExist.
func Load(path string) (*Config, error) {
	c := &Config{}
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		keys := make([]string, len(undec))
		for i, k := range undec {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown settings: %s", path, strings.Join(keys, ", "))
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.MaxMessageBytes == 0 {
		c.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if c.TLS.Mode == "" {
		c.TLS.Mode = TLSSelfSigned
	}
	if c.Name == "" {
		c.Name = DefaultName()
	}
	if c.Agents == nil {
		c.Agents = map[string]Agent{}
	}
}

// Validate checks the settings that can be checked without touching the system.
func (c *Config) Validate() error {
	switch c.TLS.Mode {
	case TLSSelfSigned, TLSOff:
	case TLSLetsEncrypt:
		if c.TLS.Hostname == "" {
			return errors.New(`tls.mode = "letsencrypt" needs tls.hostname`)
		}
	default:
		return fmt.Errorf("tls.mode %q: want %q, %q or %q", c.TLS.Mode, TLSSelfSigned, TLSLetsEncrypt, TLSOff)
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls.cert and tls.key must be set together")
	}
	if !ValidAgentName(c.Name) {
		return fmt.Errorf("name %q: use letters, digits, '.', '_' or '-'", c.Name)
	}
	if c.MaxMessageBytes < 1024 {
		return errors.New("max_message_bytes must be at least 1024")
	}
	for name, a := range c.Agents {
		if !ValidAgentName(name) {
			return fmt.Errorf("agent name %q: use letters, digits, '.', '_' or '-'", name)
		}
		if len(a.Command) == 0 || a.Command[0] == "" {
			return fmt.Errorf("agents.%s: command must be a non-empty array", name)
		}
	}
	return nil
}

// AgentNames returns the configured agent names, sorted.
func (c *Config) AgentNames() []string {
	names := make([]string, 0, len(c.Agents))
	for n := range c.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Expand replaces a leading ~ with the user's home folder.
func Expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// Paths are the relay's files.
type Paths struct {
	Dir      string
	Config   string
	Key      string
	Cert     string
	Pairings string
	Socket   string
}

// DefaultPaths resolves $ACP_GANGWAY_HOME, then $XDG_CONFIG_HOME/acp-gangway,
// then ~/.config/acp-gangway. The admin socket goes in $XDG_RUNTIME_DIR when set.
func DefaultPaths() (Paths, error) {
	dir := os.Getenv("ACP_GANGWAY_HOME")
	if dir == "" {
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return Paths{}, err
			}
			base = filepath.Join(home, ".config")
		}
		dir = filepath.Join(base, "acp-gangway")
	}
	return PathsIn(dir, os.Getenv("XDG_RUNTIME_DIR")), nil
}

// PathsIn lays out the files in dir. With runtimeDir empty the admin socket
// lives in dir too.
func PathsIn(dir, runtimeDir string) Paths {
	sock := filepath.Join(dir, "admin.sock")
	if runtimeDir != "" {
		sock = filepath.Join(runtimeDir, "acp-gangway.sock")
	}
	return Paths{
		Dir:      dir,
		Config:   filepath.Join(dir, "config.toml"),
		Key:      filepath.Join(dir, "server.key"),
		Cert:     filepath.Join(dir, "server.crt"),
		Pairings: filepath.Join(dir, "pairings.json"),
		Socket:   sock,
	}
}

// EnsureDir creates the config folder as 0700, tightening it if it's looser.
func (p Paths) EnsureDir() error {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return err
	}
	return TightenMode(p.Dir, 0o700)
}

// TightenMode removes permission bits beyond max from an existing path.
func TightenMode(path string, max os.FileMode) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&^max != 0 {
		return os.Chmod(path, fi.Mode().Perm()&max)
	}
	return nil
}
