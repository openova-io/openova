package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The tests of inventory.go answer every request through the transport of
// providers.WithInventoryTransport: no request leaves the process, and the
// credentials are not real. The region of the credentials differs from the
// cloud region of the scope on purpose: the listing reads the region of the
// scope, and every machine carries it.

const invPrefix = "catalyst-t01-omani-works-0a1b2c3d"

func invCreds() providers.ProviderCreds {
	return providers.ProviderCreds{Raw: map[string]string{
		"access_key": "fixture-access", "secret_key": "fixture-not-a-secret", "project_id": "fixture-project",
		"region": "fixture-region-0", "cloud_api_domain": "cloud.invalid", "cloud_api_insecure_tls": "false",
	}}
}

func invScope() providers.InventoryScope {
	return providers.InventoryScope{CloudRegion: "fixture-region-1", NamePrefix: invPrefix, NetworkIDs: []string{"vpc-a"}}
}

// invServer is one server of the list call in vpc, with every field the
// inventory reads.
func invServer(id, name, vpc string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "status": "ACTIVE",
		"flavor":   map[string]any{"id": "s6.xlarge.2", "vcpus": "4", "ram": "8192"},
		"image":    map[string]any{"id": "image-1"},
		"metadata": map[string]any{"vpc_id": vpc},
		"tags":     []string{"role=worker"},
		"addresses": map[string]any{vpc: []map[string]any{
			{"addr": "10.0.0." + id, "OS-EXT-IPS:type": "fixed", "OS-EXT-IPS-MAC:mac_addr": "fa:16:3e:00:00:" + id},
		}},
	}
}

// invPage is the body of one page: count, then the servers.
func invPage(count int, servers ...map[string]any) string {
	b, _ := json.Marshal(map[string]any{"count": count, "servers": servers})
	return string(b)
}

// invCloud answers page n (offset n) with pages[n-1]: a status and a body,
// or the error err when the status is 0.
type invCloud struct {
	pages []invAnswer

	mu   sync.Mutex
	sent []*http.Request
}

type invAnswer struct {
	status int
	body   string
	err    error
}

func (c *invCloud) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.sent = append(c.sent, req)
	c.mu.Unlock()
	page, err := strconv.Atoi(req.URL.Query().Get("offset"))
	if err != nil || page < 1 || page > len(c.pages) {
		return nil, fmt.Errorf("no answer to %s %s", req.Method, req.URL)
	}
	a := c.pages[page-1]
	if a.status == 0 {
		return nil, a.err
	}
	return &http.Response{StatusCode: a.status, Body: io.NopCloser(strings.NewReader(a.body)), Request: req}, nil
}

func (c *invCloud) list(t *testing.T, scope providers.InventoryScope) (providers.InventoryResult, error) {
	t.Helper()
	ctx := providers.WithInventoryTransport(context.Background(), func(http.RoundTripper) http.RoundTripper { return c })
	return New().ListMachines(ctx, invCreds(), scope)
}

func invOK(body string) invAnswer { return invAnswer{status: http.StatusOK, body: body} }

func invNames(res providers.InventoryResult) []string {
	var out []string
	for _, m := range res.Machines {
		out = append(out, m.Name)
	}
	return out
}

// mustNotKnown fails unless err is ErrInventoryNotKnown naming reason, with
// no machine and every scope not readable.
func invMustNotKnown(t *testing.T, res providers.InventoryResult, err error, reason string) {
	t.Helper()
	if !errors.Is(err, providers.ErrInventoryNotKnown) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error %v, want providers.ErrInventoryNotKnown naming %q", err, reason)
	}
	if len(res.Machines) != 0 {
		t.Fatalf("%d machines with an inventory that is not known, want none", len(res.Machines))
	}
	for _, s := range res.Scopes {
		if s.Readable || s.Error == "" {
			t.Fatalf("scope %+v, want not readable with the reason", s)
		}
	}
}

func TestListMachinesFollowsTwoPages(t *testing.T) {
	c := &invCloud{pages: []invAnswer{
		invOK(invPage(3, invServer("11", invPrefix+"-cp1", "vpc-a"), invServer("12", invPrefix+"-cp2", "vpc-a"))),
		invOK(invPage(3, invServer("13", invPrefix+"-worker1", "vpc-a"))),
	}}
	res, err := c.list(t, invScope())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := invNames(res), []string{invPrefix + "-cp1", invPrefix + "-cp2", invPrefix + "-worker1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("machines %q, want %q", got, want)
	}
	if want := []providers.InventoryScopeResult{{Name: "vpc-a", Readable: true, Count: 3}}; !reflect.DeepEqual(res.Scopes, want) {
		t.Fatalf("scopes %+v, want %+v", res.Scopes, want)
	}
	if len(c.sent) != 2 {
		t.Fatalf("%d requests, want 2: the list ends when the servers read reach the count", len(c.sent))
	}
	for i, r := range c.sent {
		want := fmt.Sprintf("https://ecs.fixture-region-1.cloud.invalid/v1/fixture-project/cloudservers/detail?limit=1000&offset=%d", i+1)
		if r.Method != http.MethodGet || r.URL.String() != want {
			t.Errorf("request %d is %s %s, want GET %s", i+1, r.Method, r.URL, want)
		}
		if r.Header.Get("Authorization") == "" {
			t.Errorf("request %d is not signed", i+1)
		}
	}
}

