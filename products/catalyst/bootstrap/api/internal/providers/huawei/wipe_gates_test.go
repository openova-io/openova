package huawei

// The wipe and the sweep judged together on one stand-in account: what is the
// deployment's own is released and counted, what is somebody else's is
// neither, and the report says what is true at the end.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// noIdentityBody is the measured answer of a cloud whose gateway publishes no
// identity API (docs/ledger/plan/spikes/SOV-070.md).
const noIdentityBody = `{"error_msg":"The API does not exist or has not been published in the environment","error_code":"APIGW.0101"}`

const foreignBandwidth = "runner-3-bandwidth-0a1b"

// gateAccount is owInventory with an unbound address of A, and the things of
// an owner outside the platform: an unbound address, a bound one, a peering
// and a NAT gateway on networks that are not A's.
func gateAccount(t *testing.T) *owCloud {
	return &owCloud{t: t, may: "A", res: append(owInventory(),
		&owRes{kind: "eip", id: "A-unbound", name: owPA + "-region-b-nat-bw", owner: "A"},
		&owRes{kind: "eip", id: "F-unbound", name: foreignBandwidth, owner: "foreign"},
		&owRes{kind: "eip", id: "F-bound", name: "runner-1-bandwidth-0a1b", owner: "foreign", bound: true},
		&owRes{kind: "peering", id: "F-peer", name: "site-link", owner: "foreign", vpc: "F-vpc"},
		&owRes{kind: "nat", id: "F-nat", name: "site-nat", owner: "foreign"},
	)}
}

// gateServe serves the account; hook answers a call first and reports whether
// it did. The account holds no volume. The purge passes run without their pauses.
func gateServe(t *testing.T, cloud *owCloud, hook func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	owServeBucket(t, cloud, &obsFakeS3{bucket: owPA, exists: true, listed: true})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuseFirewallCall(w, r) || hook != nil && hook(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/cloudvolumes/detail") {
			bdAnswer(w, 200, map[string]any{"volumes": []any{}})
			return
		}
		cloud.ServeHTTP(w, r)
	}))
	endpointFor = func(string, string, string) string { return srv.URL } // owServeBucket restores it
	settle, ports, destroy := purgeSettle, computePortsSettle, tofuDestroy
	purgeSettle, computePortsSettle = func(int) time.Duration { return 0 }, 0
	tofuDestroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { return nil }
	t.Cleanup(func() { purgeSettle, computePortsSettle, tofuDestroy = settle, ports, destroy; srv.Close() })
}

func gateCreds() providers.ProviderCreds {
	return providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "proj"})}
}

func gateWipe(t *testing.T) (*providers.WipeResult, string) {
	t.Helper()
	var lines []string
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}},
		func(msg string) { lines = append(lines, msg) })
	if err != nil {
		t.Fatalf("Wipe: %v", err)
	}
	return out, strings.Join(lines, "\n")
}

func gateSweep(t *testing.T) (*providers.LeftoverReport, map[string]providers.LeftoverKind) {
	t.Helper()
	rep, err := New().ListLeftovers(context.Background(), providers.LeftoverSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds()})
	if err != nil {
		t.Fatalf("ListLeftovers: %v", err)
	}
	kinds := map[string]providers.LeftoverKind{}
	for _, k := range rep.Kinds {
		kinds[k.Kind] = k
	}
	return rep, kinds
}

// addressOf is the address the stand-in account gives the resource id.
func addressOf(cloud *owCloud, id string) string {
	for i, x := range cloud.res {
		if x.id == id {
			return fmt.Sprintf("198.51.100.%d", i+1)
		}
	}
	return ""
}

func errorsWith(out *providers.WipeResult, part string) int {
	n := 0
	for _, e := range out.Errors {
		if strings.Contains(e, part) {
			n++
		}
	}
	return n
}

