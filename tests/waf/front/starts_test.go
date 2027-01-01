package front

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// startFaults are lines Envoy writes when a copy of the filter did not start:
// the filter crashed, or it refused its rules. The check of an installation
// looks for them to name a cause (wafStartFaults in
// tests/acceptance/sovereign/internal/suite/waf_nodes.go).
var startFaults = []string{"proxy_on_configure failed", "Failed to parse", "failed to load"}

var workerConnections = regexp.MustCompile(`(?m)^listener\.[^:]*\.worker_([0-9]+)\.downstream_cx_total: ([0-9]+)$`)

// TestTheFilterRunsAtEveryStart starts the gateway many times with the released
// filter and the list the Composition makes. Each worker of the proxy starts a
// copy of the filter of its own, so at each start an attack is sent on as many
// new connections as it takes to meet both workers: every one is refused, and
// the proxy's own counters show that both workers had some. That the filter is
// needed for the 403 shows the clean request, which passes.
func TestTheFilterRunsAtEveryStart(t *testing.T) {
	const starts, connections = 24, 16
	host := "block." + fqdn
	for i := range starts {
		t.Run(fmt.Sprint("start ", i), func(t *testing.T) {
			f, cfg := prepare(t, firewall(), nil, func(object) {})
			admin := freePort(t)
			cfg["admin"] = object{"address": object{"socket_address": object{"address": "127.0.0.1", "port_value": admin}}}
			if err := launch(t, f, cfg, 90*time.Second); err != nil {
				t.Fatal(err)
			}
			for range connections {
				f.want(t, http.StatusForbidden, request{method: http.MethodGet, scheme: "http", host: host, path: attack})
			}
			f.want(t, http.StatusOK, request{method: http.MethodGet, scheme: "http", host: host, path: "/"})
			for _, fault := range startFaults {
				if strings.Contains(f.log.String(), fault) {
					t.Errorf("a copy of the filter did not start: %s", tail(f.log.String()))
				}
			}
			met := map[string]bool{}
			for _, m := range workerConnections.FindAllStringSubmatch(stats(t, admin), -1) {
				if m[2] != "0" {
					met[m[1]] = true
				}
			}
			if len(met) != 2 {
				t.Errorf("%d connections met the workers %v, want both", connections+1, met)
			}
		})
	}
}

func stats(t *testing.T, admin int) string {
	t.Helper()
	res, err := (&http.Client{Timeout: 10 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/stats", admin))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestAFailedStartIsSeen: a filter that does not start leaves a gateway that
// answers nobody, with failureMode closed and open, and the proxy says so in
// words the check looks for. The start is made to fail by a rule the filter
// cannot read. The crash of the filter in one worker, which NET-626 saw
// (platform/crossplane-claims/firewall-filter-measurements.md), did not come back with any list tried
// here; what a client then gets is in waf_nodes_test.go of the check.
func TestAFailedStartIsSeen(t *testing.T) {
	for _, mode := range []string{"closed", "open"} {
		t.Run(mode, func(t *testing.T) {
			waf := firewall()
			waf["spec"].(object)["failureMode"] = mode
			f, cfg := prepare(t, waf, nil, func(l object) {
				editRules(t, l, func(d []any) { d[1] = "SecRuleEngine Perhaps" })
			})
			if err := launch(t, f, cfg, 15*time.Second); err == nil {
				t.Error("the front answers although its filter did not start")
			}
			for _, fault := range startFaults[1:] {
				if !strings.Contains(f.log.String(), fault) {
					t.Errorf("no line %q: %s", fault, tail(f.log.String()))
				}
			}
		})
	}
}
