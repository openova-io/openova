package huawei

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// tenantCloud is a cloud project behind a TLS server: what each call answers,
// by its path. A path without an answer is one the cloud does not publish.
type tenantCloud struct {
	answers map[string]any
	status  map[string][]int // the first statuses of a path, before its answer
	asked   []string
}

func (c *tenantCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	c.asked = append(c.asked, key)
	w.Header().Set("Content-Type", "application/json")
	if s := c.status[key]; len(s) > 0 {
		c.status[key] = s[1:]
		w.WriteHeader(s[0])
		return
	}
	a, ok := c.answers[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":"APIGW.0101","error_msg":"The API does not exist or has not been published in the environment"}`))
		return
	}
	_ = json.NewEncoder(w).Encode(a)
}

// The calls of the check.
const (
	callLimits    = "GET /v1/P/cloudservers/limits"
	callFlavors   = "GET /v1/P/cloudservers/flavors"
	callDisks     = "GET /v2/P/os-quota-sets/P"
	callAddresses = "GET /v1/P/quotas"
	callBalancers = "GET /v3/P/elb/quotas"
	listAddresses = "GET /v1/P/publicips"
	listBalancers = "GET /v3/P/elb/loadbalancers"
	listDisks     = "GET /v2/P/cloudvolumes/detail"
)

type object = map[string]any

// freeTenant is an empty project whose limits are limit, by kind (memory in
// GiB). A kind without an entry is not in the cloud's answer.
func freeTenant(limit map[string]int) *tenantCloud {
	compute, disks, resources, balancers := object{}, object{}, []object{}, object{}
	set := func(kind, name, used string, factor int) {
		if n, ok := limit[kind]; ok {
			compute[name], compute[used] = n*factor, 0
		}
	}
	set(quotaMachines, "maxTotalInstances", "totalInstancesUsed", 1)
	set(quotaProcessors, "maxTotalCores", "totalCoresUsed", 1)
	set(quotaMemory, "maxTotalRAMSize", "totalRAMUsed", 1024)
	if n, ok := limit[quotaDisks]; ok {
		disks["volumes"] = object{"limit": n, "in_use": 0, "reserved": 0}
	}
	if n, ok := limit[quotaAddresses]; ok {
		resources = append(resources, object{"type": "publicIp", "used": 0, "quota": n})
	}
	if n, ok := limit[quotaBalancers]; ok {
		balancers["loadbalancer"] = n
	}
	return &tenantCloud{status: map[string][]int{}, answers: map[string]any{
		callLimits:    object{"absolute": compute},
		callDisks:     object{"quota_set": disks},
		callAddresses: object{"quotas": object{"resources": resources}},
		callBalancers: object{"quota": balancers},
		listAddresses: object{"publicips": []object{}},
		listBalancers: object{"loadbalancers": []object{}},
		listDisks:     object{"volumes": []object{}},
	}}
}

// twoRegions is what an installation of two regions with three workers each
// asks for: per region one control plane (4 processors, 32 GiB) and five
// machines of the worker type (8, 64), six system disks, the seal disk and the
// storage driver's sixty, four addresses and two balancers.
var twoRegions = map[string]int{
	quotaMachines: 12, quotaProcessors: 88, quotaMemory: 704, quotaDisks: 134, quotaAddresses: 8, quotaBalancers: 4,
}

func with(limits map[string]int, kind string, n int) map[string]int {
	out := map[string]int{}
	for k, v := range limits {
		out[k] = v
	}
	out[kind] = n
	return out
}

func without(limits map[string]int, kind string) map[string]int {
	out := with(limits, kind, 0)
	delete(out, kind)
	return out
}

func quotaSpec(regions int) providers.ProvisionSpec {
	spec := providers.ProvisionSpec{
		DeploymentID: "aaaaaaaa11112222", SovereignFQDN: "one.example.test", Installation: "test-installation",
		Creds: providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "AK", "secret_key": "SK", "project_id": "P"})},
	}
	for i := range regions {
		spec.Regions = append(spec.Regions, providers.RegionSpec{Code: "r" + string(rune('a'+i)), ControlPlaneSize: "m7n.xlarge.8", WorkerSize: "m7n.2xlarge.8", WorkerCount: 3})
	}
	return spec
}

