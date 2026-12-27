package suite

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

func outsideConfigMap(namespace, name string, data obj) obj {
	return obj{"kind": "ConfigMap", "metadata": obj{"namespace": namespace, "name": name}, "data": data}
}

func outsideJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// outsideFactsOf is catalyst-infra/infrastructure-facts of region b, whose
// module gave address for it; "" is a module that does not give the key.
func outsideFactsOf(address string) obj {
	facts := obj{"region_code": "b"}
	if address != "" {
		facts[outsideFactsKey] = outsideJSON(map[string]string{"a": "203.0.113.1", "b": address})
	}
	return outsideConfigMap(outsideFactsNS, outsideFactsName, obj{outsideFactsFile: outsideJSON(facts)})
}

// outsideTunnelOf is the pair of ConfigMaps that give the site tunnel's
// endpoint of region b; "" is a registry whose own entry has no site tunnel.
func outsideTunnelOf(endpoint string) []obj {
	own := obj{"clusterName": "mesh-b", "clusterID": 2}
	if endpoint != "" {
		own["siteTunnel"] = obj{"endpoint": endpoint}
	}
	registry := obj{"regions": []obj{{"clusterName": "mesh-a", "clusterID": 1, "siteTunnel": obj{"endpoint": "203.0.113.1"}}, own}}
	return []obj{
		outsideConfigMap("kube-system", "cilium-config", obj{"cluster-name": "mesh-b", "cluster-id": "2"}),
		outsideConfigMap(outsideRegistryNS, outsideRegistry, obj{outsideRegistryKey: outsideJSON(registry)}),
	}
}

