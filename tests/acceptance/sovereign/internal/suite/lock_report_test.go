package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// lockWorld is the cluster of one region in the tests of the report. Its API
// servers are 10.0.0.1 and fd00::2, each a node with a Pod on the host network.
type lockWorld struct {
	addresses []string          // the endpoints of Service default/kubernetes
	page      string            // the metrics page of every API server
	down      []string          // the API servers that give no metrics page
	answers   map[string]string // the answer to a kubectl call, in place of the usual one; "!x" fails with x
	calls     []string
	open      int // the port forwards that were not ended
}

func lockSeries(stage, action, policy, value string) string {
	return fmt.Sprintf(`%s{enforcement_action=%q,policy=%q,policy_binding="catalyst-intent-lock-%s"} %s`, lockMetric, action, policy, stage, value)
}

func newLockWorld(addresses ...string) *lockWorld {
	return &lockWorld{addresses: addresses, answers: map[string]string{}, page: strings.Join([]string{
		"# TYPE " + lockMetric + " counter",
		lockSeries("applications", "audit", ctlLockPolicy, "2"), lockSeries("flux", "audit", ctlLockPolicy, "1"),
		lockSeries("applications", "warn", ctlLockPolicy, "2"), lockSeries("applications", "deny", ctlLockPolicy, "7"),
		lockSeries("applications", "audit", "other", "5"),
	}, "\n")}
}

var lockWorldAnswers = map[string]string{
	"get validatingadmissionpolicybindings -o json": `{"items": [
	  {"metadata": {"name": "catalyst-intent-lock-flux"}, "spec": {"policyName": "catalyst-intent-lock", "validationActions": ["Deny"], "matchResources": {"resourceRules": [
	    {"apiGroups": ["kustomize.toolkit.fluxcd.io"], "resources": ["kustomizations"]}, {"apiGroups": ["source.toolkit.fluxcd.io"], "resources": ["gitrepositories"]}]}}},
	  {"metadata": {"name": "catalyst-intent-lock-applications"}, "spec": {"policyName": "catalyst-intent-lock", "validationActions": ["Audit", "Warn"],
	    "matchResources": {"resourceRules": [{"apiGroups": ["apps.openova.io"], "resources": ["applications"]}]}}},
	  {"metadata": {"name": "catalyst-intent-lock-other"}, "spec": {"policyName": "other", "validationActions": ["Deny"],
	    "matchResources": {"resourceRules": [{"apiGroups": [""], "resources": ["configmaps"]}]}}}]}`,
	"get applications.apps.openova.io -A -o json --show-managed-fields": `{"items": [
	  {"metadata": {"managedFields": [{"manager": "catalyst-api", "fieldsV1": {"f:spec": {}, "f:metadata": {}}}, {"manager": "kustomize-controller", "fieldsV1": {"f:spec": {}}}]}},
	  {"metadata": {"managedFields": [{"manager": "catalyst-api", "fieldsV1": {"f:status": {}}}, {"manager": "helm-controller", "fieldsV1": {"f:spec": {}}}]}},
	  {"metadata": {"managedFields": [{"manager": "kubectl-edit", "fieldsV1": {"f:spec": {}}}]}}]}`,
	"get kustomizations.kustomize.toolkit.fluxcd.io -A -o json --show-managed-fields": `{"items": [
	  {"metadata": {"managedFields": [{"manager": "kustomize-controller", "fieldsV1": {"f:spec": {}}}]}}]}`,
	"get gitrepositories.source.toolkit.fluxcd.io -A -o json --show-managed-fields": `!error: ` + notServed + ` "gitrepositories"`,
	"get nodes -o json": `{"items": [
	  {"metadata": {"name": "n1"}, "status": {"addresses": [{"type": "InternalIP", "address": "10.0.0.1"}]}},
	  {"metadata": {"name": "n2"}, "status": {"addresses": [{"type": "Hostname", "address": "n2"}, {"type": "InternalIP", "address": "fd00::2"}]}}]}`,
	"get pods -n kube-system -o json": `{"items": [
	  {"metadata": {"name": "dns"}, "spec": {"nodeName": "n1"}, "status": {"phase": "Running"}},
	  {"metadata": {"name": "old"}, "spec": {"nodeName": "n1", "hostNetwork": true}, "status": {"phase": "Failed"}},
	  {"metadata": {"name": "agent-1"}, "spec": {"nodeName": "n1", "hostNetwork": true}, "status": {"phase": "Running"}},
	  {"metadata": {"name": "agent-2"}, "spec": {"nodeName": "n2", "hostNetwork": true}, "status": {"phase": "Running"}}]}`,
}