// askTenant runs the whole pre-flight, the networks' quota and the choice of
// the egress addresses apart, on c. went tells whether the creation went on to
// that choice, the first step that orders something.
func askTenant(t *testing.T, c *tenantCloud, spec providers.ProvisionSpec, inState map[string]bool, edit ...func(string) string) (went bool, msgs []string, err error) {
	t.Helper()
	srv := httptest.NewTLSServer(c)
	origEP, origQuota, origNAT, origDir, origRead := endpointFor, vpcQuota, chooseNAT, provisioner.ProvidersDir, provisioner.ReadInstallation
	defer func() {
		endpointFor, vpcQuota, chooseNAT, provisioner.ProvidersDir, provisioner.ReadInstallation = origEP, origQuota, origNAT, origDir, origRead
		srv.Close()
	}()
	endpointFor = func(string, string, string) string { return srv.URL }
	vpcQuota = func(*Provider, context.Context, hwCreds, string) (int, int, error) { return 0, 5, nil }
	chooseNAT = func(context.Context, providers.ProvisionSpec, map[string]bool, func(string)) ([]providers.StateImport, error) {
		went = true
		return nil, nil
	}
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers")
	doc := testInstallationDoc
	for _, e := range edit {
		doc = e(doc)
	}
	provisioner.ReadInstallation = func(context.Context, string) ([]byte, error) { return []byte(doc), nil }
	_, err = New().Preflight(context.Background(), providers.PreflightInput{Spec: spec, InState: inState, Progress: func(m string) { msgs = append(msgs, m) }})
	return went, msgs, err
}

// refusedWith fails the test unless the creation was refused before its first
// order with every text of want and none of not.
func refusedWith(t *testing.T, went bool, err error, want, not []string) {
	t.Helper()
	if err == nil || went {
		t.Fatalf("refusal %v, went on %v; want a refusal before the first order", err, went)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the refusal does not say %q: %v", w, err)
		}
	}
	for _, n := range not {
		if strings.Contains(err.Error(), n) {
			t.Errorf("the refusal says %q: %v", n, err)
		}
	}
}

// INF-631: a project that holds exactly what the installation asks for is
// enough, and one that is a single unit short of any of the six is refused with
// that number, the needed one beside the free one.
func TestInstallationQuota_EachOfTheSixInTurn(t *testing.T) {
	went, msgs, err := askTenant(t, freeTenant(twoRegions), quotaSpec(2), nil)
	if err != nil || !went {
		t.Fatalf("a large enough project: %v, went on %v; want the creation to go on", err, went)
	}
	if last := msgs[len(msgs)-1]; !strings.Contains(last, "12 needed, 12 free") {
		t.Errorf("the page does not tell the sum: %q", last)
	}
	for _, kind := range quotaKinds {
		t.Run(kind, func(t *testing.T) {
			n := twoRegions[kind]
			went, _, err := askTenant(t, freeTenant(with(twoRegions, kind, n-1)), quotaSpec(2), nil)
			var others []string
			for _, k := range quotaKinds {
				if k != kind {
					others = append(others, k+":")
				}
			}
			refusedWith(t, went, err, []string{fmt.Sprintf("Short: %s: %d needed, %d free.", kind, n, n-1)}, append(others, "Not read"))

			// A limit of zero is a limit.
			went, _, err = askTenant(t, freeTenant(with(twoRegions, kind, 0)), quotaSpec(2), nil)
			refusedWith(t, went, err, []string{fmt.Sprintf("%s: %d needed, 0 free", kind, n)}, nil)

			// One the cloud does not tell is named and not taken for enough.
			went, _, err = askTenant(t, freeTenant(without(twoRegions, kind)), quotaSpec(2), nil)
			refusedWith(t, went, err, []string{fmt.Sprintf("Not read, and not taken for enough: %s (%d needed): the cloud's answer names no limit.", kind, n)}, []string{"Short:"})

			// A negative limit is the cloud's word for none.
			if kind != quotaMemory {
				if went, _, err = askTenant(t, freeTenant(with(twoRegions, kind, -1)), quotaSpec(2), nil); err != nil || !went {
					t.Errorf("without a limit: %v, went on %v; want the creation to go on", err, went)
				}
			}
		})
	}
}