// The wipe releases the unbound addresses of its own deployment and no other
// address, peering or NAT gateway.
func TestWipe_ReleasesOnlyItsOwnUnboundAddress(t *testing.T) {
	cloud := gateAccount(t)
	gateServe(t, cloud, nil)
	out, _ := gateWipe(t)
	if alive, _ := cloud.owLeft("A"); len(alive) != 0 {
		t.Errorf("after the wipe of A the cloud still holds %v of A", alive)
	}
	for _, o := range []string{"B", "C", "none", "bastion", "foreign"} {
		if _, gone := cloud.owLeft(o); len(gone) != 0 {
			t.Errorf("the wipe of A removed %v of %s", gone, o)
		}
	}
	released := strings.Join(out.ProviderPurge["floating_ips"], " ")
	if own := addressOf(cloud, "A-unbound"); !strings.Contains(released+" ", own+" ") {
		t.Errorf("released addresses %q do not name %s, the unbound address of A", released, own)
	}
	if len(out.Errors) != 0 || !out.VerifiedZeroOrphans {
		t.Errorf("errors %v, VerifiedZeroOrphans %v; want none and true", out.Errors, out.VerifiedZeroOrphans)
	}
}

// The sweep counts the deployment's own addresses, names the unbound
// addresses of others apart, and counts nothing after the wipe.
func TestSweep_CountsOnlyTheDeploymentsOwn(t *testing.T) {
	cloud := gateAccount(t)
	gateServe(t, cloud, nil)
	foreign := addressOf(cloud, "F-unbound") + ` (bandwidth "` + foreignBandwidth + `")`
	has := func(list []string, want string) bool {
		for _, l := range list {
			if l == want {
				return true
			}
		}
		return false
	}

	_, kinds := gateSweep(t)
	addr := kinds["addresses"]
	if len(addr.Leftovers) != 3 || !has(addr.Leftovers, addressOf(cloud, "A-eip")) ||
		!has(addr.Leftovers, addressOf(cloud, "A-rotated")) || !has(addr.Leftovers, addressOf(cloud, "A-unbound")) {
		t.Errorf("before the wipe the sweep counts the addresses %v, want the three of A", addr.Leftovers)
	}
	if !has(addr.NotCounted, foreign) {
		t.Errorf("the addresses not counted are %v, want %s among them", addr.NotCounted, foreign)
	}

	gateWipe(t)
	rep, kinds := gateSweep(t)
	if rep.LeftoverCount() != 0 {
		t.Errorf("after the wipe the sweep counts %d leftovers: %+v", rep.LeftoverCount(), rep.Kinds)
	}
	if !has(kinds["addresses"].NotCounted, foreign) {
		t.Errorf("after the wipe the addresses not counted are %v, want %s among them", kinds["addresses"].NotCounted, foreign)
	}
	for _, l := range kinds["addresses"].NotCounted {
		if strings.Contains(l, bastionEIPAddress) || strings.HasPrefix(l, addressOf(cloud, "F-bound")+" ") {
			t.Errorf("%s is in use or protected and is named as abandoned", l)
		}
	}
}

// A detached volume whose metadata names another deployment is not counted;
// one that names this deployment is, and one that names none is with that label.
func TestSweep_DetachedVolumesOfOthersAreNotCounted(t *testing.T) {
	a := cleanAnswers()
	a["/cloudvolumes/detail"] = `{"volumes":[
		{"id":"1","name":"pvc-own","status":"available","attachments":[],"metadata":{"cluster_id":"catalyst-x-0123abcd-cluster"}},
		{"id":"2","name":"pvc-other","status":"available","attachments":[],"metadata":{"cluster_id":"catalyst-x-0123abce-cluster"}},
		{"id":"3","name":"pvc-unnamed","status":"available","attachments":[],"metadata":{}}]}`
	fakeCloud(t, a)
	r, err := New().ListLeftovers(context.Background(), leftoverSpec)
	if err != nil {
		t.Fatalf("ListLeftovers: %v", err)
	}
	v := r.Kinds[1]
	if v.Kind != "volumes" || !reflect.DeepEqual(v.Leftovers, []string{"pvc-own", "pvc-unnamed (names no deployment)"}) || !reflect.DeepEqual(v.NotCounted, []string{"pvc-other"}) {
		t.Fatalf("%+v; want pvc-own and pvc-unnamed counted and pvc-other not", v)
	}
}