// Three pages, the second failing: the inventory is not known, no machine of
// the first page is listed, and the third page is never asked for.
func TestListMachinesThreePagesSecondFails(t *testing.T) {
	for _, second := range []invAnswer{
		{status: http.StatusInternalServerError, body: `{"error_code":"Ecs.0000"}`},
		{status: http.StatusTooManyRequests, body: `{"error_code":"APIGW.0308"}`},
		{err: errors.New("i/o timeout")},
		invOK(`{"count": 3, "servers": [`),
	} {
		c := &invCloud{pages: []invAnswer{
			invOK(invPage(3, invServer("11", invPrefix+"-cp1", "vpc-a"))),
			second,
			invOK(invPage(3, invServer("13", invPrefix+"-worker1", "vpc-a"))),
		}}
		res, err := c.list(t, invScope())
		invMustNotKnown(t, res, err, "page 2 of the server list")
		if len(c.sent) != 2 {
			t.Errorf("%d requests, want 2", len(c.sent))
		}
	}
}

func TestListMachinesNamesTheReason(t *testing.T) {
	for _, tc := range []struct {
		answer invAnswer
		reason string
	}{
		{invAnswer{status: http.StatusTooManyRequests, body: `{"error_code":"APIGW.0308"}`}, "rate limited by the cloud (status 429): {\"error_code\":\"APIGW.0308\"}"},
		{invAnswer{status: http.StatusForbidden, body: `{"error_code":"Ecs.0000"}`}, "status 403: {\"error_code\":\"Ecs.0000\"}"},
		{invAnswer{err: errors.New("i/o timeout")}, "i/o timeout"},
		{invOK(`<html>`), "the answer cannot be read"},
	} {
		res, err := (&invCloud{pages: []invAnswer{tc.answer}}).list(t, invScope())
		invMustNotKnown(t, res, err, tc.reason)
	}
}

// Every way the end of the list is not known.
func TestListMachinesEndOfListNotKnown(t *testing.T) {
	s := func(id string) map[string]any { return invServer(id, invPrefix+"-m"+id, "vpc-a") }
	long := make([]invAnswer, inventoryMaxPages+1)
	for i := range long {
		long[i] = invOK(invPage(1000*inventoryMaxPages+1, s(strconv.Itoa(i+1))))
	}
	for _, tc := range []struct {
		name   string
		pages  []invAnswer
		reason string
	}{
		{"no count", []invAnswer{invOK(`{"servers": []}`)}, "names no count"},
		{"the count changes", []invAnswer{invOK(invPage(2, s("1"))), invOK(invPage(3, s("2")))}, "the server count changed from 2 to 3"},
		{"a server comes back", []invAnswer{invOK(invPage(2, s("1"))), invOK(invPage(2, s("1")))}, "server 1 is on page 2 again"},
		{"a server without an id", []invAnswer{invOK(invPage(1, s("")))}, "a server without an id"},
		{"more servers than the count", []invAnswer{invOK(invPage(1, s("1"), s("2")))}, "2 servers read, more than the count 1"},
		{"an empty page before the count", []invAnswer{invOK(invPage(2, s("1"))), invOK(invPage(2))}, "page 2 of the server list is empty after 1 of the 2 servers"},
		{"more pages than the cap", long, fmt.Sprintf("longer than %d pages", inventoryMaxPages)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &invCloud{pages: tc.pages}
			res, err := c.list(t, invScope())
			invMustNotKnown(t, res, err, tc.reason)
		})
	}
}

// An empty account is known and empty: count 0 on the first page.
func TestListMachinesEmptyAccount(t *testing.T) {
	res, err := (&invCloud{pages: []invAnswer{invOK(invPage(0))}}).list(t, invScope())
	if err != nil || len(res.Machines) != 0 || len(res.Scopes) != 1 || !res.Scopes[0].Readable {
		t.Fatalf("result %+v, error %v; want a readable scope with no machine", res, err)
	}
}