// A project that is short of everything hears every number at once.
func TestInstallationQuota_NamesEveryShortNumberAtOnce(t *testing.T) {
	none := map[string]int{}
	var want []string
	for _, k := range quotaKinds {
		none[k] = 0
		want = append(want, fmt.Sprintf("%s: %d needed, 0 free", k, twoRegions[k]))
	}
	went, _, err := askTenant(t, freeTenant(none), quotaSpec(2), nil)
	refusedWith(t, went, err, want, nil)
}

// Two regions of which each fits alone do not fit together.
func TestInstallationQuota_AddsUpTheRegions(t *testing.T) {
	enoughForOne := with(twoRegions, quotaProcessors, 87)
	if went, _, err := askTenant(t, freeTenant(enoughForOne), quotaSpec(1), nil); err != nil || !went {
		t.Fatalf("one region: %v; want it to fit", err)
	}
	went, _, err := askTenant(t, freeTenant(enoughForOne), quotaSpec(2), nil)
	refusedWith(t, went, err, []string{"2 region(s)", "processors: 88 needed, 87 free"}, nil)
}

// What the project uses already is not free, and a disk that is being made
// counts as used.
func TestInstallationQuota_CountsWhatIsUsed(t *testing.T) {
	c := freeTenant(twoRegions)
	c.answers[callLimits] = object{"absolute": object{
		"maxTotalInstances": 20, "totalInstancesUsed": 9, "maxTotalCores": 100, "totalCoresUsed": 13,
		"maxTotalRAMSize": 1024 * 1024, "totalRAMUsed": 320*1024 + 1}}
	c.answers[callDisks] = object{"quota_set": object{"volumes": object{"limit": 200, "in_use": 60, "reserved": 7}}}
	c.answers[callAddresses] = object{"quotas": object{"resources": []object{{"type": "vpc", "used": 0, "quota": 50}, {"type": "publicIp", "used": 3, "quota": 10}}}}
	c.answers[listBalancers] = object{"loadbalancers": []object{{"id": "a"}, {"id": "b"}}}
	c.answers[callBalancers] = object{"quota": object{"loadbalancer": 5}}
	went, _, err := askTenant(t, c, quotaSpec(2), nil)
	refusedWith(t, went, err, []string{
		"machines: 12 needed, 11 free", "processors: 88 needed, 87 free", "GiB of memory: 704 needed, 703 free",
		"disks: 134 needed, 133 free", "public addresses: 8 needed, 7 free", "load balancers: 4 needed, 3 free",
	}, nil)
}

// A call the cloud does not publish, one it refuses and one that keeps failing
// leave their numbers unread; a call that fails once is asked again.
func TestInstallationQuota_AFailedReadingIsNotEnough(t *testing.T) {
	pauses := recordPauses(t, noEnd)
	c := freeTenant(twoRegions)
	delete(c.answers, callDisks)
	c.status[callBalancers] = []int{403}
	c.status[callLimits] = []int{503, 503, 503}
	went, _, err := askTenant(t, c, quotaSpec(2), nil)
	refusedWith(t, went, err, []string{
		"machines (12 needed): the cloud answered 503", "processors (88 needed): the cloud answered 503",
		"GiB of memory (704 needed): the cloud answered 503", "disks (134 needed): the cloud answered 404",
		"load balancers (4 needed): the cloud answered 403",
	}, []string{"Short:", "public addresses"})
	if len(*pauses) != quotaTries-1 {
		t.Errorf("%d pauses, want %d: only a passing failure is asked again", len(*pauses), quotaTries-1)
	}

	c = freeTenant(twoRegions)
	c.status[callLimits], c.status[callAddresses] = []int{503}, []int{429}
	if went, _, err := askTenant(t, c, quotaSpec(2), nil); err != nil || !went {
		t.Errorf("after one passing failure each: %v, went on %v; want the creation to go on", err, went)
	}
}