// Only the gateway's exact answer "not published" means that the cloud has no
// identity API; every other failure stays one, in the sweep and in the wipe.
func TestIdentityAPINotPublished(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		none bool
	}{
		{"the API is not published", 404, noIdentityBody, true},
		{"a 404 without a body", 404, "", false},
		{"a 404 with another code", 404, `{"error_code":"APIGW.0102"}`, false},
		{"the code only in the message", 404, `{"error_msg":"APIGW.0101"}`, false},
		{"a refused key", 401, `{"error_code":"APIGW.0301"}`, false},
		{"no rights", 403, noIdentityBody, false},
		{"a server error", 500, noIdentityBody, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/v3/users") {
					return false
				}
				w.WriteHeader(c.code)
				_, _ = w.Write([]byte(c.body))
				return true
			})
			out, lines := gateWipe(t)
			if got := errorsWith(out, "list IAM users") == 0; got != c.none {
				t.Errorf("the wipe's errors are %v; want an identity error: %v", out.Errors, !c.none)
			}
			if got := strings.Contains(lines, "this cloud has no identity API: nothing to list"); got != c.none {
				t.Errorf("the wipe says that the cloud has no identity API: %v, want %v", got, c.none)
			}
			rep, err := New().ListLeftovers(context.Background(), providers.LeftoverSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds()})
			if !c.none {
				if err == nil || rep != nil {
					t.Errorf("the sweep gives report %+v, error %v; want no report and an error", rep, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the sweep fails: %v", err)
			}
			for _, k := range rep.Kinds {
				if k.Kind == "iam_users" && (k.Note != "this cloud has no identity API: nothing to list" || k.Used != 0 || k.Leftovers == nil || len(k.Leftovers) != 0) {
					t.Errorf("iam_users is %+v; want an empty list and the note", k)
				}
			}
		})
	}
}

// The report carries the errors of the last purge pass; those a later pass
// superseded are in the progress stream.
func TestWipe_ReportsTheErrorsOfItsLastPass(t *testing.T) {
	// failing makes the n-th security group listing after the destroy fail
	// when when(n) says so. The purge and the verify each list once a pass.
	failing := func(t *testing.T, cloud *owCloud, destroyErr error, when func(n int) bool) {
		destroyed, n := false, 0
		gateServe(t, cloud, func(w http.ResponseWriter, r *http.Request) bool {
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			if !destroyed || r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/security-groups") {
				return false
			}
			if n++; !when(n) {
				return false
			}
			w.WriteHeader(500)
			_, _ = w.Write([]byte("listing " + strconv.Itoa(n)))
			return true
		})
		tofuDestroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			destroyed = true
			return destroyErr
		}
	}

	t.Run("the second pass is clean", func(t *testing.T) {
		failing(t, gateAccount(t), nil, func(n int) bool { return n == 1 })
		out, lines := gateWipe(t)
		if len(out.Errors) != 0 || !out.VerifiedZeroOrphans {
			t.Errorf("errors %v, VerifiedZeroOrphans %v; want none and true", out.Errors, out.VerifiedZeroOrphans)
		}
		if !strings.Contains(lines, "superseded by pass 2: list SG: ") {
			t.Errorf("the progress stream does not hold the first pass's error:\n%s", lines)
		}
	})
	t.Run("an error before the passes stays", func(t *testing.T) {
		failing(t, gateAccount(t), errors.New("state is locked"), func(n int) bool { return n == 1 })
		out, _ := gateWipe(t)
		if len(out.Errors) != 1 || errorsWith(out, "tofu destroy: state is locked") != 1 {
			t.Errorf("errors %v; want the destroy's alone", out.Errors)
		}
	})
	t.Run("every pass fails", func(t *testing.T) {
		failing(t, gateAccount(t), nil, func(n int) bool { return n%2 == 1 })
		out, _ := gateWipe(t)
		if len(out.Errors) != 2 || errorsWith(out, "listing 11") != 1 || errorsWith(out, "G103") != 1 || out.VerifiedZeroOrphans {
			t.Errorf("errors %v, VerifiedZeroOrphans %v; want the two of pass 6 and false", out.Errors, out.VerifiedZeroOrphans)
		}
	})
}

