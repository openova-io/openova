package suite

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// The fixtures: the name servers of regions a and b are 203.0.113.1 and
// 203.0.113.2 (check_peer_ports_test.go); the registry lists the edges
// 198.51.100.1 (region a) and 198.51.100.2 (region b), in that order.

const efEdgeA, efEdgeB = "198.51.100.1", "198.51.100.2"

// efRegistry are the first region's ConfigMaps of flux-system with the edges
// and without the name servers' switch: a cloud whose balancer has no port 53,
// so the name servers answer, and are delegated to, on the control plane.
func efRegistry(edges ...string) string { return efMaps("", edges...) }

func efMaps(edgeOnly string, edges ...string) string {
	return efMapsIn("sovereign-variables", edgeOnly, edges...)
}

// efMapsIn is efMaps with the switch in the ConfigMap named where: each pack
// keeps it in sovereign-variables or in provider-variables.
func efMapsIn(where, edgeOnly string, edges ...string) string {
	regions := []string{}
	for _, e := range edges {
		regions = append(regions, `{"cloudRegion":"x","edgeAddress":"`+e+`"}`)
	}
	data := map[string]obj{"sovereign-variables": {"SOVEREIGN_FQDN": "sov.test"}, "provider-variables": {"CLUSTER_MESH": "x"}}
	if edgeOnly != "" {
		data[where][nameServersSwitch] = edgeOnly
	}
	return kubeList(obj{"metadata": obj{"name": "sovereign-variables", "namespace": "flux-system"}, "data": data["sovereign-variables"]},
		obj{"metadata": obj{"name": "provider-variables", "namespace": "flux-system"}, "data": data["provider-variables"]},
		obj{"metadata": obj{"name": "sovereign-network-registry", "namespace": "flux-system"},
			"data": obj{"NETWORK_REGISTRY_JSON": `{"regions":[` + strings.Join(regions, ",") + `]}`}})
}

func init() {
	base := fakeAnswers["peer-ports"]
	with := func(registry string) map[string]string {
		return map[string]string{"a nodes": base["a nodes"], "b nodes": base["b nodes"], "* configmaps flux-system": registry}
	}
	fakeAnswers["entry-failover"] = with(efRegistry(efEdgeA, efEdgeB))
	fakeAnswers["entry-failover-one-edge"] = with(efRegistry(efEdgeA))
	fakeAnswers["entry-failover-no-registry"] = with(kubeList())
}

// efServers are the two name servers answering the apex and the wildcard with
// answerA (region a) and answerB (region b).
func efServers(answerA, answerB string) map[string]*zdServer {
	s := func(answer string) *zdServer {
		return &zdServer{authoritative: true, rcode: 3, records: map[string][]string{
			"sov.test. 1": {answer}, "entry-probe.sov.test. 1": {answer}}}
	}
	return map[string]*zdServer{"203.0.113.1": s(answerA), "203.0.113.2": s(answerB)}
}

// fakeEdges replaces entryPortDial: port 443 of an address in open accepts.
func fakeEdges(t *testing.T, open ...string) {
	t.Helper()
	saved, savedWithin, savedEvery := entryPortDial, entryFailoverWithin, entryFailoverEvery
	t.Cleanup(func() { entryPortDial, entryFailoverWithin, entryFailoverEvery = saved, savedWithin, savedEvery })
	entryFailoverWithin, entryFailoverEvery = 300*time.Millisecond, 20*time.Millisecond
	entryPortDial = func(_ context.Context, _, address string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(address)
		for _, o := range open {
			if host == o && port == "443" {
				c, s := net.Pipe()
				_ = s.Close()
				return c, nil
			}
		}
		return nil, errors.New("connection refused")
	}
}