// The prefix match ends at the separator, and only the networks of the scope
// are listed.
func TestListMachinesOnlyThisSovereign(t *testing.T) {
	c := &invCloud{pages: []invAnswer{invOK(invPage(6,
		invServer("1", "sov1", "vpc-a"),
		invServer("2", "sov1-cp1", "vpc-a"),
		invServer("3", "sov10-cp1", "vpc-a"),
		invServer("4", "sov1cp1", "vpc-a"),
		invServer("5", "sov1-cp2", "vpc-other"),
		invServer("6", "xsov1-cp1", "vpc-a"),
	))}}
	scope := invScope()
	scope.NamePrefix = "sov1"
	res, err := c.list(t, scope)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := invNames(res), []string{"sov1", "sov1-cp1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("machines %q, want %q", got, want)
	}
	for _, m := range res.Machines {
		if m.Region != "fixture-region-1" || m.Network != "vpc-a" {
			t.Errorf("machine %s: region %q, network %q", m.Name, m.Region, m.Network)
		}
	}
}

// A server the scope owns that names no VPC cannot be placed: the inventory
// is not known rather than short of it.
func TestListMachinesServerWithoutVPC(t *testing.T) {
	srv := invServer("1", invPrefix+"-cp1", "")
	res, err := (&invCloud{pages: []invAnswer{invOK(invPage(1, srv))}}).list(t, invScope())
	invMustNotKnown(t, res, err, "names no VPC")
	// A server outside the prefix that names no VPC is not ours: no matter.
	srv = invServer("2", "another-cluster-cp1", "")
	if _, err := (&invCloud{pages: []invAnswer{invOK(invPage(1, srv))}}).list(t, invScope()); err != nil {
		t.Fatal(err)
	}
}

// An incomplete scope is refused before any request; a credential the
// adapter cannot use makes the inventory not known before any request.
func TestListMachinesRefusesBeforeAnyRequest(t *testing.T) {
	for _, scope := range []providers.InventoryScope{
		{CloudRegion: "fixture-region-1", NetworkIDs: []string{"vpc-a"}},
		{CloudRegion: "fixture-region-1", NamePrefix: " ", NetworkIDs: []string{"vpc-a"}},
		{CloudRegion: "fixture-region-1", NamePrefix: "sov1-", NetworkIDs: []string{"vpc-a"}},
		{CloudRegion: "fixture-region-1", NamePrefix: "sov1"},
		{NamePrefix: "sov1", NetworkIDs: []string{"vpc-a"}},
	} {
		c := &invCloud{}
		if _, err := c.list(t, scope); !errors.Is(err, providers.ErrScopeRequired) || len(c.sent) != 0 {
			t.Errorf("scope %+v: error %v and %d requests, want providers.ErrScopeRequired and none", scope, err, len(c.sent))
		}
	}
	c := &invCloud{}
	ctx := providers.WithInventoryTransport(context.Background(), func(http.RoundTripper) http.RoundTripper { return c })
	res, err := New().ListMachines(ctx, providers.ProviderCreds{Raw: map[string]string{"access_key": "fixture-access"}}, invScope())
	invMustNotKnown(t, res, err, "secret_key is required")
	if len(c.sent) != 0 {
		t.Fatalf("%d requests with credentials the adapter cannot use", len(c.sent))
	}
}

func TestInventoryMachineStatus(t *testing.T) {
	for status, want := range map[string]string{
		"ACTIVE": providers.StatusRunning, "SHUTOFF": providers.StatusStopped,
		"BUILD": providers.StatusOther, "ERROR": providers.StatusOther, "REBOOT": providers.StatusOther, "": "",
	} {
		var s ecsDetail
		s.Status = status
		m := inventoryMachine(s, "r")
		if m.Status != want || m.Known(providers.FieldStatus) != (status != "") {
			t.Errorf("status %q: %q known %t, want %q", status, m.Status, m.Known(providers.FieldStatus), want)
		}
	}
}