// A failed listing of the addresses by name is an error of the wipe: without
// it an address of the deployment is neither released nor named.
func TestWipe_ReportsAFailedAddressListing(t *testing.T) {
	gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/publicips") {
			return false
		}
		w.WriteHeader(500)
		return true
	})
	out, _ := gateWipe(t)
	if errorsWith(out, "list EIP by name-prefix: ") != 1 {
		t.Errorf("errors %v; want the failed listing by name", out.Errors)
	}
}

// pagedCloud holds total items of one list, the last one of the deployment. It
// pages as the kind does, and gives 100 items when it is asked without a limit.
func pagedCloud(t *testing.T, path, key, mode string, total int, ignoresPaging bool) {
	t.Helper()
	others := fakeAnswers(t, cleanAnswers())
	serveFakeCloud(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, path) {
			others(w, r)
			return
		}
		q := r.URL.Query()
		limit, start := 100, 0
		if l, err := strconv.Atoi(q.Get("limit")); err == nil {
			limit = l
		}
		off, _ := strconv.Atoi(q.Get("offset"))
		switch {
		case ignoresPaging:
		case mode == "page" && off > 0:
			start = (off - 1) * limit
		case mode == "offset":
			start = off
		case mode == "marker" && q.Get("marker") != "":
			start, _ = strconv.Atoi(strings.TrimPrefix(q.Get("marker"), "id-"))
			start++
		case mode == "name" && q.Get("marker") != "": // the name of the last key pair
			start = total
			if n, err := strconv.Atoi(strings.TrimPrefix(q.Get("marker"), "other-")); err == nil {
				start = n + 1
			}
		case mode == "link":
			start, _ = strconv.Atoi(q.Get("from"))
		}
		list := []map[string]any{}
		for i := start; i < total && i < start+limit; i++ {
			name := "other-" + strconv.Itoa(i)
			if i == total-1 {
				name = lp + "-last"
			}
			if mode == "name" {
				list = append(list, map[string]any{"keypair": map[string]any{"name": name}})
				continue
			}
			list = append(list, map[string]any{"id": "id-" + strconv.Itoa(i), "name": name, "bandwidth_name": name, "public_ip_address": name})
		}
		answer := map[string]any{key: list}
		if mode == "link" {
			links := map[string]any{"next": nil}
			if start+limit < total {
				links["next"] = "https://iam.example.test/v3/users?from=" + strconv.Itoa(start+limit)
			}
			answer["links"] = links
		}
		bdAnswer(w, 200, answer)
	}))
}

// A list longer than one page is read to its end, and a cloud that answers
// every page alike gives an error, not a report and not an endless sweep.
func TestSweep_ReadsEveryPage(t *testing.T) {
	for _, c := range []struct{ kind, path, key, mode string }{
		{"servers", "/cloudservers/detail", "servers", "page"},
		{"volumes", "/cloudvolumes/detail", "volumes", "offset"},
		{"addresses", "/publicips", "publicips", "marker"},
		{"load_balancers", "/elb/loadbalancers", "loadbalancers", "marker"},
		{"nat_gateways", "/nat_gateways", "nat_gateways", "marker"},
		{"networks", "/vpcs", "vpcs", "marker"},
		{"security_groups", "/security-groups", "security_groups", "marker"},
		{"keypairs", "/os-keypairs", "keypairs", "name"},
		{"peerings", "/vpc/peerings", "peerings", "marker"},
		{"iam_users", "/v3/users", "users", "link"},
	} {
		t.Run(c.kind, func(t *testing.T) {
			for _, total := range []int{400, 450} {
				pagedCloud(t, c.path, c.key, c.mode, total, false)
				r, err := New().ListLeftovers(context.Background(), leftoverSpec)
				if err != nil {
					t.Fatalf("ListLeftovers: %v", err)
				}
				for _, k := range r.Kinds {
					if k.Kind == c.kind && (k.Used != total || !reflect.DeepEqual(k.Leftovers, []string{lp + "-last"})) {
						t.Errorf("used %d, leftovers %v; want %d and the last item", k.Used, k.Leftovers, total)
					}
				}
			}
			pagedCloud(t, c.path, c.key, c.mode, 450, true)
			if r, err := New().ListLeftovers(context.Background(), leftoverSpec); err == nil || r != nil {
				t.Errorf("a cloud that ignores the paging: report %+v, error %v; want no report and an error", r, err)
			}
		})
	}
}