func TestEntryFailoverCheck(t *testing.T) {
	if _, ok := registry[entryFailoverID]; !ok || entryFailoverID != "NET-G14" {
		t.Fatalf("check %s is not registered", entryFailoverID)
	}
	if entryFailoverWithin != 60*time.Second {
		t.Fatalf("the check waits %s; want 60s", entryFailoverWithin)
	}
	run := func(t *testing.T, scenario string, servers map[string]*zdServer, open ...string) *runner {
		t.Helper()
		fakeZoneServers(t, servers)
		fakeEdges(t, open...)
		return runCheck(t, scenario, entryFailoverCheck{}, &CheckContext{}, discovered()...)
	}
	passes := func(t *testing.T, r *runner) {
		t.Helper()
		if got := r.run.Checks[0]; got.Status != Pass {
			t.Fatalf("want PASS, got %+v; failed steps %v", got, failedSteps(r))
		}
		if len(r.run.Steps) != 3 || r.run.Steps[1].ID != "ENTRY-1" || r.run.Steps[2].ID != "ENTRY-2" {
			t.Fatalf("steps %d, want D0.1, ENTRY-1, ENTRY-2", len(r.run.Steps))
		}
	}
	fails := func(t *testing.T, r *runner, want string) {
		t.Helper()
		got := r.run.Checks[0]
		if got.Status != Fail || !strings.Contains(got.Reason, want) {
			t.Fatalf("want FAIL holding %q, got %+v", want, got)
		}
	}

	t.Run("both edges open: every region answers the first region's edge", func(t *testing.T) {
		passes(t, run(t, "entry-failover", efServers(efEdgeA, efEdgeA), efEdgeA, efEdgeB))
	})
	t.Run("the first region's edge closed: every region answers the second region's edge", func(t *testing.T) {
		passes(t, run(t, "entry-failover", efServers(efEdgeB, efEdgeB), efEdgeB))
	})
	t.Run("an answer that does not follow a closed edge fails", func(t *testing.T) {
		fails(t, run(t, "entry-failover", efServers(efEdgeA, efEdgeA), efEdgeB),
			`answers sov.test. with "198.51.100.1", the first open edge is "198.51.100.2"`)
	})
	t.Run("an answer in the wrong region order fails", func(t *testing.T) {
		fails(t, run(t, "entry-failover", efServers(efEdgeA, efEdgeB), efEdgeA, efEdgeB),
			`203.0.113.2 answers sov.test. with "198.51.100.2", the first open edge is "198.51.100.1"`)
	})
	t.Run("an answer that is no edge address fails", func(t *testing.T) {
		fails(t, run(t, "entry-failover", efServers(efEdgeA, "192.0.2.10"), efEdgeA, efEdgeB),
			`region region-b: the name server 203.0.113.2 answers sov.test. with "192.0.2.10", not one edge address`)
	})
	t.Run("a name server that does not answer the wildcard fails", func(t *testing.T) {
		servers := efServers(efEdgeA, efEdgeA)
		delete(servers["203.0.113.2"].records, "entry-probe.sov.test. 1")
		fails(t, run(t, "entry-failover", servers, efEdgeA, efEdgeB), "entry-probe.sov.test.: the answer is NXDOMAIN")
	})
	t.Run("no open edge is not measured", func(t *testing.T) {
		fails(t, run(t, "entry-failover", efServers(efEdgeA, efEdgeA)), "accepts a connection on port 443: not measured")
	})
	t.Run("a registry of one edge fails", func(t *testing.T) {
		fails(t, run(t, "entry-failover-one-edge", efServers(efEdgeA, efEdgeA), efEdgeA), "lists 1 edge address")
	})
	t.Run("no registry fails", func(t *testing.T) {
		fails(t, run(t, "entry-failover-no-registry", efServers(efEdgeA, efEdgeA), efEdgeA), "has no ConfigMap flux-system/sovereign-network-registry")
	})
	t.Run("a Sovereign of one region skips both steps", func(t *testing.T) {
		t.Setenv(fakeKubectlEnv, "entry-failover")
		r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: discovered()}}
		cc := &CheckContext{Regions: fakeRegions(t)[:1]}
		r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(entryFailoverID, StateExpectedFail)}}, []Check{entryFailoverCheck{}}, cc, true)
		if len(r.run.Steps) != 3 || r.run.Steps[1].Status != Skip || r.run.Steps[2].Status != Skip {
			t.Fatalf("want two SKIP steps, got %+v", r.run.Steps)
		}
	})
}