func (w *lockWorld) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	w.calls = append(w.calls, call)
	answer, ok := w.answers[call]
	if !ok {
		answer, ok = lockWorldAnswers[call]
	}
	switch {
	case ok:
	case call == "get endpoints kubernetes -n default -o json":
		list := []map[string]string{}
		for _, a := range w.addresses {
			list = append(list, map[string]string{"ip": a})
		}
		return json.Marshal(map[string]any{"subsets": []any{map[string]any{"addresses": list, "ports": []any{
			map[string]any{"name": "other", "port": 1}, map[string]any{"name": "https", "port": 6443}}}}})
	case call == "get --raw /metrics" && len(w.down) == 0,
		call == "--server https://127.0.0.1:1 --tls-server-name kubernetes get --raw /metrics" && !slices.Contains(w.down, "10.0.0.1"),
		call == "--server https://127.0.0.1:2 --tls-server-name kubernetes get --raw /metrics" && !slices.Contains(w.down, "fd00::2"):
		answer = w.page
	default:
		answer = "!no answer"
	}
	if why, failed := strings.CutPrefix(answer, "!"); failed {
		return nil, errors.New(why)
	}
	return []byte(answer), nil
}

func (w *lockWorld) forward(_ context.Context, _ kube.Region, namespace, target string, port int) (string, func(), error) {
	w.calls = append(w.calls, fmt.Sprintf("forward %s %s %d", namespace, target, port))
	w.open++
	return "127.0.0.1:" + strings.TrimPrefix(target, "pod/agent-"), func() { w.open-- }, nil
}

func (w *lockWorld) report() (*lockRegionReport, error) {
	return ctlLockCheck{kubectl: w.kubectl, forward: w.forward}.report(context.Background(), kube.Region{ID: "region-a"})
}

// The audit count of a stage, per number of API servers and per number that was
// read: a number only when every one was read, else null.
func TestLockReportAuditCount(t *testing.T) {
	const a, b = "10.0.0.1", "fd00::2"
	for name, c := range map[string]struct {
		w      *lockWorld
		down   []string
		page   string // in place of the usual page
		pods   string // in place of the usual Pods
		total  int
		read   int
		audit  string // the audit counts of the stages applications and flux
		zero   bool   // every API server was read and none counted a request of the stage applications
		unread string // a part of the reason of the first endpoint that was not read
	}{
		"one API server": {w: newLockWorld(a), total: 1, read: 1, audit: "2 1"},
		// Mutant: the counters of the API servers are not summed.
		"two API servers": {w: newLockWorld(a, b), total: 2, read: 2, audit: "4 2"},
		// Mutant: the sum of the part that was read is reported as the count of the region.
		"two API servers, one is not read": {w: newLockWorld(a, b), down: []string{b}, total: 2, read: 1,
			audit: "null (2 on the API servers that were read) null (1 on the API servers that were read)", unread: "[fd00::2]:6443: no answer"},
		"one API server that is not read":              {w: newLockWorld(a), down: []string{a}, total: 1, audit: "null null", unread: "10.0.0.1:6443: no answer"},
		"no API server is listed":                      {w: newLockWorld(), audit: "null null"},
		"an API server without the series counts zero": {w: newLockWorld(a, b), page: "# none\n", total: 2, read: 2, audit: "0 0", zero: true},
		"a node without a Pod on its host network": {w: newLockWorld(a, b), page: "# none\n", pods: `{"items": []}`, total: 2, audit: "null null",
			unread: "node n1 runs no Pod of namespace kube-system on its host network"},
		"an address of no node": {w: newLockWorld("10.0.0.9", b), page: "# none\n", total: 2, read: 1,
			audit: "null (0 on the API servers that were read) null (0 on the API servers that were read)", unread: "no node has the address 10.0.0.9"},
		"a value that is no number": {w: newLockWorld(a), page: lockSeries("flux", "audit", ctlLockPolicy, "x"), total: 1, audit: "null null", unread: `has the value "x"`},
	} {
		c.w.down = c.down
		if c.page != "" {
			c.w.page = c.page
		}
		if c.pods != "" {
			c.w.answers["get pods -n kube-system -o json"] = c.pods
		}
		r, err := c.w.report()
		if err != nil || len(r.Stages) != 2 {
			t.Errorf("%s: %+v, %v", name, r, err)
			continue
		}
		apps, zero := r.Stages[0].audit()
		flux, _ := r.Stages[1].audit()
		calls := strings.Join(c.w.calls, "\n")
		switch {
		case apps+" "+flux != c.audit || zero != c.zero:
			t.Errorf("%s: want the audit counts %s (zero %t), got %s %s (zero %t)", name, c.audit, c.zero, apps, flux, zero)
		case (r.Stages[0].Audit != nil) != (c.total > 0 && c.read == c.total):
			t.Errorf("%s: auditCount is %v with %d of %d read", name, r.Stages[0].Audit, c.read, c.total)
		case r.Endpoints.Total != c.total || r.Endpoints.Read != c.read || len(r.Endpoints.Unread) != c.total-c.read:
			t.Errorf("%s: want %d of %d endpoints read, got %+v", name, c.read, c.total, r.Endpoints)
		case c.unread != "" && !strings.Contains(r.Endpoints.Unread[0], c.unread):
			t.Errorf("%s: want the reason %q, got %v", name, c.unread, r.Endpoints.Unread)
		case c.w.open != 0:
			t.Errorf("%s: %d port forwards are left open", name, c.w.open)
		// Mutant: with several API servers, the server of the kubeconfig answers for one of them.
		case strings.Contains(calls, "forward ") == (c.total == 1), strings.Contains("\n"+calls, "\nget --raw") != (c.total == 1):
			if c.total > 0 && c.pods == "" {
				t.Errorf("%s: the API servers are read by the wrong way:\n%s", name, calls)
			}
		}
	}
}

