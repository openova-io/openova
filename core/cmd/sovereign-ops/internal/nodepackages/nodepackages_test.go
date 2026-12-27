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

// cordoned is the item of a node that is Ready and cordoned.
func cordoned(name string) string {
	return strings.Replace(item(name, "True", "x"), `"status":{`, `"spec":{"unschedulable":true},"status":{`, 1)
}

// day is the window of the tests; monday is a day in it.
var day = []string{"--days", "monday,tuesday", "--from", "05:30", "--to", "22:00", "--zone", "UTC", "--finish", "1h"}

func monday(t *testing.T, clock string) time.Time {
	t.Helper()
	at, err := time.Parse(time.DateTime, "2026-12-28 "+clock)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// state is what the API server of a test answers.
type state struct {
	status int
	peer   string   // the Ready condition of node b
	peers  []string // node b, one per look at all nodes; empty = as peer says
	begun  bool     // node a is cordoned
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
			items = item("a", "False", oldBoot)
			if s.begun {
				items = cordoned("a")
			}
			if len(s.peers) == 0 {
				items += "," + item("b", s.peer, "x")
				break
			}
			items += "," + s.peers[0]
			if len(s.peers) > 1 {
				s.peers = s.peers[1:]
			}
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

	account, boot, wait, peers, back, inHost, clock := serviceAccount, bootIDFile, pause, peersLimit, backLimit, run, now
	t.Cleanup(func() {
		serviceAccount, bootIDFile, pause, peersLimit, backLimit, run, now = account, boot, wait, peers, back, inHost, clock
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
		check  bool
		state  state
		at     []string // the clock, one per look; the last one stays; empty = noon
		held   bool     // the Pod waits until its Job ends
		marker bool
		back   time.Duration // backLimit, where the case is about it
		fails  string        // the command that fails
		ran    []string
		want   string // a part of the error; empty = success
	}{
		"check: the other node is Ready": {
			check: true, state: state{peer: "True"},
		},
		"check: the other node is away, nothing runs": {
			check: true, state: state{peer: "Unknown"}, want: "away: b (not Ready)",
		},
		"check: the API server refuses": {
			check: true, state: state{peer: "True", status: http.StatusForbidden}, want: "HTTP 403",
		},
		"check: the other node is Ready and cordoned": {
			check: true, state: state{peers: []string{cordoned("b")}}, want: "away: b (cordoned)",
		},
		"check: the other node is given back after a look": {
			check: true, state: state{peers: []string{cordoned("b"), item("b", "True", "x")}},
		},
		"check: before the window": {
			check: true, state: state{peer: "True"}, at: []string{"05:29:59"}, held: true,
		},
		"check: a node that was not begun does not begin at the end of the window": {
			check: true, state: state{peer: "True"}, at: []string{"22:00:00"}, held: true,
		},
		"check: the window ends during the wait for the others": {
			check: true, state: state{peer: "True"}, at: []string{"21:59:59", "22:00:01"}, held: true,
		},
		"check: a node that was begun is finished after the window": {
			check: true, state: state{peer: "True", begun: true}, at: []string{"22:59:59"},
		},
		"check: a cordoned node is not taken for a begun one in the window of k3s": {
			check: true, state: state{peer: "True", begun: true}, at: []string{"23:00:00"}, held: true,
		},
		"after the drain: no package once the node's time is over": {
			state: state{peer: "True", begun: true}, at: []string{"23:00:00"}, held: true,
		},
		"after the window a begun node is finished": {
			state: state{peer: "True", begun: true, self: []string{good}, agent: agent}, at: []string{"22:58:00"},
			ran: []string{update, patch},
		},
		"after the window a restart begins while it can still end": {
			state: state{peer: "True", begun: true}, at: []string{"22:58:00"}, marker: true, back: 30 * time.Second,
			ran: []string{update, patch, reboot}, held: true, want: "a restarts",
		},
		"after the window a restart that cannot end does not begin": {
			state: state{peer: "True", begun: true}, at: []string{"22:58:00"}, marker: true, back: 15 * time.Minute,
			ran: []string{update, patch}, held: true,
		},
		"the other node is away at the look before the restart": {
			state: state{peers: []string{item("b", "True", "x"), item("b", "False", "x")}}, marker: true,
			ran: []string{update, patch}, want: "away: b (not Ready)",
		},
		"the other node is cordoned at the look before the restart": {
			state: state{peers: []string{item("b", "True", "x"), cordoned("b")}}, marker: true,
			ran: []string{update, patch}, want: "away: b (cordoned)",
		},
		"the other node is away: no package is touched": {
			state: state{peer: "False"}, want: "away: b (not Ready)",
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
			ctx := t.Context()
			if c.back > 0 {
				backLimit = c.back
			}
			if len(c.at) == 0 {
				c.at = []string{"12:00:00"}
			}
			now = func() time.Time {
				at := monday(t, c.at[0])
				if len(c.at) > 1 {
					c.at = c.at[1:]
				}
				return at
			}
			if c.held {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
				if c.want == "" {
					c.want = "the window of the Plan is closed"
				}
			}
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
			args := append([]string{"--host", host}, day...)
			if c.check {
				args = append([]string{"--check"}, day...)
			}
			evidence, err := Main(ctx, args, io.Discard)
			if c.held && ctx.Err() == nil {
				t.Error("the Pod ended before its Job")
			}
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
	check := slices.Clip(append([]string{"--check"}, day...))
	for _, args := range [][]string{
		{}, {"x"}, append([]string{"--host", "/host"}, check...), append([]string{"--host", "host"}, day...), append(check, "x"),
		{"--check"}, {"--host", "/host"}, append(check, "--days", "someday"), append(check, "--days", ""), append(check, "--from", "25:00"),
		append(check, "--to", "10pm"), append(check, "--zone", ""), append(check, "--zone", "Nowhere/Here"), append(check, "--finish", "0s"),
	} {
		if _, err := Main(t.Context(), args, io.Discard); err == nil || !strings.HasSuffix(err.Error(), usage) {
			t.Errorf("%q: error %v, want the usage", args, err)
		}
	}
	t.Setenv("SYSTEM_UPGRADE_NODE_NAME", "")
	if _, err := Main(t.Context(), check, io.Discard); err == nil || !strings.Contains(err.Error(), "SYSTEM_UPGRADE_NODE_NAME") {
		t.Errorf("no node name: error %v", err)
	}
	t.Setenv("SYSTEM_UPGRADE_NODE_NAME", "a")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Main(t.Context(), check, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod") {
		t.Errorf("no cluster: error %v", err)
	}
}

func TestWindow(t *testing.T) {
	for name, c := range map[string]struct {
		days, from, to, zone, at string
		want                     bool
	}{
		"the start counts":                    {"mon", "05:30", "22:00", "UTC", "05:30:00", true},
		"the end does not":                    {"1", "05:30", "22:00", "UTC", "22:00:00", false},
		"another day":                         {"su,tuesday", "05:30", "22:00", "UTC", "12:00:00", false},
		"the clock is that of the zone":       {"monday", "05:30", "22:00", "Asia/Tokyo", "13:00:00", false},
		"and so is the day":                   {"tuesday", "00:00", "05:00", "Asia/Tokyo", "16:00:00", true},
		"past midnight, before it":            {"MONDAY", "23:00", "04:00", "UTC", "23:30:00", true},
		"past midnight, after it":             {"monday", "23:00", "04:00", "UTC", "03:59:59", true},
		"past midnight, the hours of the day": {"monday", "23:00", "04:00", "UTC", "12:00:00", false},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := newWindow(c.days, c.from, c.to, c.zone)
			if err != nil {
				t.Fatal(err)
			}
			if got := w.contains(monday(t, c.at)); got != c.want {
				t.Errorf("contains = %t, want %t", got, c.want)
			}
		})
	}
}
