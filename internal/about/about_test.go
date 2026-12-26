package about

import (
	"os"
	"strings"
	"testing"
)

// Every module in go.mod is built into the binary, so each needs its notice.
func TestEveryModuleHasANotice(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, n := range Notices() {
		have[n.Name] = true
		if !strings.Contains(n.Text, "Copyright") || n.Licence == "" {
			t.Errorf("%s: notice should have a copyright line and a licence", n.Name)
		}
	}
	if !have["Go"] {
		t.Error("the Go standard library and runtime need a notice")
	}
	inRequire := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "require (":
			inRequire = true
		case line == ")":
			inRequire = false
		case inRequire && line != "", strings.HasPrefix(line, "require "):
			mod := strings.Fields(strings.TrimPrefix(line, "require "))[0]
			if !have[mod] {
				t.Errorf("%s is in go.mod but has no notice in internal/about", mod)
			}
		}
	}
}