func TestLockReportStages(t *testing.T) {
	r, err := newLockWorld("10.0.0.1").report()
	if err != nil {
		t.Fatal(err)
	}
	two, one := 2, 1
	want := []lockStage{
		{Stage: "applications", Action: "audit", Resources: []string{lockApps}, Objects: 3, Managers: map[string]int{"catalyst-api": 1, "kubectl-edit": 1}, Audit: &two},
		{Stage: "flux", Action: "deny", Resources: []string{"gitrepositories.source.toolkit.fluxcd.io", "kustomizations.kustomize.toolkit.fluxcd.io"},
			Objects: 1, Managers: map[string]int{}, Audit: &one},
	}
	if r.Policy != ctlLockPolicy || !reflect.DeepEqual(r.Stages, want) {
		t.Errorf("want the stages %+v, got %+v", want, r)
	}
	// The names the evidence of a record has always had.
	b, err := json.Marshal(r.Stages[1])
	if want := `{"stage":"flux","action":"deny","resources":["gitrepositories.source.toolkit.fluxcd.io","kustomizations.kustomize.toolkit.fluxcd.io"],` +
		`"objects":1,"nonFluxSpecManagers":{},"auditCount":1}`; err != nil || string(b) != want {
		t.Errorf("want %s, got %s (%v)", want, b, err)
	}
}

// An answer the report needs and does not get stops it.
func TestLockReportStops(t *testing.T) {
	const bindings, endpoints = "get validatingadmissionpolicybindings -o json", "get endpoints kubernetes -n default -o json"
	apps := "get " + lockApps + " -A -o json --show-managed-fields"
	for name, c := range map[string][2]string{
		"a list that fails for another reason": {apps, "!Unauthorized"},
		"a list that is not JSON":              {apps, "<html>"},
		"a list without items":                 {apps, "{}"},
		"bindings that cannot be read":         {bindings, "!Unauthorized"},
		"endpoints that cannot be read":        {endpoints, "!Unauthorized"},
	} {
		w := newLockWorld("10.0.0.1")
		w.answers[c[0]] = c[1]
		if r, err := w.report(); err == nil {
			t.Errorf("%s: the report was built: %+v", name, r)
		}
	}
}

// A stage at deny is at zero only when every API server of the region was read
// and counted nothing. A server that was not read is named; it never counts as
// zero, whatever the others counted.
func TestCtlLockEveryAPIServerIsRead(t *testing.T) {
	const a, b, empty = "10.0.0.1", "fd00::2", "# none\n"
	const stage = "stage flux: managers other than Flux own spec map[], audit count "
	for name, c := range map[string]struct {
		w    *lockWorld
		down []string
		page string   // in place of the usual page, on which the stage flux counted 1
		want []string // parts of the reason; none: the count is no fault
	}{
		"every one is read and counted 0": {w: newLockWorld(a, b), page: empty},
		"every one is read, one request each": {w: newLockWorld(a, b),
			want: []string{stage + "2"}},
		"a part is read and counted 1": {w: newLockWorld(a, b), down: []string{b},
			want: []string{stage + "null (1 on the API servers that were read)", "read 1 of 2 API servers", "[fd00::2]:6443: no answer"}},
		// Mutant: what the part that was read counted stands for the region.
		"a part is read and counted 0": {w: newLockWorld(a, b), down: []string{b}, page: empty,
			want: []string{stage + "null (0 on the API servers that were read)", "read 1 of 2 API servers", "[fd00::2]:6443: no answer"}},
		// Mutant: a count that nobody read is zero.
		"the only one is not read": {w: newLockWorld(a), down: []string{a}, page: empty,
			want: []string{stage + "null", "read 0 of 1 API servers", "10.0.0.1:6443: no answer"}},
		"none of two is read": {w: newLockWorld(a, b), down: []string{a, b}, page: empty,
			want: []string{stage + "null", "read 0 of 2 API servers", "10.0.0.1:6443: no answer", "[fd00::2]:6443: no answer"}},
		"none is listed": {w: newLockWorld(), page: empty,
			want: []string{stage + "null", "the region lists no API server"}},
	} {
		c.w.down = c.down
		if c.page != "" {
			c.w.page = c.page
		}
		got := runCheck(t, "none", ctlLockCheck{kubectl: c.w.kubectl, forward: c.w.forward}, &CheckContext{}).run.Checks[0]
		if len(c.want) == 0 && strings.Contains(got.Reason, "audit count") {
			t.Errorf("%s: the audit count is a fault: %+v", name, got)
		}
		for _, want := range c.want {
			if got.Status != Fail || !strings.Contains(got.Reason, want) {
				t.Errorf("%s: want FAIL with %q, got %+v", name, want, got)
			}
		}
	}
}