func outsideObjects(t *testing.T, list ...obj) []kube.Object {
	t.Helper()
	var out []kube.Object
	if err := json.Unmarshal([]byte(outsideJSON(list)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

var (
	outsideInside = peerNode("b-cp1", "control-plane", "InternalIP", "10.30.0.5")
	outsideCA     = outsideConfigMap("default", "kube-root-ca.crt", obj{"ca.crt": "the authority of region b"})
)

func init() {
	nodesA := kubeList(peerNode("a-cp1", "control-plane", "InternalIP", "10.20.0.5", "ExternalIP", "203.0.113.1"))
	for name, maps := range map[string][]obj{
		"outside-facts":     append([]obj{outsideCA, outsideFactsOf("203.0.113.2")}, outsideTunnelOf("")...),
		"outside-tunnel":    append([]obj{outsideCA}, outsideTunnelOf("203.0.113.2")...),
		"outside-none":      append([]obj{outsideCA, outsideFactsOf("")}, outsideTunnelOf("")...),
		"outside-two":       append([]obj{outsideCA, outsideFactsOf("203.0.113.2")}, outsideTunnelOf("192.0.2.44")...),
		"outside-authority": {outsideFactsOf("203.0.113.2")},
	} {
		fakeAnswers[name] = map[string]string{"a nodes": nodesA, "b nodes": kubeList(outsideInside), "b configmaps": kubeList(maps...)}
	}
	// The scenarios of the other checks with region b as in outside-facts and
	// as in outside-none, and with the name servers on the edge pool.
	for _, base := range []string{"name-servers", "zone-delegated", "entry-failover", "edge-listeners"} {
		for suffix, change := range map[string]map[string]string{
			"-recorded":   {"b configmaps": fakeAnswers["outside-facts"]["b configmaps"]},
			"-no-address": {"b configmaps": fakeAnswers["outside-none"]["b configmaps"]},
			"-on-edge":    {"* configmaps flux-system": efMaps("true", efEdgeA, efEdgeB)},
			// A pack with a balancer and the switch off; region b's Node has
			// an outside address of its own, which the delegation does not name.
			"-balancer-off": {"* configmaps flux-system": efMaps("false", efEdgeA, efEdgeB),
				"b nodes": kubeList(edgeNode("b-edge1", "InternalIP", "10.30.0.9"), peerNode("b-cp1", "control-plane", "ExternalIP", "203.0.113.2"))},
			// Two clouds, each with its own place of the switch.
			"-two-clouds": {"a configmaps flux-system": efMapsIn("provider-variables", "true", efEdgeA, efEdgeB),
				"b configmaps flux-system": efMaps("true", efEdgeA, efEdgeB)},
		} {
			m := map[string]string{}
			for _, from := range []map[string]string{fakeAnswers[base], {"b nodes": kubeList(edgeNode("b-edge1", "InternalIP", "10.30.0.9"), outsideInside)}, change} {
				for k, v := range from {
					m[k] = v
				}
			}
			// "b configmaps" is every namespace of region b, and a fake's answer
			// for a region wins over the answer for each region.
			if every, has := m["* configmaps flux-system"]; has {
				if _, own := m["b configmaps flux-system"]; !own {
					m["b configmaps flux-system"] = every
				}
			}
			fakeAnswers[base+suffix] = m
		}
	}
}

// outsideNowhere is what each check says of a region whose outside address
// neither a Node nor a record states.
const outsideNowhere = "no control-plane node of region region-b has an ExternalIP address, and the installation records no outside address for the region"

// The other checks that dial a region from outside judge a region whose Node
// states no ExternalIP by the same record: green when the record is right, red
// when it is old and when there is none, and never by the control plane's
// address where the name servers run on the edge pool.
func TestOutsideAddressOfTheOtherChecks(t *testing.T) {
	saved := outsideAPIServes
	defer func() { outsideAPIServes = saved }()
	onEdge := zdServers(func(m map[string]*zdServer) {
		m[efEdgeA], m[efEdgeB] = m["203.0.113.1"], m["203.0.113.2"]
		delete(m, "203.0.113.1")
		delete(m, "203.0.113.2")
		for _, resolver := range []string{"1.1.1.1", "9.9.9.9"} {
			m[resolver].records["ns1.sov.test. 1"], m[resolver].records["ns2.sov.test. 1"] = []string{efEdgeA}, []string{efEdgeB}
		}
	})
	// The name servers answer at the edge addresses, and the parent zone names
	// the control planes' addresses.
	wrongGlue := zdServers(nil)
	wrongGlue[efEdgeA], wrongGlue[efEdgeB] = wrongGlue["203.0.113.1"], wrongGlue["203.0.113.2"]
	entry := efServers(efEdgeA, efEdgeA)
	entryOnEdge := map[string]*zdServer{efEdgeA: entry["203.0.113.1"], efEdgeB: entry["203.0.113.2"]}
	zone := func(servers map[string]*zdServer) func(*testing.T) {
		return func(t *testing.T) { fakeZoneServers(t, servers) }
	}
	failover := func(servers map[string]*zdServer) func(*testing.T) {
		return func(t *testing.T) { fakeZoneServers(t, servers); fakeEdges(t, efEdgeA, efEdgeB) }
	}
	names := func(t *testing.T) { fakeNameServers(t, nil) }
	namesOnEdge := func(t *testing.T) { fakeNameServers(t, edgesAnswer(nil)) }
	listeners := func(open ...string) func(*testing.T) {
		return func(t *testing.T) { fakeEdgeNet(t, edgesAnswer(nil), open...) }
	}
	old := errors.New("x509: certificate signed by unknown authority")
	const isOld = "recorded in catalyst-infra/infrastructure-facts, does not serve the API of region region-b, so the record is old or wrong: x509"
	for _, c := range []struct {
		scenario string
		check    Check
		net      func(*testing.T)
		serves   error
		want     string // "" = PASS, else a part of the reason of the FAIL
	}{
		{"name-servers-recorded", nameServersCheck{}, names, nil, ""},
		{"name-servers-recorded", nameServersCheck{}, names, old, isOld},
		{"name-servers-no-address", nameServersCheck{}, names, nil, outsideNowhere},
		{"zone-delegated-recorded", zoneDelegatedCheck{}, zone(zdServers(nil)), nil, ""},
		{"zone-delegated-recorded", zoneDelegatedCheck{}, zone(zdServers(nil)), old, isOld},
		{"zone-delegated-no-address", zoneDelegatedCheck{}, zone(zdServers(nil)), nil, outsideNowhere},
		{"zone-delegated-on-edge", zoneDelegatedCheck{}, zone(onEdge), nil, ""},
		{"zone-delegated-on-edge", zoneDelegatedCheck{}, zone(zdServers(nil)), nil, efEdgeA},
		{"zone-delegated-balancer-off", zoneDelegatedCheck{}, zone(onEdge), nil, ""},
		{"zone-delegated-balancer-off", zoneDelegatedCheck{}, zone(wrongGlue), nil, efEdgeA},
		{"zone-delegated-two-clouds", zoneDelegatedCheck{}, zone(onEdge), nil, ""},
		{"zone-delegated-two-clouds", zoneDelegatedCheck{}, zone(wrongGlue), nil, efEdgeA},
		{"name-servers-two-clouds", nameServersCheck{}, namesOnEdge, nil, ""},
		{"entry-failover-balancer-off", entryFailoverCheck{}, failover(entryOnEdge), nil, ""},
		{"entry-failover-two-clouds", entryFailoverCheck{}, failover(entryOnEdge), nil, ""},
		{"entry-failover-recorded", entryFailoverCheck{}, failover(entry), nil, ""},
		{"entry-failover-recorded", entryFailoverCheck{}, failover(entry), old, isOld},
		{"entry-failover-no-address", entryFailoverCheck{}, failover(entry), nil, outsideNowhere},
		{"entry-failover-on-edge", entryFailoverCheck{}, failover(entryOnEdge), nil, ""},
		{"entry-failover-on-edge", entryFailoverCheck{}, failover(entry), nil, efEdgeA},
		{"edge-listeners-recorded", edgeListenersCheck{}, listeners(), nil, ""},
		{"edge-listeners-recorded", edgeListenersCheck{}, listeners("203.0.113.2:443"), nil, "203.0.113.2 answers on port 443 over tcp from outside"},
		{"edge-listeners-recorded", edgeListenersCheck{}, listeners("-203.0.113.2:6443"), nil, "203.0.113.2: not judged: port 6443, which must be open there, does not answer"},
		{"edge-listeners-recorded", edgeListenersCheck{}, listeners(), old, isOld},
		{"edge-listeners-no-address", edgeListenersCheck{}, listeners(), nil, outsideNowhere},
	} {
		t.Run(c.scenario+" "+c.want, func(t *testing.T) {
			c.net(t)
			outsideAPIServes = func(context.Context, string, string) error { return c.serves }
			got := runCheck(t, c.scenario, c.check, &CheckContext{}, discovered()...).run.Checks[0]
			if c.want == "" && got.Status != Pass {
				t.Errorf("want PASS, got %+v", got)
			}
			if c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)) {
				t.Errorf("want FAIL with %q, got %+v", c.want, got)
			}
		})
	}
}

// Both checks take a region's address from the Node or else from the record,
// and a region without one, or with an old one, is never green.
func TestOutsideAddressChecks(t *testing.T) {
	saved := outsideAPIServes
	defer func() { outsideAPIServes = saved }()
	old := errors.New("x509: certificate signed by unknown authority")
	for name, c := range map[string]struct {
		scenario string
		serves   error
		want     string // "" = PASS, else a part of the reason of the FAIL
		from     string // the evidence of region b
	}{
		"the Node has an ExternalIP":         {"peer-ports", old, "", outsideFromNode},
		"the infrastructure facts record it": {"outside-facts", nil, "", "catalyst-infra/infrastructure-facts"},
		"the site tunnel records it":         {"outside-tunnel", nil, "", "flux-system/sovereign-network-registry"},
		"neither": {"outside-none", nil, "no control-plane node of region region-b has an ExternalIP address, and the installation records no outside address for the region: " +
			"the ConfigMap catalyst-infra/infrastructure-facts holds none under control_plane_public_ips_json, and the ConfigMap flux-system/sovereign-network-registry names no siteTunnel.endpoint for it", ""},
		"two records that differ":             {"outside-two", nil, "two outside addresses, 203.0.113.2 in catalyst-infra/infrastructure-facts and 192.0.2.44 in flux-system/sovereign-network-registry: one of them is old", ""},
		"another machine has the address now": {"outside-facts", old, "203.0.113.2:6443, recorded in catalyst-infra/infrastructure-facts, does not serve the API of region region-b, so the record is old or wrong: x509", ""},
		"no authority to compare it with":     {"outside-authority", nil, "region region-b has no ConfigMap default/kube-root-ca.crt", ""},
	} {
		fakePeerDial(t, nil)
		asked := []string{}
		outsideAPIServes = func(_ context.Context, target, authority string) error {
			asked = append(asked, target+" "+authority)
			return c.serves
		}
		deploy := &CheckContext{Deploy: &DeploymentInfo{PeerPortsOutside: peerClosed(),
			APIPortOutside: map[string]string{"203.0.113.1": "timeout", "203.0.113.2": "timeout"}}}
		for id, r := range map[string]*runner{
			apiPortID:   runCheck(t, c.scenario, apiPortCheck{}, deploy),
			peerPortsID: runCheck(t, c.scenario, peerPortsCheck{}, deploy, d010(Pass, "")),
		} {
			got := r.run.Checks[0]
			switch {
			case c.want == "" && got.Status != Pass:
				t.Errorf("%s: %s: want PASS, got %+v", name, id, got)
			case c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)):
				t.Errorf("%s: %s: want FAIL with %q, got %+v", name, id, c.want, got)
			}
			if from := r.run.Steps[len(r.run.Steps)-1].Evidence["addresses_from"]; c.from != "" && from != c.from {
				t.Errorf("%s: %s: the evidence names %v as the source, want %s", name, id, from, c.from)
			}
			note, _ := r.run.Steps[len(r.run.Steps)-1].Evidence["addresses_note"].(string)
			if want := c.from != "" && c.from != outsideFromNode; c.want == "" && strings.Contains(note, "taken from the installation's record ("+c.from+"), not from the Node") != want {
				t.Errorf("%s: %s: the evidence says of its source %q", name, id, note)
			}
		}
		for _, a := range asked {
			if a != "203.0.113.2:6443 the authority of region b" {
				t.Errorf("%s: the certificate of %q was asked", name, a)
			}
		}
		if wantAsked := c.scenario == "outside-facts" || c.scenario == "outside-tunnel"; (len(asked) == 2) != wantAsked {
			t.Errorf("%s: certificates asked: %q", name, asked)
		}
	}
}