// Where the cloud does not tell the limit of the disks or of the balancers, the
// installation document states it and the project's own lists say what is used.
// A limit the cloud tells wins over the stated one.
func TestInstallationQuota_TheStatedLimit(t *testing.T) {
	state := func(disks, balancers int) func(string) string {
		return func(doc string) string {
			return doc + fmt.Sprintf("  quota: {disks: %d, loadBalancers: %d}\n", disks, balancers)
		}
	}
	silent := func() *tenantCloud {
		c := freeTenant(twoRegions)
		delete(c.answers, callDisks)
		delete(c.answers, callBalancers)
		c.answers[listDisks] = object{"volumes": []object{{"id": "a"}, {"id": "b"}}}
		c.answers[listBalancers] = object{"loadbalancers": []object{{"id": "a"}}}
		return c
	}
	if went, _, err := askTenant(t, silent(), quotaSpec(2), nil, state(136, 5)); err != nil || !went {
		t.Errorf("stated and enough: %v, went on %v; want the creation to go on", err, went)
	}
	went, _, err := askTenant(t, silent(), quotaSpec(2), nil, state(135, 4))
	refusedWith(t, went, err, []string{"disks: 134 needed, 133 free", "load balancers: 4 needed, 3 free"}, []string{"Not read"})
	went, _, err = askTenant(t, freeTenant(with(twoRegions, quotaDisks, 1)), quotaSpec(2), nil, state(500, 500))
	refusedWith(t, went, err, []string{"disks: 134 needed, 1 free"}, nil)
	c := silent()
	delete(c.answers, listDisks)
	went, _, err = askTenant(t, c, quotaSpec(2), nil, state(500, 500))
	refusedWith(t, went, err, []string{"disks (134 needed): list volumes"}, nil)
}

// A second try counts only what it still has to order: nothing of what the
// state holds, and no address the first try left for it.
func TestInstallationQuota_ASecondTryAsksForTheRest(t *testing.T) {
	spec := quotaSpec(1)
	held := map[string]bool{
		"huaweicloud_compute_instance.control_plane[0]": true,
		`huaweicloud_compute_instance.worker["ra-0"]`:   true,
		`huaweicloud_compute_instance.edge["ra-1"]`:     true,
		`huaweicloud_vpc_eip.cp["ra"]`:                  true,
		"huaweicloud_vpc_eip.elb_primary[0]":            true,
		"huaweicloud_elb_loadbalancer.primary[0]":       true,
	}
	c := freeTenant(map[string]int{quotaMachines: 3, quotaProcessors: 24, quotaMemory: 192, quotaDisks: 3, quotaAddresses: 1, quotaBalancers: 1})
	c.answers[listAddresses] = object{"publicips": []object{{"id": "left", "public_ip_address": "203.0.113.24", "status": "DOWN", "bandwidth_name": "catalyst-one-example-test-aaaaaaaa-ra-nat-preflight-1"}}}
	if went, _, err := askTenant(t, c, spec, held); err != nil || !went {
		t.Errorf("the rest fits: %v, went on %v; want the creation to go on", err, went)
	}
	// Another deployment's address is not this one's.
	c.answers[listAddresses] = object{"publicips": []object{{"id": "left", "public_ip_address": "203.0.113.24", "status": "DOWN", "bandwidth_name": "catalyst-one-example-test-bbbbbbbb-ra-nat-preflight-1"}}}
	went, _, err := askTenant(t, c, spec, held)
	refusedWith(t, went, err, []string{"public addresses: 2 needed, 1 free"}, []string{"machines:"})

	// With everything in the state there is nothing to order and nothing to read.
	for _, a := range []string{`worker["ra-1"]`, `worker["ra-2"]`, `edge["ra-0"]`} {
		held["huaweicloud_compute_instance."+a] = true
	}
	held[`huaweicloud_vpc_eip.nat["ra"]`], held["huaweicloud_vpc_eip.elb_console[0]"], held["huaweicloud_elb_loadbalancer.console[0]"] = true, true, true
	empty := &tenantCloud{}
	if went, _, err := askTenant(t, empty, spec, held); err != nil || !went || len(empty.asked) != 0 {
		t.Errorf("all held: %v, went on %v, asked %q; want no call", err, went, empty.asked)
	}
}

