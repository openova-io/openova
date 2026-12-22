package suite

import (
	"context"
	"encoding/binary"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fixtures: region a has the control-plane address 203.0.113.1, region b
// 203.0.113.2 (the nodes of check NET-G01, check_peer_ports_test.go);
// discovered() names the Sovereign sov.test.

const (
	zdSOA     = "ns1.sov.test. hostmaster.sov.test. 7 10800 3600 604800 300"
	zdConsole = "192.0.2.10"
)

// zdServer is what one fake DNS server holds: "<name> <type>" to the data of
// its answer records (A: an address, NS: a name, SOA: the seven fields), an
// rcode for every name it does not hold, and whether it sets AA.
type zdServer struct {
	records       map[string][]string
	authoritative bool
	rcode         byte
	failFirst     int // answers SERVFAIL to the first failFirst queries
}

func zdOwn() zdServer {
	return zdServer{authoritative: true, rcode: 3, records: map[string][]string{
		"sov.test. 6": {zdSOA}, "console.sov.test. 1": {zdConsole},
	}}
}

func zdResolver() zdServer {
	return zdServer{rcode: 3, records: map[string][]string{
		"sov.test. 6":         {strings.Replace(zdSOA, " 7 ", " 6 ", 1)}, // a cached, older serial
		"console.sov.test. 1": {zdConsole},
		"sov.test. 2":         {"ns1.sov.test.", "ns2.sov.test."},
		"ns1.sov.test. 1":     {"203.0.113.1"},
		"ns2.sov.test. 1":     {"203.0.113.2"},
	}}
}

func zdName(name string) []byte {
	out := []byte{}
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		out = append(append(out, byte(len(l))), l...)
	}
	return append(out, 0)
}

// reply answers the query q; the owner of the first record is a pointer to
// the question, the others are written out.
func (s zdServer) reply(q []byte) []byte {
	name, next, err := dnsReadName(q, 12)
	if err != nil {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[next : next+2])
	out := append([]byte{}, q[:next+4]...)
	out[2], out[3] = 0x80, 0
	if s.authoritative {
		out[2] |= 0x04
	}
	data := s.records[name+" "+strconv.Itoa(int(qtype))]
	if len(data) == 0 {
		out[3] = s.rcode
		return out
	}
	count, _ := dnsLength(make([]byte, len(data)))
	copy(out[6:8], count)
	for i, d := range data {
		var rdata []byte
		switch qtype {
		case dnsTypeA:
			rdata = net.ParseIP(d).To4()
		case dnsTypeNS:
			rdata = zdName(d)
		case dnsTypeSOA:
			f := strings.Fields(d)
			rdata = append(zdName(f[0]), zdName(f[1])...)
			for _, n := range f[2:] {
				v, _ := strconv.ParseUint(n, 10, 32)
				rdata = binary.BigEndian.AppendUint32(rdata, uint32(v))
			}
		}
		owner := zdName(name)
		if i == 0 {
			owner = []byte{0xc0, 0x0c}
		}
		rr := append(owner, byte(qtype>>8), byte(qtype), 0, 1, 0, 0, 0, 60)
		size, _ := dnsLength(rdata)
		rr = append(rr, size...)
		out = append(out, append(rr, rdata...)...)
	}
	return out
}

// fakeZoneServers replaces nameServersDial: a UDP dial of <address>:53 reaches
// a fake server on 127.0.0.1 that answers as servers[address]; an address
// that servers does not name never answers.
func fakeZoneServers(t *testing.T, servers map[string]*zdServer) {
	t.Helper()
	var mu sync.Mutex
	saved, savedTimeout, savedWithin, savedEvery := nameServersDial, nameServersTimeout, zoneDelegatedWithin, zoneDelegatedEvery
	t.Cleanup(func() {
		nameServersDial, nameServersTimeout, zoneDelegatedWithin, zoneDelegatedEvery = saved, savedTimeout, savedWithin, savedEvery
	})
	nameServersTimeout, zoneDelegatedWithin, zoneDelegatedEvery = 200*time.Millisecond, 300*time.Millisecond, 20*time.Millisecond
	nameServersDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(address)
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 512)
			n, from, err := pc.ReadFrom(buf)
			mu.Lock()
			s, ok := servers[host]
			reply := []byte(nil)
			if ok && err == nil {
				if s.failFirst > 0 {
					s.failFirst--
					reply = append([]byte{}, buf[:n]...)
					reply[2], reply[3] = 0x80, 2
				} else {
					reply = s.reply(buf[:n])
				}
			}
			mu.Unlock()
			if reply != nil {
				_, _ = pc.WriteTo(reply, from)
			}
		}()
		return (&net.Dialer{}).DialContext(ctx, network, pc.LocalAddr().String())
	}
}

