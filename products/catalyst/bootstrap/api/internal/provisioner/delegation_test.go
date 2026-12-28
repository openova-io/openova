package provisioner

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// delegationRegions is the one region of a Sovereign whose zone is delegated.
func delegationRegions() []RegionSpec {
	return []RegionSpec{{Code: "me-east-215-a"}}
}

func TestDelegationNameServersOneServerAtTheRegionsAddress(t *testing.T) {
	got, err := DelegationNameServers("Sov.Test", delegationRegions(), map[string]string{"me-east-215-b": "203.0.113.2", "me-east-215-a": "203.0.113.1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []NameServer{
		{Name: "ns1.sov.test.", Address: "203.0.113.1", Region: "me-east-215-a"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("name servers = %+v, want %+v", got, want)
	}
}

func TestDelegationNameServersRefuseARegionWithoutAnIPv4Address(t *testing.T) {
	for name, perRegion := range map[string]map[string]string{
		"missing":   {"me-east-215-b": "203.0.113.2"},
		"empty":     {"me-east-215-a": ""},
		"IPv6":      {"me-east-215-a": "2001:db8::2"},
		"not an IP": {"me-east-215-a": "ns.example"},
	} {
		got, err := DelegationNameServers("sov.test", delegationRegions(), perRegion)
		if err == nil || !strings.Contains(err.Error(), `region "me-east-215-a"`) || got != nil {
			t.Errorf("%s: got %+v, %v; want no name server and an error naming region me-east-215-a", name, got, err)
		}
	}
	if _, err := DelegationNameServers("", delegationRegions(), nil); err == nil {
		t.Error("a Sovereign without an FQDN got name servers")
	}
}

// NET-186: the glue of a module with an edge balancer is each region's edge
// address; a module without edge addresses keeps the control-plane address;
// and an edge address missing for a region fails the delegation instead of
// falling back to a control-plane node whose port 53 is closed.
func TestNameServerAddressesAreTheEdgeAddressesWhenTheModuleEmitsThem(t *testing.T) {
	regions := []RegionSpec{{Code: "me-east-215-a"}, {Code: "me-east-215-b"}}
	edge := map[string]string{"me-east-215-a": "198.51.100.1", "me-east-215-b": "198.51.100.2"}
	controlPlane := map[string]string{"me-east-215-a": "203.0.113.1", "me-east-215-b": "203.0.113.2"}
	servers := func(edge map[string]string) ([]NameServer, error) {
		perRegion, err := nameServerAddresses(edge, controlPlane)
		if err != nil {
			return nil, err
		}
		return DelegationNameServers("sov.test", regions, perRegion)
	}
	got, err := servers(edge)
	if err != nil {
		t.Fatal(err)
	}
	want := []NameServer{
		{Name: "ns1.sov.test.", Address: "198.51.100.1", Region: "me-east-215-a"},
		{Name: "ns2.sov.test.", Address: "198.51.100.2", Region: "me-east-215-b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("name servers = %+v, want %+v", got, want)
	}
	if got, err := servers(nil); err != nil || got[0].Address != "203.0.113.1" || got[1].Address != "203.0.113.2" {
		t.Fatalf("without edge addresses: name servers = %+v, %v; want the control-plane addresses", got, err)
	}
	partial := map[string]string{"me-east-215-a": "198.51.100.1"}
	if got, err := servers(partial); err == nil || !strings.Contains(err.Error(), `region "me-east-215-b"`) {
		t.Fatalf("an edge address missing for a region: name servers = %+v, %v; want an error naming region me-east-215-b", got, err)
	}
}

// NET-186: the output decides (edge != nil). An edge_addresses map whose
// values are empty is an error naming the region, never a fall back to the
// control-plane addresses; an empty map of edge addresses is the edge path too.
func TestNameServerAddressesRefusesAnEmptyEdgeAddress(t *testing.T) {
	controlPlane := map[string]string{"me-east-215-a": "203.0.113.1", "me-east-215-b": "203.0.113.2"}
	for name, edge := range map[string]map[string]string{
		"one empty":  {"me-east-215-a": "198.51.100.1", "me-east-215-b": ""},
		"both empty": {"me-east-215-a": "", "me-east-215-b": ""},
	} {
		got, err := nameServerAddresses(edge, controlPlane)
		if err == nil || got != nil || !strings.Contains(err.Error(), `"me-east-215-b"`) {
			t.Errorf("%s: addresses = %v, %v; want an error naming region me-east-215-b and no address", name, got, err)
		}
	}
	got, err := nameServerAddresses(map[string]string{}, controlPlane)
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("an empty map of edge addresses: addresses = %v, %v; want the empty edge map, never the control-plane addresses", got, err)
	}
	if _, err := DelegationNameServers("sov.test", []RegionSpec{{Code: "me-east-215-a"}}, got); err == nil {
		t.Error("an empty map of edge addresses gave a name server")
	}
}

// NET-186: readOutputs keeps the edge_addresses of the outputs document as
// given, an empty value included (nameServerAddresses refuses it), while the
// control-plane addresses drop an empty value as before.
func TestParseOutputsKeepsTheEdgeAddressesOfTheDocument(t *testing.T) {
	doc := []byte(`{
		"control_plane_ips_per_region": {"value": {"me-east-215-a": "203.0.113.1", "me-east-215-b": ""}},
		"edge_addresses": {"value": {"me-east-215-a": "198.51.100.1", "me-east-215-b": ""}}
	}`)
	out, err := parseOutputs(doc)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"me-east-215-a": "198.51.100.1", "me-east-215-b": ""}; !reflect.DeepEqual(out.EdgeAddresses, want) {
		t.Errorf("edge addresses = %v, want %v", out.EdgeAddresses, want)
	}
	if want := map[string]string{"me-east-215-a": "203.0.113.1"}; !reflect.DeepEqual(out.ControlPlaneIPsPerRegion, want) {
		t.Errorf("control-plane addresses = %v, want %v", out.ControlPlaneIPsPerRegion, want)
	}
	if _, err := nameServerAddresses(out.EdgeAddresses, out.ControlPlaneIPsPerRegion); err == nil {
		t.Error("the edge addresses of the document, one empty, gave name-server addresses")
	}
	none, err := parseOutputs([]byte(`{"control_plane_ips_per_region": {"value": {"me-east-215-a": "203.0.113.1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if none.EdgeAddresses != nil {
		t.Errorf("a document without edge_addresses: edge addresses = %v, want nil", none.EdgeAddresses)
	}
}

func TestDelegationRRSetsAreTheNSSetAndOneGlueRecordPerServer(t *testing.T) {
	servers := []NameServer{{Name: "ns1.sov.test.", Address: "203.0.113.1"}, {Name: "ns2.sov.test.", Address: "203.0.113.2"}}
	want := []powerdns.RRSet{
		{Name: "sov.test.", Type: "NS", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "ns1.sov.test."}, {Content: "ns2.sov.test."}}},
		{Name: "ns1.sov.test.", Type: "A", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "203.0.113.1"}}},
		{Name: "ns2.sov.test.", Type: "A", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "203.0.113.2"}}},
	}
	if got := DelegationRRSets("sov.test", servers); !reflect.DeepEqual(got, want) {
		t.Fatalf("rrsets = %+v, want %+v", got, want)
	}
}

// fakeZones records the calls the delegation makes on the parent's PowerDNS.
type fakeZones struct {
	mu       sync.Mutex
	hosted   map[string]bool
	calls    []string
	patched  map[string][]powerdns.RRSet
	patchErr []error // returned by the first PatchRRSets calls, in order
	existErr []error // returned by the first ZoneExists calls, in order
}

func (z *fakeZones) ZoneExists(_ context.Context, name string) (bool, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.calls = append(z.calls, "exists "+name)
	if len(z.existErr) > 0 {
		err := z.existErr[0]
		z.existErr = z.existErr[1:]
		return false, err
	}
	return z.hosted[name], nil
}

func (z *fakeZones) DeleteZone(_ context.Context, name string) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.calls = append(z.calls, "delete "+name)
	delete(z.hosted, name)
	return nil
}

func (z *fakeZones) PatchRRSets(_ context.Context, zone string, rrsets []powerdns.RRSet) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.calls = append(z.calls, "patch "+zone)
	if len(z.patchErr) > 0 {
		err := z.patchErr[0]
		z.patchErr = z.patchErr[1:]
		return err
	}
	if z.patched == nil {
		z.patched = map[string][]powerdns.RRSet{}
	}
	z.patched[zone] = rrsets
	return nil
}

func TestParentZoneIsTheClosestHostedZoneAboveTheSovereign(t *testing.T) {
	z := &fakeZones{hosted: map[string]bool{"omani.works.": true, "t110.omani.works.": true}}
	d := Delegator{Zones: z}
	if got, err := d.ParentZone(context.Background(), "t110.omani.works"); err != nil || got != "omani.works." {
		t.Fatalf("parent zone = %q, %v; want omani.works.", got, err)
	}
	if !reflect.DeepEqual(z.calls, []string{"exists omani.works."}) {
		t.Errorf("calls = %v: the Sovereign's own name or a top-level domain was asked", z.calls)
	}
	z.calls = nil
	if got, err := d.ParentZone(context.Background(), "a.b.omani.works"); err != nil || got != "omani.works." {
		t.Fatalf("parent zone of a.b.omani.works = %q, %v", got, err)
	}
	if !reflect.DeepEqual(z.calls, []string{"exists b.omani.works.", "exists omani.works."}) {
		t.Errorf("calls = %v", z.calls)
	}
	z.calls = nil
	if got, err := d.ParentZone(context.Background(), "acme.com"); err != nil || got != "" || len(z.calls) != 0 {
		t.Fatalf("parent zone of acme.com = %q, %v, calls %v; want none and no call", got, err, z.calls)
	}
}

func TestDelegateWritesNothingUntilEveryNameServerAnswersOverUDPAndTCP(t *testing.T) {
	servers := []NameServer{{Name: "ns1.sov.test.", Address: "203.0.113.1", Region: "a"}, {Name: "ns2.sov.test.", Address: "203.0.113.2", Region: "b"}}
	z := &fakeZones{hosted: map[string]bool{"sov.test.": true}}
	var mu sync.Mutex
	rounds, writesSeenBeforeReady := 0, 0
	probe := func(_ context.Context, network, address, zone string) error {
		mu.Lock()
		defer mu.Unlock()
		if zone != "sov.test." {
			t.Errorf("probe asked for %q", zone)
		}
		if address == "203.0.113.1" && network == "udp" {
			rounds++
		}
		z.mu.Lock()
		writesSeenBeforeReady += len(z.patched)
		z.mu.Unlock()
		if address == "203.0.113.2" && network == "tcp" && rounds < 4 {
			return errors.New("i/o timeout")
		}
		return nil
	}
	events := []string{}
	d := Delegator{Zones: z, Probe: probe, Every: time.Millisecond, Emit: func(level, msg string) { events = append(events, level+": "+msg) }}
	if err := d.Delegate(context.Background(), "test", "sov.test", servers); err != nil {
		t.Fatal(err)
	}
	if rounds != 4 || writesSeenBeforeReady != 0 {
		t.Fatalf("rounds %d, writes seen while a server was silent %d; want 4 rounds and no write before the 4th", rounds, writesSeenBeforeReady)
	}
	if want := DelegationRRSets("sov.test", servers); !reflect.DeepEqual(z.patched["test."], want) || len(z.patched) != 1 {
		t.Fatalf("written %+v, want only %+v in zone test.", z.patched, want)
	}
	if !reflect.DeepEqual(z.calls, []string{"patch test.", "exists sov.test.", "delete sov.test."}) {
		t.Fatalf("calls = %v; want the write, then the parent's own copy deleted", z.calls)
	}
	if len(events) != 3 || !strings.HasPrefix(events[0], "warn: the delegation of sov.test. waits") ||
		!strings.Contains(events[0], "ns2.sov.test. (region b, 203.0.113.2) over tcp: i/o timeout") ||
		!strings.Contains(events[1], "NS set and glue written into test.") || !strings.Contains(events[2], "own copy of sov.test. is deleted") {
		t.Fatalf("events = %q; want one wait (said once, not per round), the write and the deletion", events)
	}
}

func TestDelegateWritesAgainAfterAFailedWriteAndKeepsAnUnhostedZone(t *testing.T) {
	z := &fakeZones{hosted: map[string]bool{}, patchErr: []error{errors.New("status 500")}}
	events := []string{}
	d := Delegator{Zones: z, Probe: func(context.Context, string, string, string) error { return nil }, Every: time.Millisecond,
		Emit: func(level, msg string) { events = append(events, level+": "+msg) }}
	if err := d.Delegate(context.Background(), "test.", "sov.test.", []NameServer{{Name: "ns1.sov.test.", Address: "203.0.113.1"}}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(z.calls, []string{"patch test.", "patch test.", "exists sov.test."}) {
		t.Fatalf("calls = %v", z.calls)
	}
	if len(events) != 2 || !strings.Contains(events[0], "was not written, it is written again") || !strings.Contains(events[0], "status 500") {
		t.Fatalf("events = %q", events)
	}
}

func TestDelegateEndsAtTheDeadlineWithoutAWrite(t *testing.T) {
	z := &fakeZones{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	d := Delegator{Zones: z, Probe: func(context.Context, string, string, string) error { return errors.New("connection refused") }, Every: time.Millisecond}
	err := d.Delegate(ctx, "test.", "sov.test.", []NameServer{{Name: "ns1.sov.test.", Address: "203.0.113.1"}})
	if err == nil || !strings.Contains(err.Error(), "not written before the deadline") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
	if len(z.calls) != 0 {
		t.Fatalf("calls = %v; want none", z.calls)
	}
}

func TestDelegateRefusesAZoneThatDoesNotEncloseTheSovereign(t *testing.T) {
	z := &fakeZones{}
	d := Delegator{Zones: z, Probe: func(context.Context, string, string, string) error { return nil }}
	for _, parent := range []string{"", "other.test", "ov.test", "sov.test"} {
		if err := d.Delegate(context.Background(), parent, "sov.test", []NameServer{{Name: "ns1.sov.test.", Address: "203.0.113.1"}}); err == nil {
			t.Errorf("parent %q was accepted", parent)
		}
	}
	if err := d.Delegate(context.Background(), "test", "sov.test", nil); err == nil {
		t.Error("a delegation without name servers was accepted")
	}
	if len(z.calls) != 0 {
		t.Fatalf("calls = %v; want none", z.calls)
	}
}

// soaReplier answers each query as kind names it.
type soaReplier struct {
	notAuthoritative bool
	rcode            byte
	answerA          bool // the one answer record is an A record, not the SOA
	silent           bool
}

func (r soaReplier) reply(q []byte) []byte {
	out := append([]byte{}, q...)
	out[2], out[3] = 0x84, r.rcode
	if r.notAuthoritative {
		out[2] = 0x80
	}
	if r.rcode != 0 {
		return out
	}
	out[7] = 1 // ANCOUNT
	rr := []byte{0xc0, 0x0c, 0, 6, 0, 1, 0, 0, 0, 60, 0, 22, 0, 0}
	if r.answerA {
		rr = []byte{0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 203, 0, 113, 1}
	} else {
		rr = append(rr, make([]byte, 20)...)
	}
	return append(out, rr...)
}

// fakeSOAServers replaces probeDial: every dial reaches a server of its own on
// 127.0.0.1 that answers as replier.
func fakeSOAServers(t *testing.T, replier soaReplier) {
	t.Helper()
	saved, savedTimeout := probeDial, probeTimeout
	t.Cleanup(func() { probeDial, probeTimeout = saved, savedTimeout })
	probeTimeout = 300 * time.Millisecond
	probeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "203.0.113.1:53" {
			t.Errorf("dialled %s", address)
		}
		if network == "udp" {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = pc.Close() })
			go func() {
				buf := make([]byte, 512)
				n, from, err := pc.ReadFrom(buf)
				if err != nil || replier.silent {
					return
				}
				_, _ = pc.WriteTo([]byte{1, 2, 3}, from) // no reply: skipped
				_, _ = pc.WriteTo(replier.reply(buf[:n]), from)
			}()
			return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			var size [2]byte
			if _, err := io.ReadFull(c, size[:]); err != nil {
				return
			}
			q := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(c, q); err != nil || replier.silent {
				time.Sleep(time.Second)
				return
			}
			out := replier.reply(q)
			n := len(out)
			if n > math.MaxUint16 {
				return
			}
			_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(n)), out...))
		}()
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	}
}

func TestProbeNameServerPassesOnlyAnAuthoritativeSOAAnswer(t *testing.T) {
	cases := []struct {
		name    string
		replier soaReplier
		want    string // "" passes
	}{
		{"authoritative SOA", soaReplier{}, ""},
		{"not authoritative", soaReplier{notAuthoritative: true}, "not authoritative"},
		{"refused", soaReplier{rcode: 5}, "REFUSED"},
		{"no such name", soaReplier{rcode: 3}, "NXDOMAIN"},
		{"an A record instead of the SOA", soaReplier{answerA: true}, "no SOA record"},
		{"silent", soaReplier{silent: true}, "timeout"},
	}
	for _, c := range cases {
		for _, network := range []string{"udp", "tcp"} {
			fakeSOAServers(t, c.replier)
			err := ProbeNameServer(context.Background(), network, "203.0.113.1", "Sov.Test")
			switch {
			case c.want == "" && err != nil:
				t.Errorf("%s over %s: %v", c.name, network, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("%s over %s: err %v, want one that says %q", c.name, network, err, c.want)
			}
		}
	}
}

func TestDNSQueryAsksWithoutRecursion(t *testing.T) {
	q, err := dnsQuery("sov.test.", 6)
	if err != nil {
		t.Fatal(err)
	}
	if q[2] != 0 || q[3] != 0 || binary.BigEndian.Uint16(q[4:6]) != 1 {
		t.Fatalf("header %v: want RD clear and one question", q[:12])
	}
	if want := []byte{3, 's', 'o', 'v', 4, 't', 'e', 's', 't', 0, 0, 6, 0, 1}; !reflect.DeepEqual(q[12:], want) {
		t.Fatalf("question %v, want %v", q[12:], want)
	}
	if _, err := dnsQuery("a..test", 6); err == nil {
		t.Error("an empty label was accepted")
	}
}

// The production client is what the handler hands to the delegation.
var _ DelegationZones = (*powerdns.Client)(nil)

func TestThePowerDNSClientDeletesAZoneAndTakesAMissingOneAsDeleted(t *testing.T) {
	status, seen := http.StatusNoContent, []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" key="+r.Header.Get("X-API-Key"))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := powerdns.New(srv.URL, "k", "")
	if err := c.DeleteZone(context.Background(), "Sov.test"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"DELETE /api/v1/servers/localhost/zones/Sov.test. key=k"}; !reflect.DeepEqual(seen, want) {
		t.Fatalf("requests %v, want %v", seen, want)
	}
	status = http.StatusNotFound
	if err := c.DeleteZone(context.Background(), "sov.test."); err != nil {
		t.Fatalf("a missing zone: %v", err)
	}
	status = http.StatusInternalServerError
	if err := c.DeleteZone(context.Background(), "sov.test"); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("a failed delete: %v", err)
	}
}

// delegate is the decision to delegate, not yet completed.
var delegate = ZoneDelegation{Decision: ZoneDelegated}

// startEvents runs StartDelegation and returns the events of phase
// dns-delegation once n have arrived (or after 5 s), and the zones given to
// written by then.
func startEvents(t *testing.T, zones DelegationZones, result *Result, n int) ([]string, []string) {
	t.Helper()
	var mu sync.Mutex
	got, kept := []string{}, []string{}
	StartDelegation(zones, delegate, result, DelegationHolder{}, func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Phase != "dns-delegation" || ev.Time == "" {
			t.Errorf("event %+v", ev)
		}
		got = append(got, ev.Level+": "+ev.Message)
	}, func(zone string) {
		mu.Lock()
		defer mu.Unlock()
		kept = append(kept, zone)
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		arrived := len(got)
		mu.Unlock()
		if arrived >= n || time.Now().After(deadline) {
			waitForNoRun(t, result.SovereignFQDN)
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), got...), append([]string(nil), kept...)
		}
	}
}

// waitForNoRun waits until no delegation of fqdn runs any more (at most 5 s).
func waitForNoRun(t *testing.T, fqdn string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		delegationRunsMu.Lock()
		_, running := delegationRuns[canonicalZone(fqdn)]
		delegationRunsMu.Unlock()
		if !running {
			return
		}
	}
	t.Fatalf("the delegation of %s still runs", fqdn)
}

func startServers() []NameServer {
	return []NameServer{{Name: "ns1.t1.omani.works.", Address: "203.0.113.1", Region: "a"}}
}

// answeringProbe replaces DelegationProbe with a probe that answers, for the
// test, and returns the probes it saw.
func answeringProbe(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	asked := []string{}
	saved := DelegationProbe
	DelegationProbe = func(_ context.Context, network, address, zone string) error {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, network+" "+address+" "+zone)
		return nil
	}
	t.Cleanup(func() { DelegationProbe = saved })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
}

func TestStartDelegationWritesTheNSSetAndGlueIntoTheParentsZone(t *testing.T) {
	asked := answeringProbe(t)
	z := &fakeZones{hosted: map[string]bool{"omani.works.": true, "t1.omani.works.": true}}
	events, kept := startEvents(t, z, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, 2)
	if len(events) != 2 || !strings.Contains(events[0], "NS set and glue written into omani.works.") || !strings.Contains(events[1], "own copy of t1.omani.works. is deleted") {
		t.Fatalf("events = %q", events)
	}
	if !reflect.DeepEqual(kept, []string{"omani.works."}) {
		t.Fatalf("zones given to written = %q, want the zone written into, once", kept)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if !reflect.DeepEqual(z.calls, []string{"exists omani.works.", "patch omani.works.", "exists t1.omani.works.", "delete t1.omani.works."}) {
		t.Fatalf("calls = %v", z.calls)
	}
	want := []powerdns.RRSet{
		{Name: "t1.omani.works.", Type: "NS", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "ns1.t1.omani.works."}}},
		{Name: "ns1.t1.omani.works.", Type: "A", TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "203.0.113.1"}}},
	}
	if !reflect.DeepEqual(z.patched["omani.works."], want) {
		t.Fatalf("written %+v, want %+v", z.patched["omani.works."], want)
	}
	if a := asked(); !reflect.DeepEqual(a, []string{"udp 203.0.113.1 t1.omani.works.", "tcp 203.0.113.1 t1.omani.works."}) {
		t.Fatalf("asked %v: want the name server over UDP and TCP before the write", a)
	}
	// Without emit and written it still delegates: only its events are discarded.
	z2 := &fakeZones{hosted: map[string]bool{"omani.works.": true}}
	StartDelegation(z2, delegate, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, DelegationHolder{}, nil, nil)
	waitForNoRun(t, "t1.omani.works")
	z2.mu.Lock()
	defer z2.mu.Unlock()
	if !reflect.DeepEqual(z2.patched["omani.works."], want) {
		t.Fatal("without emit StartDelegation wrote no NS set and glue: a nil emit must discard the events, not skip the delegation")
	}
}

// A parent that hosts no zone above the Sovereign writes nothing and warns,
// naming the name server and the address its owner must delegate the zone to.
func TestStartDelegationWarnsWithTheNameServerToDelegateToWhenTheParentHoldsNoZone(t *testing.T) {
	z := &fakeZones{hosted: map[string]bool{}}
	events, kept := startEvents(t, z, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, 1)
	want := "warn: the parent's PowerDNS holds no zone that encloses t1.omani.works: nothing is written, its owner must delegate t1.omani.works. to ns1.t1.omani.works. at 203.0.113.1 (the NS set and the glue in the zone above it), or the Sovereign's install waits for that delegation and fails at its deadline"
	if len(events) != 1 || events[0] != want {
		t.Fatalf("events = %q, want only %q", events, want)
	}
	if len(kept) != 0 {
		t.Fatalf("written got %q for a delegation that was not written", kept)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if !reflect.DeepEqual(z.calls, []string{"exists omani.works."}) {
		t.Fatalf("calls = %v; want one read and no write", z.calls)
	}
}

// A second start of the same zone (a retry) ends the first run before it
// writes, and the wipe (RemoveDelegation) ends a run that waits for its name
// server before it deletes: the run writes nothing, the deletion is the only
// write.
func TestStartDelegationEndsTheRunningDelegationOfTheSameZone(t *testing.T) {
	var mu sync.Mutex
	ended := map[context.Context]bool{} // the runs whose probe saw their end
	saved := DelegationProbe
	DelegationProbe = func(ctx context.Context, _, _, _ string) error {
		<-ctx.Done()
		mu.Lock()
		defer mu.Unlock()
		ended[ctx] = true
		return ctx.Err()
	}
	t.Cleanup(func() { DelegationProbe = saved })
	z := &fakeZones{hosted: map[string]bool{"omani.works.": true}}
	result := &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}
	StartDelegation(z, delegate, result, DelegationHolder{}, nil, nil)
	StartDelegation(z, delegate, result, DelegationHolder{}, nil, nil)
	mu.Lock()
	first := len(ended)
	mu.Unlock()
	if first != 1 {
		t.Fatalf("runs ended after the second start: %d, want the first run ended before the second started", first)
	}
	if err := RemoveDelegation(context.Background(), z, "T1.omani.works.", delegate, result, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	z.mu.Lock()
	defer z.mu.Unlock()
	if len(ended) != 2 || len(z.patched) != 1 || z.patched["omani.works."][0].ChangeType != "DELETE" {
		t.Fatalf("runs ended %d, written %+v; want both runs ended before the deletion, the only write", len(ended), z.patched)
	}
}

// A start made before a client of the parent's PowerDNS is wired (the take-up
// while the handler is built) is parked and runs, with the same write, when
// WireDelegationZones wires the client; a parked start that was stopped (a
// wipe) does not run.
func TestStartDelegationParkedUntilTheClientIsWired(t *testing.T) {
	answeringProbe(t)
	result := &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}
	kept := make(chan string, 1)
	StartDelegation(nil, delegate, result, DelegationHolder{}, nil, func(zone string) { kept <- zone })
	z := &fakeZones{hosted: map[string]bool{"omani.works.": true}}
	WireDelegationZones(z)
	select {
	case got := <-kept:
		if got != "omani.works." {
			t.Fatalf("written into %q, want omani.works.", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the parked start did not run when the client was wired")
	}
	waitForNoRun(t, "t1.omani.works")
	StartDelegation(nil, delegate, result, DelegationHolder{}, nil, func(string) { t.Error("a stopped parked start ran") })
	StopDelegation("t1.omani.works")
	z2 := &fakeZones{hosted: map[string]bool{"omani.works.": true}}
	WireDelegationZones(z2)
	z.mu.Lock()
	defer z.mu.Unlock()
	if !reflect.DeepEqual(z.calls, []string{"exists omani.works.", "patch omani.works.", "exists t1.omani.works."}) || len(z2.calls) != 0 {
		t.Fatalf("calls %v and %v; want the one write once wired, and nothing for the stopped start", z.calls, z2.calls)
	}
}

// RemoveDelegation deletes exactly the NS set and the glue the delegation
// wrote: from the zone it was written into, or, decided and not completed,
// from the zone the write would choose. A Sovereign never decided for
// delegation, or with no name server, gets no request.
func TestDelegationRemovalDeletesTheNSSetAndTheGlueItWrote(t *testing.T) {
	deleted := []powerdns.RRSet{
		{Name: "t1.omani.works.", Type: "NS", ChangeType: "DELETE"},
		{Name: "ns1.t1.omani.works.", Type: "A", ChangeType: "DELETE"},
	}
	result := &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}
	for name, c := range map[string]struct {
		decision ZoneDelegation
		result   *Result
		hosted   map[string]bool
		calls    []string
		zone     string
		event    string
	}{
		"completed":            {ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."}, result, nil, []string{"patch omani.works."}, "omani.works.", "info: the delegation of t1.omani.works. is deleted from omani.works.: its NS set and the glue of ns1.t1.omani.works. at 203.0.113.1"},
		"decided, not written": {delegate, result, map[string]bool{"omani.works.": true}, []string{"exists omani.works.", "patch omani.works."}, "omani.works.", "info: the delegation of t1.omani.works. is deleted from omani.works.: its NS set and the glue of ns1.t1.omani.works. at 203.0.113.1"},
		"no zone above":        {delegate, result, map[string]bool{}, []string{"exists omani.works."}, "", "info: the parent's PowerDNS holds no zone that encloses t1.omani.works: it holds no delegation of it to delete"},
		"not delegated":        {ZoneDelegation{Decision: zoneDelegationOf("upstream-managed", 2)}, result, nil, nil, "", ""},
		"created before":       {ZoneDelegation{}, result, nil, nil, "", ""},
		"no name server":       {ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."}, &Result{SovereignFQDN: "t1.omani.works"}, nil, nil, "", ""},
		"no result":            {ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."}, nil, nil, nil, "", ""},
	} {
		z := &fakeZones{hosted: c.hosted}
		events := []string{}
		if err := RemoveDelegation(context.Background(), z, "t1.omani.works", c.decision, c.result, func(level, msg string) { events = append(events, level+": "+msg) }); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !reflect.DeepEqual(z.calls, c.calls) {
			t.Errorf("%s: calls %v, want %v", name, z.calls, c.calls)
		}
		if c.zone != "" && (!reflect.DeepEqual(z.patched[c.zone], deleted) || len(z.patched) != 1) {
			t.Errorf("%s: deleted %+v, want only %+v in %s", name, z.patched, deleted, c.zone)
		}
		want := []string{}
		if c.event != "" {
			want = []string{c.event}
		}
		if !reflect.DeepEqual(events, want) {
			t.Errorf("%s: events %q, want %q", name, events, want)
		}
	}
	for name, zones := range map[string]DelegationZones{
		"no client":       nil,
		"a failed write":  &fakeZones{hosted: map[string]bool{"omani.works.": true}, patchErr: []error{errors.New("status 500")}},
		"a zone not read": &fakeZones{patchErr: []error{errors.New("status 404")}, existErr: []error{errors.New("status 500")}},
	} {
		events := []string{}
		err := RemoveDelegation(context.Background(), zones, "t1.omani.works", ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."}, result, func(level, msg string) { events = append(events, level+": "+msg) })
		if err == nil || len(events) != 1 || !strings.HasPrefix(events[0], "error: the delegation of t1.omani.works is not deleted") {
			t.Errorf("%s: err %v, events %q; want the failure returned and said as one error", name, err, events)
		}
	}
}

// A zone that is gone holds no delegation: a repeated removal ends well and
// says so (SOV-632).
func TestDelegationRemovalEndsWellWhenTheZoneIsGone(t *testing.T) {
	z := &fakeZones{patchErr: []error{errors.New("status 404")}}
	events := []string{}
	err := RemoveDelegation(context.Background(), z, "t1.omani.works", ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."},
		&Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, func(level, msg string) { events = append(events, level+": "+msg) })
	if err != nil || len(events) != 1 || !strings.HasPrefix(events[0], "info: the zone omani.works. is gone") {
		t.Fatalf("err %v, events %q; want no failure and one line that the zone is gone", err, events)
	}
	if want := []string{"patch omani.works.", "exists omani.works."}; !reflect.DeepEqual(z.calls, want) {
		t.Fatalf("calls %v, want %v", z.calls, want)
	}
}

// The parent takes up at its start exactly the delegations decided and not
// completed whose result names a name server.
func TestDelegationOwedOnlyForADecisionToDelegateThatIsNotCompleted(t *testing.T) {
	result := &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}
	for name, c := range map[string]struct {
		decision ZoneDelegation
		result   *Result
		want     bool
	}{
		"decided, not written": {delegate, result, true},
		"completed":            {ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works.", WrittenAddresses: GlueOf(startServers())}, result, false},
		"created before":       {ZoneDelegation{}, result, false},
		"not delegated":        {ZoneDelegation{Decision: zoneDelegationOf("upstream-managed", 1)}, result, false},
		"no name server":       {delegate, &Result{SovereignFQDN: "t1.omani.works"}, false},
		"no result":            {delegate, nil, false},
	} {
		if got := DelegationOwed(c.decision, c.result); got != c.want {
			t.Errorf("%s: owed %v, want %v", name, got, c.want)
		}
	}
}

// NET-186: a completed delegation is owed again when the name servers stand
// at other addresses than the glue written last (the move from the
// control-plane nodes to the edge balancer); unchanged addresses, in any
// order, owe nothing; a delegation completed before the glue was kept is owed
// once, the same glue written again.
func TestDelegationOwedAgainWhenTheNameServerAddressesChange(t *testing.T) {
	controlPlane := []NameServer{{Name: "ns1.t1.omani.works.", Address: "203.0.113.1", Region: "a"}, {Name: "ns2.t1.omani.works.", Address: "203.0.113.2", Region: "b"}}
	edge := []NameServer{{Name: "ns1.t1.omani.works.", Address: "198.51.100.1", Region: "a"}, {Name: "ns2.t1.omani.works.", Address: "198.51.100.2", Region: "b"}}
	written := ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works.", WrittenAddresses: GlueOf(controlPlane)}
	if want := "ns1.t1.omani.works.=203.0.113.1,ns2.t1.omani.works.=203.0.113.2"; written.WrittenAddresses != want {
		t.Fatalf("glue = %q, want %q", written.WrittenAddresses, want)
	}
	for name, c := range map[string]struct {
		decision ZoneDelegation
		servers  []NameServer
		want     bool
	}{
		"unchanged addresses":            {written, controlPlane, false},
		"unchanged, in another order":    {written, []NameServer{controlPlane[1], controlPlane[0]}, false},
		"changed addresses":              {written, edge, true},
		"one address changed":            {written, []NameServer{controlPlane[0], edge[1]}, true},
		"a name server more":             {written, append(append([]NameServer(nil), controlPlane...), NameServer{Name: "ns3.t1.omani.works.", Address: "203.0.113.3"}), true},
		"completed before the glue kept": {ZoneDelegation{Decision: ZoneDelegated, WrittenInto: "omani.works."}, controlPlane, true},
		"not delegated, glue differs":    {ZoneDelegation{Decision: zoneDelegationOf("upstream-managed", 1), WrittenInto: "omani.works."}, edge, false},
	} {
		if got := DelegationOwed(c.decision, &Result{SovereignFQDN: "t1.omani.works", NameServers: c.servers}); got != c.want {
			t.Errorf("%s: owed %v, want %v", name, got, c.want)
		}
	}
}

// The kept decision stays the parent's own (SOV-311): the module gets no input
// for it, and no tfvars hand the Sovereign the parent's PowerDNS key.
// writeTfvars reads no field of Request.ZoneDelegation, so one decision covers
// every decision.
func TestZoneDelegationIsNoModuleInput(t *testing.T) {
	dir := t.TempDir()
	req := Request{SovereignFQDN: "t1.omani.works", OrgName: "Acme", OrgEmail: "ops@acme.io", Provider: "hetzner",
		Credentials: map[string]string{"hcloud_token": "tok", "hcloud_project_id": "p1"}, Region: "fsn1", WorkerCount: 2, ZoneDelegation: delegate}
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
	if err != nil {
		t.Fatal(err)
	}
	var vars map[string]any
	if err := json.Unmarshal(raw, &vars); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"zone_delegated", "powerdns_api_key", "pdns_api_host"} {
		if got, ok := vars[key]; ok {
			t.Errorf("the tfvars hold %s = %v, want no such input", key, got)
		}
	}
}

// A delegation that is not started says why in one Event, never silently: an
// error Event for a decision that is not to delegate (no referral comes, so the
// Sovereign gets no certificate) and for a delegation that was decided but
// cannot start, a warn Event for one parked until a client is wired. A client
// that cannot delete a zone does not compile as DelegationZones.
func TestStartDelegationSaysWhyItStartsNothing(t *testing.T) {
	t.Cleanup(func() { StopDelegation("t1.omani.works") }) // the parked start of "no client"
	z := &fakeZones{hosted: map[string]bool{"omani.works.": true}}
	// The decision a Sovereign of two regions was given before NET-200.
	two := ZoneDelegation{Decision: "the Sovereign has 2 regions: only a Sovereign of one region is delegated, each region's PowerDNS has its own database"}
	for name, c := range map[string]struct {
		zones    DelegationZones
		decision ZoneDelegation
		result   *Result
		level    string
		why      string
	}{
		"kept for two regions": {z, two, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, "error", "the zone of t1.omani.works is not delegated: " + two.Decision + "; no referral will come and the Sovereign gets no certificate"},
		"created before":       {z, ZoneDelegation{}, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, "error", "the zone of t1.omani.works is not delegated: the deployment was created before the parent delegated zones, so no referral will come and the Sovereign gets no certificate"},
		"no client":            {nil, delegate, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, "warn", "the delegation of t1.omani.works waits: no client of the parent's PowerDNS that writes and deletes zones is wired yet; it starts when one is (WireDelegationZones)"},
		"no delete":            {DelegationZonesOf(struct{}{}), delegate, &Result{SovereignFQDN: "t1.omani.works", NameServers: startServers()}, "warn", "the delegation of t1.omani.works waits: no client of the parent's PowerDNS that writes and deletes zones is wired yet; it starts when one is (WireDelegationZones)"},
		"no name servers":      {z, delegate, &Result{SovereignFQDN: "t1.omani.works"}, "error", "the delegation of t1.omani.works is not written: the provisioning result names no name server"},
		"no result":            {z, delegate, nil, "error", "the delegation is not written: the provisioning gave no result"},
	} {
		got := []Event{}
		StartDelegation(c.zones, c.decision, c.result, DelegationHolder{}, func(ev Event) { got = append(got, ev) }, func(string) { t.Errorf("%s: written was called", name) })
		if len(got) != 1 || got[0].Phase != "dns-delegation" || got[0].Level != c.level || got[0].Time == "" || got[0].Message != c.why {
			t.Errorf("%s: events %+v, want one %s event %q", name, got, c.level, c.why)
		}
	}
	time.Sleep(50 * time.Millisecond)
	z.mu.Lock()
	defer z.mu.Unlock()
	if len(z.calls) != 0 {
		t.Fatalf("calls = %v; want none", z.calls)
	}
}

// The zone is delegated with DNS_MODE delegated and one region or more (NET-200:
// the regions' PowerDNS serve one zone, a writer and its secondaries);
// DecideZoneDelegation reads DNS_MODE from the variables document of the
// request and counts its regions as the provider module gets them.
func TestZoneDelegationForDNSModeDelegatedAndEveryRegionCount(t *testing.T) {
	for _, c := range []struct {
		mode    string
		regions int
		want    string
	}{
		{"delegated", 1, "delegated"},
		{"delegated", 2, "delegated"},
		{"delegated", 3, "delegated"},
		{"upstream-managed", 1, `DNS_MODE is "upstream-managed": the parent's DNS keeps the zone (contract C5)`},
		{"upstream-managed", 2, `DNS_MODE is "upstream-managed": the parent's DNS keeps the zone (contract C5)`},
		{"delegated", 0, "the Sovereign has 0 regions: a zone is delegated to the name server of a region"},
	} {
		if got := zoneDelegationOf(c.mode, c.regions); got != c.want {
			t.Errorf("DNS_MODE %s, %d regions: %q, want %q", c.mode, c.regions, got, c.want)
		}
	}
	req := Request{SovereignFQDN: "t1.omani.works", Region: "me-east-215", OwnDoc: &OwnDocResult{}}
	if got, err := DecideZoneDelegation(req); err != nil {
		t.Fatalf("one region: %v", err)
	} else if got != (ZoneDelegation{Decision: ZoneDelegated}) || !got.Delegated() || got.Completed() {
		t.Errorf("one region of the legacy fields: %+v, want a decision to delegate, not completed", got)
	}
	req.Regions = []RegionSpec{{Provider: "huawei", CloudRegion: "me-east-215-a"}, {Provider: "huawei", CloudRegion: "me-east-215-b"}}
	if got, err := DecideZoneDelegation(req); err != nil {
		t.Fatalf("two regions: %v", err)
	} else if got != (ZoneDelegation{Decision: ZoneDelegated}) || !got.Delegated() || got.Completed() {
		t.Errorf("two regions: %+v, want a decision to delegate, not completed", got)
	}
}

// The wiring of the decision into the deployment flow of the parent, read
// from the source because runProvisioning builds its own provisioner: the
// decision is made when the deployment is created, the first run, a retry and
// the take-up at the start of the parent (run once the client is wired) start
// the delegation with it and keep the zone it was written into, the wipe
// deletes it, the module gets it, and Provision puts the name servers into its
// result only for a delegated zone.
// Removing any of these lines turns this test red; the handler's tests
// (zone_delegation_test.go) prove the wipe and the take-up by their requests.
func TestDelegationIsWiredIntoTheDeploymentFlow(t *testing.T) {
	calls := func(file, fn string) []string {
		t.Helper()
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, d := range parsed.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == fn {
				ast.Inspect(f.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.AssignStmt:
						for i := range n.Lhs {
							if i < len(n.Rhs) {
								out = append(out, types.ExprString(n.Lhs[i])+" = "+types.ExprString(n.Rhs[i]))
							}
						}
						if len(n.Lhs) > 1 && len(n.Rhs) == 1 {
							out = append(out, types.ExprString(n.Lhs[0])+", ... = "+types.ExprString(n.Rhs[0]))
						}
					case *ast.IfStmt:
						out = append(out, "if "+types.ExprString(n.Cond))
					case *ast.KeyValueExpr:
						out = append(out, types.ExprString(n.Key)+": "+types.ExprString(n.Value))
					case *ast.CallExpr:
						out = append(out, types.ExprString(n))
					}
					return true
				})
			}
		}
		return out
	}
	start := "startDelegation(h, dep, result)"
	for _, c := range []struct{ file, fn, want string }{
		{"../handler/deployments.go", "CreateDeployment", "dep.Request.ZoneDelegation = decided.ZoneDelegation"},
		{"../handler/deployments.go", "runProvisioning", "applyComplete(h, dep, result)"},
		{"../handler/retry.go", "runProvisioningRetry", "applyComplete(h, dep, result)"},
		{"../handler/deployments.go", "applyComplete", start},
		{"../handler/deployments.go", "startDelegation", "provisioner.StartDelegation(provisioner.DelegationZonesOf(h.powerdnsZoneClient), decision, result, delegationHolder(h, dep), (func(ev provisioner.Event) literal), (func(zone string) literal))"},
		{"../handler/deployments.go", "startDelegation", "cur.Request.ZoneDelegation.MarkWritten(zone, result.NameServers)"},
		{"../handler/deployments.go", "CreateDeployment", "Request: provisioner.ForNewDeployment(req)"},
		{"../handler/deployments.go", "restoreFromStore", `if dep.Status != "wiping" && dep.Status != "wiped"`},
		{"../handler/deployments.go", "restoreFromStore", "takeUpDelegation(h, dep)"},
		{"../handler/deployments.go", "takeUpDelegation", start},
		{"../handler/retry.go", "retryPhase1Rewatch", "takeUpDelegation(h, dep)"},
		{"../handler/kubeconfig.go", "PutKubeconfig", "takeUpDelegation(h, dep)"},
		{"../handler/handler.go", "SetPowerDNSZoneClient", "provisioner.WireDelegationZones(provisioner.DelegationZonesOf(c))"},
		{"../handler/wipe.go", "runWipePurge", "err = provisioner.RemoveDelegation(dnsCtx, provisioner.DelegationZonesOf(h.powerdnsZoneClient), fqdn, dep.Request.ZoneDelegation, dep.Result, (func(level, msg string) literal))"},
		{"provisioner.go", "Provision", "if req.ZoneDelegation.Delegated()"},
		{"provisioner.go", "Provision", "perRegion, ... = nameServerAddresses(out.EdgeAddresses, normalisedPerRegion)"},
		{"provisioner.go", "Provision", "nameServers, ... = DelegationNameServers(req.SovereignFQDN, moduleRegions(req), perRegion)"},
		{"provisioner.go", "readOutputs", "parseOutputs(out)"},
		{"provisioner.go", "parseOutputs", `EdgeAddresses: asStringMap("edge_addresses", true)`},
		{"provisioner.go", "Provision", "NameServers: nameServers"},
	} {
		if got := calls(c.file, c.fn); !slices.Contains(got, c.want) {
			t.Errorf("%s %s does not hold %s", c.file, c.fn, c.want)
		}
	}
}