// A console that shares the balancer of its region needs none of its own.
func TestInstallationQuota_ASharedConsole(t *testing.T) {
	spec := quotaSpec(2)
	spec.SharedConsole = true
	limits := with(with(twoRegions, quotaAddresses, 6), quotaBalancers, 2)
	if went, _, err := askTenant(t, freeTenant(limits), spec, nil); err != nil || !went {
		t.Errorf("shared: %v; want the creation to go on", err)
	}
}

// A machine type the document does not size is sized by the cloud's list, and
// named when that does not hold it either. An empty size takes the document's
// default.
func TestInstallationQuota_TheSizeOfAMachineType(t *testing.T) {
	spec := quotaSpec(2)
	for i := range spec.Regions {
		spec.Regions[i].ControlPlaneSize, spec.Regions[i].WorkerSize, spec.Regions[i].WorkerCount = "", "example.huge", 0
	}
	c := freeTenant(with(with(twoRegions, quotaProcessors, 10000), quotaMemory, 10000))
	went, _, err := askTenant(t, c, spec, nil)
	refusedWith(t, went, err, []string{`the machine type "example.huge"`}, []string{"Short:"})
	c.answers[callFlavors] = object{"flavors": []object{{"name": "example.huge", "vcpus": "100", "ram": 1024 * 1024}}}
	went, _, err = askTenant(t, c, spec, nil)
	refusedWith(t, went, err, []string{"GiB of memory: 10304 needed, 10000 free"}, []string{"processors", "Not read"})
}

// What the check counts per region is what the module builds.
func TestNeedsMatchTheModule(t *testing.T) {
	dir := filepath.Dir(moduleMainTF)
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no module in %s: %v", dir, err)
	}
	text := map[string]string{}
	var all strings.Builder
	for _, f := range files {
		raw, err := os.ReadFile(f) // #nosec G304 -- the module of this repository
		if err != nil {
			t.Fatal(err)
		}
		text[filepath.Base(f)] = string(raw)
		all.Write(raw)
	}
	_, pool, _ := strings.Cut(text["variables.tf"], `variable "edge_pool" {`)
	if m := regexp.MustCompile(`default = \{[^}]*count = (\d+)`).FindStringSubmatch(pool); m == nil || m[1] != strconv.Itoa(edgeMachines) {
		t.Errorf("the default of edge_pool.count is %v, the check counts %d", m, edgeMachines)
	}
	// Every kind of object the six numbers count. The managed cluster is built
	// for no installation the engine orders.
	got := map[string][]string{}
	for name, body := range text {
		if name == "managed_cluster.tf" {
			continue
		}
		for _, m := range regexp.MustCompile(`(?m)^resource "(huaweicloud_(?:compute_instance|vpc_eip|elb_loadbalancer|evs_volume))" "([a-z_]+)"`).FindAllStringSubmatch(body, -1) {
			got[m[1]] = append(got[m[1]], m[2])
		}
	}
	want := map[string][]string{
		"huaweicloud_compute_instance": {"control_plane", "worker", "edge"},
		"huaweicloud_vpc_eip":          {"cp", "nat", "elb_primary", "elb_console"},
		"huaweicloud_elb_loadbalancer": {"primary", "console"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the module builds %v, the check counts %v", got, want)
	}
	if n := strings.Count(text["main.tf"], `dynamic "data_disks"`) + strings.Count(text["main.tf"], "\n  data_disks {"); n != sealDisks {
		t.Errorf("the module gives its machines %d data disks, the check counts %d", n, sealDisks)
	}
}