func zdServers(change func(own map[string]*zdServer)) map[string]*zdServer {
	a, b, r1, r2 := zdOwn(), zdOwn(), zdResolver(), zdResolver()
	m := map[string]*zdServer{"203.0.113.1": &a, "203.0.113.2": &b, "1.1.1.1": &r1, "9.9.9.9": &r2}
	if change != nil {
		change(m)
	}
	return m
}

func zdCertificate(ready string) obj {
	return obj{"metadata": obj{"name": "sovereign-wildcard-tls-sov-test", "namespace": "kube-system"},
		"spec":   obj{"dnsNames": []any{"*.sov.test", "sov.test"}, "issuerRef": obj{"name": "letsencrypt-dns01-prod-powerdns", "kind": "ClusterIssuer"}},
		"status": obj{"conditions": kubeConditions("Ready", ready)}}
}

// zdIssuer is a ClusterIssuer with one webhook solver per pair "host" or
// "host zone" (a solver with the selector dnsZones [zone]); "http01" is a
// solver that is no webhook, "update:<nameserver>" an rfc2136 solver signed with
// the key acme-challenge, "unsigned:<nameserver>" one without a key.
func zdIssuer(solvers ...string) obj {
	list := []any{}
	for _, s := range solvers {
		f := strings.Fields(s)
		solver := obj{"dns01": obj{"webhook": obj{"groupName": "acme.powerdns.openova.io", "config": obj{"host": f[0]}}}}
		if f[0] == "http01" {
			solver = obj{"http01": obj{}}
		}
		if server, ok := strings.CutPrefix(f[0], "update:"); ok {
			solver = obj{"dns01": obj{"rfc2136": obj{"nameserver": server, "tsigKeyName": "acme-challenge", "tsigAlgorithm": "HMACSHA256",
				"tsigSecretSecretRef": obj{"name": "acme-challenge-key", "key": "password"}}}}
		}
		if server, ok := strings.CutPrefix(f[0], "unsigned:"); ok {
			solver = obj{"dns01": obj{"rfc2136": obj{"nameserver": server}}}
		}
		if len(f) > 1 {
			solver["selector"] = obj{"dnsZones": []any{f[1]}}
		}
		list = append(list, solver)
	}
	return obj{"metadata": obj{"name": "letsencrypt-dns01-prod-powerdns"}, "spec": obj{"acme": obj{"solvers": list}}}
}

func init() {
	base := fakeAnswers["peer-ports"]
	with := func(cert obj, issuer obj) map[string]string {
		m := map[string]string{"a nodes": base["a nodes"], "b nodes": base["b nodes"],
			"* certificates.cert-manager.io kube-system": kubeList(cert),
			"* clusterissuers.cert-manager.io":           kubeList(issuer)}
		return m
	}
	// pair gives each region an issuer of its own.
	pair := func(a, b obj) map[string]string {
		m := with(zdCertificate("True"), a)
		delete(m, "* clusterissuers.cert-manager.io")
		m["a clusterissuers.cert-manager.io"], m["b clusterissuers.cert-manager.io"] = kubeList(a), kubeList(b)
		return m
	}
	own, central := "http://powerdns.powerdns.svc.cluster.local:8081", "https://pdns.parent.example.net"
	update := "powerdns.powerdns.svc.cluster.local:53 sov.test"
	// as kit slot 49 renders the issuer of the own zone: the writer region by the API, the other by signed updates, each to its own PowerDNS
	fakeAnswers["zone-delegated"] = pair(zdIssuer(own+" sov.test"), zdIssuer("update:"+update))
	fakeAnswers["zone-delegated-promoted"] = pair(zdIssuer("update:"+update), zdIssuer(own+" sov.test"))
	fakeAnswers["zone-delegated-two-writers"] = with(zdCertificate("True"), zdIssuer(own+" sov.test"))
	fakeAnswers["zone-delegated-no-writer"] = with(zdCertificate("True"), zdIssuer("update:"+update))
	fakeAnswers["zone-delegated-unsigned"] = pair(zdIssuer(own+" sov.test"), zdIssuer("unsigned:"+update))
	fakeAnswers["zone-delegated-far-update"] = pair(zdIssuer(own+" sov.test"), zdIssuer("update:198.51.100.7:53 sov.test"))
	fakeAnswers["zone-delegated-near-host"] = with(zdCertificate("True"), zdIssuer("http://powerdns.powerdns.svc.example.net:8081 sov.test"))
	fakeAnswers["zone-delegated-not-ready"] = with(zdCertificate("False"), zdIssuer(central, own+" sov.test"))
	fakeAnswers["zone-delegated-central-issuer"] = with(zdCertificate("True"), zdIssuer(central))
	fakeAnswers["zone-delegated-other-zone"] = with(zdCertificate("True"), zdIssuer(central, own+" other.test"))
	fakeAnswers["zone-delegated-closer-zone"] = with(zdCertificate("True"), zdIssuer(own+" test", central+" sov.test"))
	fakeAnswers["zone-delegated-no-webhook"] = with(zdCertificate("True"), zdIssuer("http01"))
	fakeAnswers["zone-delegated-no-solver"] = with(zdCertificate("True"), zdIssuer())
	fakeAnswers["zone-delegated-no-address"] = map[string]string{"a nodes": base["a nodes"], "b nodes": fakeAnswers["peer-ports-no-address"]["b nodes"]}
}

