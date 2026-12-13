package panelapi

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestNoNetHTTP(t *testing.T) {
	check := func(pkg, field string) {
		t.Helper()
		out, err := exec.Command("go", "list", "-f", "{{."+field+"}}", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("%s (%s): %v %s", pkg, field, err, out)
		}
		for _, dep := range strings.Fields(strings.Trim(string(out), "[]\n\r ")) {
			if dep == "net/http" {
				t.Errorf("%s %s imports net/http", pkg, field)
			}
		}
	}
	// panelapi must have zero transitive net/http dependency in both repos.
	check(".", "Deps")
	if _, err := os.Stat("../cmd/mini-agent-shell"); err == nil {
		check("../cmd/mini-agent-shell", "Deps")
	} else if _, err := os.Stat("../cmd/mini-sb-agent"); err == nil {
		// Upstream sing-box fork pulls sing/protocol/http; cmd/mini-sb-agent itself must not import net/http.
		check("../cmd/mini-sb-agent", "Imports")
	}
}