// MarkWritten keeps the zone and the glue of the write, so a later result
// naming the same servers owes nothing and one naming others owes again.
func TestMarkWrittenKeepsTheZoneAndTheGlue(t *testing.T) {
	servers := []NameServer{{Name: "ns2.t1.omani.works.", Address: "198.51.100.2", Region: "b"}, {Name: "ns1.t1.omani.works.", Address: "198.51.100.1", Region: "a"}}
	z := ZoneDelegation{Decision: ZoneDelegated}
	z.MarkWritten("omani.works.", servers)
	if z.WrittenInto != "omani.works." {
		t.Errorf("WrittenInto = %q, want omani.works.", z.WrittenInto)
	}
	if want := "ns1.t1.omani.works.=198.51.100.1,ns2.t1.omani.works.=198.51.100.2"; z.WrittenAddresses != want {
		t.Errorf("WrittenAddresses = %q, want %q", z.WrittenAddresses, want)
	}
	if DelegationOwed(z, &Result{NameServers: servers}) {
		t.Error("the glue just written is owed again")
	}
	other := []NameServer{servers[0], {Name: "ns1.t1.omani.works.", Address: "203.0.113.1", Region: "a"}}
	if !DelegationOwed(z, &Result{NameServers: other}) {
		t.Error("a result naming another address is not owed")
	}
}

// A deployment the parent creates carries the switch whatever the body
// said, and it reaches the module's variables through providerSpec.
func TestForNewDeploymentSetsTheDNSEdgeOnlySwitch(t *testing.T) {
	for _, body := range []Request{{}, {DNSEdgeOnly: false, OrgName: "Acme"}, {DNSEdgeOnly: true}} {
		got := ForNewDeployment(body)
		if !got.DNSEdgeOnly {
			t.Errorf("ForNewDeployment(%+v).DNSEdgeOnly = false", body)
		}
		if got.OrgName != body.OrgName {
			t.Errorf("ForNewDeployment changed OrgName %q to %q", body.OrgName, got.OrgName)
		}
	}
}

// providerSpec passes the switch as it is: on for a created deployment, off
// for an installed record that lacks the key.
func TestProviderSpecCarriesTheDNSEdgeOnlySwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		r := Request{DNSEdgeOnly: on}
		if got := r.providerSpec().DNSEdgeOnly; got != on {
			t.Errorf("Request{DNSEdgeOnly: %v}.providerSpec().DNSEdgeOnly = %v", on, got)
		}
	}
}