func TestZoneDelegatedCheck(t *testing.T) {
	if _, ok := registry[zoneDelegatedID]; !ok || zoneDelegatedID != "SOV-G19" {
		t.Fatalf("check %s is not registered", zoneDelegatedID)
	}
	if zoneDelegatedWithin != 60*time.Second || strings.Join(zoneDelegatedResolvers, " ") != "1.1.1.1 9.9.9.9" {
		t.Fatalf("the check waits %s for %v; want 60s for 1.1.1.1 and 9.9.9.9", zoneDelegatedWithin, zoneDelegatedResolvers)
	}
	run := func(t *testing.T, scenario string, servers map[string]*zdServer) *runner {
		t.Helper()
		fakeZoneServers(t, servers)
		return runCheck(t, scenario, zoneDelegatedCheck{}, &CheckContext{}, discovered()...)
	}
	fails := func(t *testing.T, scenario string, servers map[string]*zdServer, want ...string) {
		t.Helper()
		got := run(t, scenario, servers).run.Checks[0]
		if got.Status != Fail {
			t.Fatalf("want FAIL, got %+v", got)
		}
		for _, w := range want {
			if !strings.Contains(got.Reason, w) {
				t.Errorf("want the reason to hold %q, got %q", w, got.Reason)
			}
		}
	}

	t.Run("a zone delegated to one name server per region passes", func(t *testing.T) {
		r := run(t, "zone-delegated", zdServers(nil))
		if got := r.run.Checks[0]; got.Status != Pass {
			t.Fatalf("want PASS, got %+v; failed steps %v", got, failedSteps(r))
		}
		if len(r.run.Steps) != 4 { // D0.1, the resolvers, one certificate step per region
			t.Fatalf("steps %d, want 4", len(r.run.Steps))
		}
		glue := r.run.Steps[1].Evidence["resolvers"].(map[string]any)["9.9.9.9"].(map[string]any)["glue"]
		if got := glue.(map[string]string); got["ns1.sov.test."] != "203.0.113.1" || got["ns2.sov.test."] != "203.0.113.2" {
			t.Fatalf("evidence glue = %v", got)
		}
	})
	t.Run("a resolver that answers only after a while passes within the wait", func(t *testing.T) {
		r := run(t, "zone-delegated", zdServers(func(m map[string]*zdServer) { m["9.9.9.9"].failFirst = 2 }))
		if got := r.run.Checks[0]; got.Status != Pass {
			t.Fatalf("want PASS, got %+v", got)
		}
	})
	t.Run("a zone the parent has not delegated fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["1.1.1.1"].records = map[string][]string{}
		}), "1.1.1.1: SOA of sov.test.: the answer is NXDOMAIN", "within 300ms")
	})
	t.Run("an SOA that is not the Sovereign's own fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["9.9.9.9"].records["sov.test. 6"] = []string{"ns1.parent.example.net. hostmaster.sov.test. 7 10800 3600 604800 300"}
		}), "9.9.9.9: the SOA of sov.test. is", "not the Sovereign's own")
	})
	t.Run("a probe record other than the Sovereign's own answer fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["1.1.1.1"].records["console.sov.test. 1"] = []string{"198.51.100.50"}
		}), `console.sov.test. is "198.51.100.50", the Sovereign's own name servers answer "192.0.2.10"`)
	})
	t.Run("an NS set without a name server of each region fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["9.9.9.9"].records["sov.test. 2"] = []string{"ns1.sov.test."}
		}), "9.9.9.9: the NS set of sov.test. is [ns1.sov.test.]: 1 names for 2 regions")
	})
	t.Run("glue that is no control-plane address of the region fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["1.1.1.1"].records["ns2.sov.test. 1"] = []string{"203.0.113.9"}
		}), "1.1.1.1: no name server of sov.test. is at a control-plane address of region region-b")
	})
	t.Run("two name servers in one region fail", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) {
			m["1.1.1.1"].records["ns2.sov.test. 1"] = []string{"203.0.113.1"}
		}), "name servers ns1.sov.test. and ns2.sov.test. are both in region region-a")
	})
	t.Run("a name server of the Sovereign that is not authoritative fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) { m["203.0.113.2"].authoritative = false }),
			"region region-b: the Sovereign's name server 203.0.113.2: the answer is not authoritative")
	})
	t.Run("a resolver that never answers fails", func(t *testing.T) {
		fails(t, "zone-delegated", zdServers(func(m map[string]*zdServer) { delete(m, "9.9.9.9") }), "9.9.9.9: SOA of sov.test.")
	})
	t.Run("a region without an ExternalIP is not measured", func(t *testing.T) {
		fails(t, "zone-delegated-no-address", zdServers(nil), "no control-plane node of region region-b has an ExternalIP address: not measured")
	})
	t.Run("a certificate that is not Ready fails", func(t *testing.T) {
		fails(t, "zone-delegated-not-ready", zdServers(nil), "certificate sovereign-wildcard-tls-sov-test for *.sov.test is not Ready")
	})
	t.Run("an issuer that writes the zone's challenges to another PowerDNS fails", func(t *testing.T) {
		fails(t, "zone-delegated-central-issuer", zdServers(nil), `writes the DNS-01 challenges of sov.test to "https://pdns.parent.example.net", not to the Sovereign's own PowerDNS`)
	})
	t.Run("an API host that only begins with the name of the own PowerDNS fails", func(t *testing.T) {
		fails(t, "zone-delegated-near-host", zdServers(nil), `to "http://powerdns.powerdns.svc.example.net:8081", not to the Sovereign's own PowerDNS (powerdns.powerdns.svc or powerdns.powerdns.svc.cluster.local)`)
	})
	t.Run("a solver of the own PowerDNS for another zone does not count", func(t *testing.T) {
		fails(t, "zone-delegated-other-zone", zdServers(nil), `to "https://pdns.parent.example.net"`)
	})
	t.Run("the solver of the closest zone is the one judged", func(t *testing.T) {
		fails(t, "zone-delegated-closer-zone", zdServers(nil), `to "https://pdns.parent.example.net"`)
	})
	t.Run("an issuer whose solver for the zone is no webhook fails", func(t *testing.T) {
		fails(t, "zone-delegated-no-webhook", zdServers(nil), "the solver of ClusterIssuer letsencrypt-dns01-prod-powerdns for sov.test is no DNS-01 webhook and no signed update")
	})
	t.Run("after a promotion the other region writes by the API and the check passes", func(t *testing.T) {
		if got := run(t, "zone-delegated-promoted", zdServers(nil)).run.Checks[0]; got.Status != Pass {
			t.Fatalf("want PASS, got %+v", got)
		}
	})
	t.Run("two regions that both write by the API fail", func(t *testing.T) {
		fails(t, "zone-delegated-two-writers", zdServers(nil), "the solvers for sov.test write by the API in the regions region-a and region-b")
	})
	t.Run("two regions that both send updates fail", func(t *testing.T) {
		fails(t, "zone-delegated-no-writer", zdServers(nil), "sends updates in every region, so no region writes the zone")
	})
	t.Run("an update without a key fails", func(t *testing.T) {
		fails(t, "zone-delegated-unsigned", zdServers(nil), "its updates are not signed")
	})
	t.Run("an update to another name server fails", func(t *testing.T) {
		fails(t, "zone-delegated-far-update", zdServers(nil), `it sends its updates to "198.51.100.7:53"`)
	})
	t.Run("an issuer without a solver fails", func(t *testing.T) {
		fails(t, "zone-delegated-no-solver", zdServers(nil), "ClusterIssuer letsencrypt-dns01-prod-powerdns has no solver for sov.test")
	})
}
