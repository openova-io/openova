package nodepackages

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	thisBoot = "boot-now"
	oldBoot  = "boot-before"
)

func item(name, ready, boot string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q},"status":{"conditions":[{"type":"Ready","status":%q}],"nodeInfo":{"bootID":%q}}}`, name, ready, boot)
}

// state is what the API server of a test answers.
type state struct {
	status int
	peer   string   // the Ready condition of node b
	self   []string // node a, one per look; the last one stays
	agent  string   // the items of the network agent's list
}

// setup starts an API server with that state, a node root and this program's
// Pod, and shortens every wait.
func setup(t *testing.T, s *state) (host string) {
	t.Helper()
	if s.status == 0 {
		s.status = http.StatusOK
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t0" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(s.status)
		items := ""
		switch q := r.URL.Query(); {
		case r.URL.Path == "/api/v1/namespaces/kube-system/pods" &&
			q.Get("labelSelector") == "k8s-app=cilium" && q.Get("fieldSelector") == "spec.nodeName=a":
			items = s.agent
		case r.URL.Path == "/api/v1/nodes" && q.Get("fieldSelector") == "metadata.name=a":
			items = s.self[0]
			if len(s.self) > 1 {
				s.self = s.self[1:]
			}
		case r.URL.Path == "/api/v1/nodes":
			// This node may be away here: only the others count.
			items = item("a", "False", oldBoot) + "," + item("b", s.peer, "x")
		}
		_, _ = io.WriteString(w, `{"items":[`+items+`]}`)
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	h, p, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", h)
	t.Setenv("KUBERNETES_SERVICE_PORT", p)
	t.Setenv("SYSTEM_UPGRADE_NODE_NAME", "a")

	dir := t.TempDir()
	write(t, filepath.Join(dir, "token"), "t0\n")
	write(t, filepath.Join(dir, "ca.crt"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	write(t, filepath.Join(dir, "boot"), thisBoot+"\n")
	host = filepath.Join(dir, "host")
	if err := os.MkdirAll(filepath.Join(host, "run"), 0o750); err != nil {
		t.Fatal(err)
	}

	account, boot, wait, peers, back, inHost := serviceAccount, bootIDFile, pause, peersLimit, backLimit, run
	t.Cleanup(func() {
		serviceAccount, bootIDFile, pause, peersLimit, backLimit, run = account, boot, wait, peers, back, inHost
	})
	serviceAccount, bootIDFile = dir, filepath.Join(dir, "boot")
	pause, peersLimit, backLimit = time.Millisecond, 300*time.Millisecond, 300*time.Millisecond
	return host
}

func write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMainSteps(t *testing.T) {
	good, agent := item("a", "True", thisBoot), item("cilium-1", "True", "")
	const update, patch, reboot = "apt-get update", "unattended-upgrade -v", "systemctl reboot"
	for name, c := range map[string]struct {
		args   []string
		state  state
		marker bool
		fails  string // the command that fails
		ran    []string
		want   string // a part of the error; empty = success
	}{
		"check: the other node is Ready": {
			args: []string{"--check"}, state: state{peer: "True"},
		},
		"check: the other node is away, nothing runs": {
			args: []string{"--check"}, state: state{peer: "Unknown"}, want: "not Ready: b",
		},
		"check: the API server refuses": {
			args: []string{"--check"}, state: state{peer: "True", status: http.StatusForbidden}, want: "HTTP 403",
		},
		"the other node is away: no package is touched": {
			state: state{peer: "False"}, want: "not Ready: b",
		},
		"no restart is due": {
			state: state{peer: "True", self: []string{good}, agent: agent}, ran: []string{update, patch},
		},
		"the node becomes Ready after some looks": {
			state: state{peer: "True", self: []string{item("a", "Unknown", oldBoot), item("a", "True", oldBoot), good}, agent: agent},
			ran:   []string{update, patch},
		},
		"the package lists cannot be read": {
			state: state{peer: "True"}, fails: update, ran: []string{update}, want: "read the package lists",
		},
		"the installation fails, a due restart is not made": {
			state: state{peer: "True"}, marker: true, fails: patch, ran: []string{update, patch}, want: "install the security packages",
		},
		"a restart is due: never a success of this Pod": {
			state: state{peer: "True", self: []string{good}, agent: agent}, marker: true,
			ran: []string{update, patch, reboot}, want: "a restarts",
		},
		"Ready is of the machine before the restart": {
			state: state{peer: "True", self: []string{item("a", "True", oldBoot)}, agent: agent},
			ran:   []string{update, patch}, want: "not Ready since its last start",
		},
		"the network agent is not Ready": {
			state: state{peer: "True", self: []string{good}, agent: item("cilium-1", "False", "")},
			ran:   []string{update, patch}, want: "network agent cilium-1 is not Ready",
		},
		"no network agent": {
			state: state{peer: "True", self: []string{good}},
			ran:   []string{update, patch}, want: "no network agent",
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := setup(t, &c.state)
			if c.marker {
				write(t, filepath.Join(host, marker), "")
			}
			var ran []string
			run = func(_ context.Context, root string, _ io.Writer, name string, args ...string) error {
				if root != host {
					t.Errorf("%s ran in %q, not in the node's root", name, root)
				}
				line := filepath.Base(name) + " " + args[0]
				ran = append(ran, line)
				if line == c.fails {
					return errors.New("exit status 1")
				}
				return nil
			}
			args := c.args
			if args == nil {
				args = []string{"--host", host}
			}
			evidence, err := Main(t.Context(), args, io.Discard)
			if !slices.Equal(ran, c.ran) {
				t.Errorf("ran %q, want %q", ran, c.ran)
			}
			if c.want == "" {
				if err != nil || len(evidence) == 0 {
					t.Fatalf("evidence %q, error %v", evidence, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("error %v, want a transient one with %q", err, c.want)
			}
		})
	}
}

// One good look is not enough: the count starts again after a bad one.
func TestUntilHoldsInARow(t *testing.T) {
	old := pause
	t.Cleanup(func() { pause = old })
	pause = time.Millisecond
	looks := []bool{true, true, false, true, true, true}
	n := 0
	err := until(t.Context(), time.Minute, 3, func(context.Context) error {
		n++
		if !looks[n-1] {
			return errors.New("away")
		}
		return nil
	})
	if err != nil || n != len(looks) {
		t.Fatalf("%d looks, error %v", n, err)
	}
}

func TestRefusals(t *testing.T) {
	for _, args := range [][]string{{}, {"x"}, {"--check", "--host", "/host"}, {"--host", "host"}, {"--check", "x"}} {
		if _, err := Main(t.Context(), args, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%q: error %v, want the usage", args, err)
		}
	}
	t.Setenv("SYSTEM_UPGRADE_NODE_NAME", "")
	if _, err := Main(t.Context(), []string{"--check"}, io.Discard); err == nil || !strings.Contains(err.Error(), "SYSTEM_UPGRADE_NODE_NAME") {
		t.Errorf("no node name: error %v", err)
	}
	t.Setenv("SYSTEM_UPGRADE_NODE_NAME", "a")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Main(t.Context(), []string{"--check"}, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod") {
		t.Errorf("no cluster: error %v", err)
	}
}