func TestOutsideAddresses(t *testing.T) {
	broken := func(namespace, name, key string) []obj {
		return []obj{outsideConfigMap(namespace, name, obj{key: "{"}), outsideTunnelOf("")[0]}
	}
	outer := peerNode("b-cp1", "control-plane", "ExternalIP", "2001:DB8::1")
	for name, c := range map[string]struct {
		nodes []obj
		maps  []obj
		want  string // the addresses
		err   string
	}{
		"both records agree":                {[]obj{outsideInside}, append(outsideTunnelOf("203.0.113.2"), outsideFactsOf("203.0.113.2")), "203.0.113.2", ""},
		"a worker's ExternalIP is not it":   {[]obj{peerNode("b-w1", "", "ExternalIP", "198.51.100.9"), outsideInside}, []obj{outsideFactsOf("203.0.113.2")}, "203.0.113.2", ""},
		"one form for one address":          {[]obj{outer}, nil, "2001:db8::1", ""},
		"the registry without its own name": {[]obj{outsideInside}, outsideTunnelOf("203.0.113.2")[1:], "", "records no outside address"},
		"the same name in another namespace": {[]obj{outsideInside}, []obj{outsideConfigMap("default", outsideFactsName,
			obj{outsideFactsFile: outsideJSON(obj{"region_code": "b", outsideFactsKey: `{"b":"203.0.113.2"}`})})}, "", "records no outside address"},
		"a Node address that is none":     {[]obj{peerNode("b-cp1", "control-plane", "ExternalIP", "b.example")}, nil, "", `the ExternalIP "b.example" of node b-cp1 is not an IP address`},
		"a recorded address that is none": {[]obj{outsideInside}, []obj{outsideFactsOf("b.example")}, "", `records "b.example", which is not an IP address`},
		"two machines, one record":        {[]obj{outsideInside, peerNode("b-cp2", "control-plane", "InternalIP", "10.30.0.7")}, []obj{outsideFactsOf("203.0.113.2")}, "", "has 2 control-plane nodes without an ExternalIP address"},
		"facts that cannot be read":       {[]obj{outsideInside}, broken(outsideFactsNS, outsideFactsName, outsideFactsFile), "", "is not a JSON object"},
		"a registry that cannot be read":  {[]obj{outsideInside}, broken(outsideRegistryNS, outsideRegistry, outsideRegistryKey), "", "cannot be read"},
	} {
		got, err := outsideAddresses("region-b", outsideObjects(t, c.nodes...), func() ([]kube.Object, error) { return outsideObjects(t, c.maps...), nil })
		if c.err == "" && (err != nil || strings.Join(got.Addresses, " ") != c.want) {
			t.Errorf("%s: got %v %v, want %s", name, got, err, c.want)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err) || len(got.Addresses) != 0) {
			t.Errorf("%s: got %v %v, want an error with %q", name, got, err, c.err)
		}
	}
	// The record is read only when no Node states an address, and a record
	// that cannot be read is an error.
	fail := func() ([]kube.Object, error) { return nil, errors.New("configmaps is forbidden") }
	if got, err := outsideAddresses("region-b", outsideObjects(t, outer), fail); err != nil || got.Recorded {
		t.Errorf("a Node with an ExternalIP: got %v %v", got, err)
	}
	if _, err := outsideAddresses("region-b", outsideObjects(t, outsideInside), fail); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("a record that is refused: got %v", err)
	}
}