// Each field the answer does not give is not known and holds no value.
func TestInventoryMachineNotKnown(t *testing.T) {
	full := func() ecsDetail {
		var s ecsDetail
		b, _ := json.Marshal(invServer("1", invPrefix+"-cp1", "vpc-a"))
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		change   func(*ecsDetail)
		notKnown []string
	}{
		{"a full answer", func(*ecsDetail) {}, nil},
		{"no flavor id", func(s *ecsDetail) { s.Flavor.ID = "" }, []string{providers.FieldFlavor}},
		{"no vcpus", func(s *ecsDetail) { s.Flavor.VCPUs = nil }, []string{providers.FieldVCPU}},
		{"vcpus 0", func(s *ecsDetail) { s.Flavor.VCPUs = json.RawMessage(`"0"`) }, []string{providers.FieldVCPU}},
		{"vcpus not a number", func(s *ecsDetail) { s.Flavor.VCPUs = json.RawMessage(`"four"`) }, []string{providers.FieldVCPU}},
		{"no ram", func(s *ecsDetail) { s.Flavor.RAM = json.RawMessage(`null`) }, []string{providers.FieldMemoryMiB}},
		{"no image", func(s *ecsDetail) { s.Image.ID = "" }, []string{providers.FieldImageID}},
		{"no tags", func(s *ecsDetail) { s.Tags = nil }, []string{providers.FieldTags}},
		{"no addresses", func(s *ecsDetail) { s.Addresses = nil },
			[]string{providers.FieldMACs, providers.FieldPrivateIPs, providers.FieldPublicIPs}},
		{"an address of no known type", func(s *ecsDetail) { s.Addresses["vpc-a"][0].Type = "" },
			[]string{providers.FieldPrivateIPs, providers.FieldPublicIPs}},
		{"an address without a value", func(s *ecsDetail) { s.Addresses["vpc-a"][0].Addr = "" },
			[]string{providers.FieldPrivateIPs, providers.FieldPublicIPs}},
		{"an address without a MAC", func(s *ecsDetail) { s.Addresses["vpc-a"][0].MAC = "" }, []string{providers.FieldMACs}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := full()
			tc.change(&s)
			m := inventoryMachine(s, "fixture-region-1")
			if !reflect.DeepEqual(m.NotKnown, tc.notKnown) {
				t.Fatalf("NotKnown %q, want %q", m.NotKnown, tc.notKnown)
			}
			values := map[string]bool{
				providers.FieldFlavor: m.Flavor != "", providers.FieldVCPU: m.VCPU != 0, providers.FieldMemoryMiB: m.MemoryMiB != 0,
				providers.FieldImageID: m.ImageID != "", providers.FieldTags: m.Tags != nil, providers.FieldPrivateIPs: m.PrivateIPs != nil,
				providers.FieldPublicIPs: m.PublicIPs != nil, providers.FieldMACs: m.MACs != nil,
			}
			for f, has := range values {
				if has != m.Known(f) {
					t.Errorf("field %s holds a value %t, known %t", f, has, m.Known(f))
				}
			}
			if m.InstanceUUID != s.ID || m.Region != "fixture-region-1" || m.Network != "vpc-a" {
				t.Errorf("instance UUID %q, region %q, network %q", m.InstanceUUID, m.Region, m.Network)
			}
		})
	}
}

// The addresses: fixed ones are private, floating ones public, the MACs
// without repeats; a machine with no public address has an empty, known list.
func TestInventoryMachineAddresses(t *testing.T) {
	var s ecsDetail
	b := `{"id":"1","addresses":{"vpc-a":[
		{"addr":"10.0.0.2","OS-EXT-IPS:type":"fixed","OS-EXT-IPS-MAC:mac_addr":"fa:16:3e:00:00:02"},
		{"addr":"203.0.113.2","OS-EXT-IPS:type":"floating","OS-EXT-IPS-MAC:mac_addr":"fa:16:3e:00:00:02"},
		{"addr":"10.0.0.1","OS-EXT-IPS:type":"fixed","OS-EXT-IPS-MAC:mac_addr":"fa:16:3e:00:00:01"}]}}`
	if err := json.Unmarshal([]byte(b), &s); err != nil {
		t.Fatal(err)
	}
	m := inventoryMachine(s, "r")
	if !reflect.DeepEqual(m.PrivateIPs, []string{"10.0.0.1", "10.0.0.2"}) || !reflect.DeepEqual(m.PublicIPs, []string{"203.0.113.2"}) ||
		!reflect.DeepEqual(m.MACs, []string{"fa:16:3e:00:00:01", "fa:16:3e:00:00:02"}) {
		t.Fatalf("private %q, public %q, MACs %q", m.PrivateIPs, m.PublicIPs, m.MACs)
	}
	clear(s.Addresses)
	m = inventoryMachine(s, "r")
	if m.PublicIPs == nil || len(m.PublicIPs) != 0 || !m.Known(providers.FieldPublicIPs) {
		t.Fatalf("public %#v known %t, want an empty known list", m.PublicIPs, m.Known(providers.FieldPublicIPs))
	}
}

func TestPositiveInt(t *testing.T) {
	for raw, want := range map[string]int{
		`"4"`: 4, `8`: 8, `"8192"`: 8192, `"0"`: 0, `0`: 0, `-1`: 0, `"-2"`: 0, `"4.5"`: 0, `4.5`: 0, `null`: 0, `""`: 0, `true`: 0, ``: 0,
	} {
		n, ok := positiveInt(json.RawMessage(raw))
		if n != want || ok != (want > 0) {
			t.Errorf("positiveInt(%s) = %d, %t; want %d", raw, n, ok, want)
		}
	}
}