func TestWriteOutsideAddresses(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, docs ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Join(docs, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a := file("a.json", kubeList(peerNode("a-cp1", "control-plane", "ExternalIP", "203.0.113.9")))
	b := file("b.json", kubeList(outsideInside), outsideJSON(outsideFactsOf("203.0.113.2")))
	bare := file("bare.json", kubeList(outsideInside))
	bad := file("bad.json", "Error from server")
	for name, c := range map[string]struct {
		files     []string
		want, err string
	}{
		"sorted":              {[]string{a, b}, "203.0.113.2,203.0.113.9\n", ""},
		"each once":           {[]string{b, b}, "203.0.113.2\n", ""},
		"a region without":    {[]string{a, bare}, "", "no control-plane node of region bare has an ExternalIP address"},
		"not what kubectl is": {[]string{bad}, "", "is not a list of JSON objects"},
		"a file that is not":  {[]string{filepath.Join(dir, "c.json")}, "", "region c:"},
		"no file":             {nil, "", "name one file for each region"},
	} {
		var out strings.Builder
		err := WriteOutsideAddresses(c.files, &out)
		if out.String() != c.want || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: got %q %v, want %q %q", name, out.String(), err, c.want, c.err)
		}
	}
}

// The handshake itself, against a server: the region's own authority passes
// although the certificate does not name the address, another one does not.
func TestOutsideAPIServes(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	target := server.Listener.Addr().String()
	own := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another region"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	other := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	if err := outsideAPIServes(context.Background(), target, own); err != nil {
		t.Errorf("the region's own authority: %v", err)
	}
	if err := outsideAPIServes(context.Background(), target, other); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Errorf("the authority of another region: got %v", err)
	}
	if err := outsideAPIServes(context.Background(), target, "none"); err == nil {
		t.Error("an authority that is no certificate passed")
	}
	server.Close()
	if err := outsideAPIServes(context.Background(), target, own); err == nil {
		t.Error("a machine that does not answer passed")
	}
}
