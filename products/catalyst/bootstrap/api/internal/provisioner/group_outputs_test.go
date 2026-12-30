package provisioner

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// registryEntry is one region entry of a network registry, as a module
// publishes it; mesh adds a mesh endpoint of one address.
func registryEntry(code string, id int, nodeCIDR, podCIDR, serviceCIDR string, mesh bool) map[string]any {
	e := map[string]any{
		"code":        code,
		"clusterID":   id,
		"clusterName": "cluster-" + code,
		"nodeCIDR":    nodeCIDR,
		"podCIDR":     podCIDR,
		"serviceCIDR": serviceCIDR,
	}
	if mesh {
		e["meshEndpoint"] = map[string]any{"ips": []any{"203.0.113." + strconv.Itoa(id)}, "port": 2379}
	}
	return e
}

// registryJSON is a network registry document: the pod supernet, the mtu and
// the region entries.
func registryJSON(t *testing.T, mtu int, entries ...map[string]any) string {
	t.Helper()
	regions := make([]any, 0, len(entries))
	for _, e := range entries {
		regions = append(regions, e)
	}
	out, err := json.Marshal(map[string]any{
		"podSupernet": "10.128.0.0/9",
		"mtu":         mtu,
		"regions":     regions,
	})
	if err != nil {
		t.Fatalf("encode registry: %v", err)
	}
	return string(out)
}

// packEntry is the network registry entry a pack publishes for its region of
// a two-cloud pair, read from infra/providers/_shared/testdata: the Huawei
// pack's region at position 0 (huawei-entry.json) or the AWS pack's region at
// position 1 (aws-entry.json). Each pack's tests/cross-feed.tftest.hcl
// compares its own output network_registry with its file and plans with the
// other pack's file as its peer, so the engine's merge here reads what the
// packs publish, never a hand copy of it: a field a pack drops or renames
// fails the packs' tests and this one together.
func packEntry(t *testing.T, file string) map[string]any {
	t.Helper()
	var raw []byte
	var err error
	switch file {
	case "huawei-entry.json":
		raw, err = os.ReadFile("../../../../../../infra/providers/_shared/testdata/huawei-entry.json")
	case "aws-entry.json":
		raw, err = os.ReadFile("../../../../../../infra/providers/_shared/testdata/aws-entry.json")
	default:
		t.Fatalf("no pack publishes the entry %s", file)
	}
	if err != nil {
		t.Fatalf("read the published entry: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var entry map[string]any
	if err := dec.Decode(&entry); err != nil {
		t.Fatalf("decode the published entry %s: %v", file, err)
	}
	return entry
}

// publishedRegistry is the network registry document a pack of the pair
// publishes around its one entry: the pod supernet both packs publish,
// 10.42.0.0/15, and the pack's mtu (Huawei 1420, AWS 1500).
func publishedRegistry(t *testing.T, mtu int, entry map[string]any) string {
	t.Helper()
	out, err := json.Marshal(map[string]any{
		"podSupernet": "10.42.0.0/15",
		"mtu":         mtu,
		"regions":     []any{entry},
	})
	if err != nil {
		t.Fatalf("encode registry: %v", err)
	}
	return string(out)
}

// twoGroupOutputs is the deployment of a two-cloud pair: group 0 the Huawei
// pack with region region-a, group 1 the AWS pack with region region-b, each
// with its outputs and the registry entry its pack publishes (packEntry).
func twoGroupOutputs(t *testing.T) ([]Request, []*tofuOutputs) {
	t.Helper()
	subs := []Request{
		{Provider: "first-cloud", Regions: []RegionSpec{{Code: "region-a", CloudRegion: "cloud-region-1"}}},
		{Provider: "second-cloud", Regions: []RegionSpec{{Code: "region-b", CloudRegion: "cloud-region-1"}}},
	}
	outs := []*tofuOutputs{
		{
			ControlPlaneIP:           "192.0.2.10",
			LoadBalancerIP:           "192.0.2.20",
			ConsoleLoadBalancerIP:    "192.0.2.30",
			ControlPlaneIPsPerRegion: map[string]string{"region-a": "192.0.2.10"},
			EdgeAddresses:            map[string]string{"region-a": "192.0.2.20"},
			NetworkRegistry:          publishedRegistry(t, 1420, packEntry(t, "huawei-entry.json")),
		},
		{
			ControlPlaneIP:           "198.51.100.40",
			LoadBalancerIP:           "198.51.100.50",
			ConsoleLoadBalancerIP:    "198.51.100.60",
			ControlPlaneIPsPerRegion: map[string]string{"region-b": "198.51.100.40"},
			EdgeAddresses:            map[string]string{"region-b": "198.51.100.50"},
			NetworkRegistry:          publishedRegistry(t, 1500, packEntry(t, "aws-entry.json")),
		},
	}
	return subs, outs
}

func TestMergeGroupOutputs_FirstGroupIsThePrimaryAndRegionsAreJoined(t *testing.T) {
	subs, outs := twoGroupOutputs(t)
	merged, err := mergeGroupOutputs(subs, outs)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged.ControlPlaneIP != "192.0.2.10" || merged.LoadBalancerIP != "192.0.2.20" || merged.ConsoleLoadBalancerIP != "192.0.2.30" {
		t.Fatalf("primary addresses = %q %q %q, want the first group's 192.0.2.10 192.0.2.20 192.0.2.30",
			merged.ControlPlaneIP, merged.LoadBalancerIP, merged.ConsoleLoadBalancerIP)
	}
	if got := merged.ControlPlaneIPsPerRegion; len(got) != 2 || got["region-a"] != "192.0.2.10" || got["region-b"] != "198.51.100.40" {
		t.Fatalf("control-plane addresses per region = %v, want region-a=192.0.2.10 region-b=198.51.100.40", got)
	}
	if got := merged.EdgeAddresses; len(got) != 2 || got["region-a"] != "192.0.2.20" || got["region-b"] != "198.51.100.50" {
		t.Fatalf("edge addresses = %v, want region-a=192.0.2.20 region-b=198.51.100.50", got)
	}
	doc, err := decodeRegistry(merged.NetworkRegistry)
	if err != nil {
		t.Fatalf("merged registry: %v", err)
	}
	if mtu := doc["mtu"]; mtu != json.Number("1420") {
		t.Fatalf("merged mtu = %v, want the smallest, 1420", mtu)
	}
	if s := doc["podSupernet"]; s != "10.42.0.0/15" {
		t.Fatalf("merged podSupernet = %v, want the first group's 10.42.0.0/15", s)
	}
	regions, err := registryRegions(doc)
	if err != nil {
		t.Fatalf("merged regions: %v", err)
	}
	var codes []string
	for _, r := range regions {
		codes = append(codes, r.(map[string]any)["code"].(string))
	}
	if strings.Join(codes, ",") != "region-a,region-b" {
		t.Fatalf("merged regions = %v, want region-a then region-b", codes)
	}
	// The value of peer_registry_json each pack is then given is the other
	// pack's entry as published: the file that pack's cross-feed test plans
	// with as its peer.
	for i, file := range []string{"huawei-entry.json", "aws-entry.json"} {
		peers, err := peerRegistry([]any{regions[i]})
		if err != nil {
			t.Fatalf("peer registry of %s: %v", file, err)
		}
		want, err := json.Marshal([]any{packEntry(t, file)})
		if err != nil {
			t.Fatalf("encode %s: %v", file, err)
		}
		if peers != string(want) {
			t.Fatalf("peer registry made of %s = %s, want the entry as published, %s", file, peers, want)
		}
	}
}

// mergeReadOutputs is the names of the outputs of a group's module that the
// merge of the groups' outputs reads: each field of tofuOutputs which, left
// empty in one group of twoGroupOutputs, changes the merged result or makes the
// merge refuse, named by its output (its json key). It is found by running
// mergeGroupOutputs, never listed by hand, so a field the merge starts to read
// is required of every pack from that day on. The fixture must set every field
// in every group: a read of a field it leaves empty would go unseen.
func mergeReadOutputs(t *testing.T) []string {
	t.Helper()
	subs, outs := twoGroupOutputs(t)
	typ := reflect.TypeOf(tofuOutputs{})
	for g, o := range outs {
		v := reflect.ValueOf(o).Elem()
		for f := 0; f < typ.NumField(); f++ {
			if v.Field(f).IsZero() {
				t.Fatalf("twoGroupOutputs leaves %s of group %d empty: a read of it by the merge would go unseen", typ.Field(f).Name, g)
			}
		}
	}
	want, err := mergeGroupOutputs(subs, outs)
	if err != nil {
		t.Fatalf("merge of the whole fixture: %v", err)
	}
	var read []string
	for f := 0; f < typ.NumField(); f++ {
		for g := range outs {
			subs, outs := twoGroupOutputs(t)
			field := reflect.ValueOf(outs[g]).Elem().Field(f)
			field.Set(reflect.Zero(field.Type()))
			got, err := mergeGroupOutputs(subs, outs)
			if err != nil || !reflect.DeepEqual(got, want) {
				name, _, _ := strings.Cut(typ.Field(f).Tag.Get("json"), ",")
				read = append(read, name)
				break
			}
		}
	}
	return read
}

// packOutputNames is the set of the names of the outputs the *.tf files of the
// pack in dir declare, read from the parsed HCL (parseBody), the way the engine
// reads a pack (packDeclaresSiteTunnel), never from the text.
func packOutputNames(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s: no *.tf file (%v)", dir, err)
	}
	names := map[string]bool{}
	for _, f := range files {
		src, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		body, err := parseBody(src, f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, b := range body.Blocks {
			if b.Type == "output" && len(b.Labels) == 1 {
				names[b.Labels[0]] = true
			}
		}
	}
	return names
}

// TestMergeGroupOutputs_EveryPackOfAGroupOutputsWhatTheMergeReads — the
// fixture of the two-group tests (twoGroupOutputs) gives each group every
// output by hand, so on its own it cannot see a pack that omits one. This test
// ties the fixture to the packs: every pack the engine accepts as one group of
// a deployment of more than one provider (its registry declares the site
// tunnel, refuseIncompleteGroups) declares an output of each name the merge
// reads (mergeReadOutputs); any of them may be the first group. A pack that
// omits one merges into outputs that lack its regions, and the parent finds
// that only at the end of the create: for edge_addresses, the zone of the
// Sovereign is never delegated (DelegationNameServers refuses the region, the
// create logs a warning). A pack the engine refuses as a group never reaches
// the merge.
func TestMergeGroupOutputs_EveryPackOfAGroupOutputsWhatTheMergeReads(t *testing.T) {
	read := mergeReadOutputs(t)
	if len(read) == 0 {
		t.Fatal("the merge reads no output of a group: the check compares nothing")
	}
	t.Logf("outputs the merge reads of a group: %v", read)
	modulePathIn(t, ProvidersDir)
	entries, err := os.ReadDir(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	var groupable []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		declared, err := packDeclaresSiteTunnel(e.Name())
		if err != nil {
			t.Fatalf("the pack of %q: %v", e.Name(), err)
		}
		if !declared {
			continue
		}
		groupable = append(groupable, e.Name())
		outputs := packOutputNames(t, packDir(e.Name()))
		for _, name := range read {
			if !outputs[name] {
				t.Errorf("the pack of %q declares no output %q, which the merge of the groups' outputs reads (mergeGroupOutputs): a deployment of two providers with this pack as one group merges outputs that lack its regions", e.Name(), name)
			}
		}
	}
	if len(groupable) < 2 {
		t.Fatalf("packs the engine accepts as one group of a deployment of two providers = %v, want at least two: the check compares no pair", groupable)
	}
}

func TestMergeGroupOutputs_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs)
		want   string
	}{
		{
			name: "a region published by both groups",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				subs[1].Regions = append(subs[1].Regions, RegionSpec{Code: "region-a", CloudRegion: "cloud-region-1"})
				outs[1].ControlPlaneIPsPerRegion["region-a"] = "198.51.100.41"
				return subs, outs
			},
			want: `region "region-a" is published by two provider groups`,
		},
		{
			name: "an edge address published by both groups",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				outs[1].EdgeAddresses["region-a"] = "198.51.100.51"
				return subs, outs
			},
			want: "edge addresses of provider group 1 (second-cloud, regions [region-b])",
		},
		{
			name: "a group without a network registry",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				outs[1].NetworkRegistry = "  "
				return subs, outs
			},
			want: "provider group 1 (second-cloud, regions [region-b]) published no network registry",
		},
		{
			name: "a registry that is not a document",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				outs[0].NetworkRegistry = "[1,2]"
				return subs, outs
			},
			want: "network registry is not a JSON document",
		},
		{
			name: "a group without outputs",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				outs[1] = nil
				return subs, outs
			},
			want: "provider group 1 (second-cloud, regions [region-b]) published no outputs",
		},
		{
			name: "fewer outputs than groups",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				return subs, outs[:1]
			},
			want: "1 sets of outputs for 2 provider groups",
		},
		{
			name: "two groups whose ranges collide",
			change: func(t *testing.T, subs []Request, outs []*tofuOutputs) ([]Request, []*tofuOutputs) {
				second := packEntry(t, "aws-entry.json")
				second["nodeCIDR"] = "10.191.1.0/24"
				outs[1].NetworkRegistry = publishedRegistry(t, 1500, second)
				return subs, outs
			},
			want: `nodeCIDR 10.191.1.0/24 of region "region-a" overlaps nodeCIDR 10.191.1.0/24 of region "region-b"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subs, outs := twoGroupOutputs(t)
			subs, outs = tc.change(t, subs, outs)
			merged, err := mergeGroupOutputs(subs, outs)
			if err == nil {
				t.Fatalf("merge accepted it: %+v", merged)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("merge error = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestCheckMergedRegistry(t *testing.T) {
	a := func() map[string]any {
		return registryEntry("ra1", 1, "10.0.0.0/16", "10.128.0.0/16", "10.96.0.0/16", true)
	}
	b := func() map[string]any {
		return registryEntry("rb1", 2, "10.1.0.0/16", "10.129.0.0/16", "10.97.0.0/16", true)
	}
	cases := []struct {
		name    string
		entries func() []map[string]any
		want    string
	}{
		{name: "two clean regions", entries: func() []map[string]any { return []map[string]any{a(), b()} }},
		{
			name: "one region without a mesh endpoint",
			entries: func() []map[string]any {
				one := a()
				delete(one, "meshEndpoint")
				return []map[string]any{one}
			},
		},
		{
			name: "a cluster ID twice",
			entries: func() []map[string]any {
				second := b()
				second["clusterID"] = 1
				return []map[string]any{a(), second}
			},
			want: `cluster ID 1 is held by regions "ra1" and "rb1"`,
		},
		{
			name: "a cluster name twice",
			entries: func() []map[string]any {
				second := b()
				second["clusterName"] = "cluster-ra1"
				return []map[string]any{a(), second}
			},
			want: `cluster name "cluster-ra1" is held by regions "ra1" and "rb1"`,
		},
		{
			name: "two overlapping service ranges",
			entries: func() []map[string]any {
				second := b()
				second["serviceCIDR"] = "10.96.128.0/17"
				return []map[string]any{a(), second}
			},
			want: `serviceCIDR 10.96.0.0/16 of region "ra1" overlaps serviceCIDR 10.96.128.0/17 of region "rb1"`,
		},
		{
			name: "a pod range outside the supernet",
			entries: func() []map[string]any {
				second := b()
				second["podCIDR"] = "10.64.0.0/16"
				return []map[string]any{a(), second}
			},
			want: `podCIDR 10.64.0.0/16 of region "rb1" is outside podSupernet 10.128.0.0/9`,
		},
		{
			name: "a node range inside the supernet",
			entries: func() []map[string]any {
				second := b()
				second["nodeCIDR"] = "10.200.0.0/16"
				return []map[string]any{a(), second}
			},
			want: `nodeCIDR 10.200.0.0/16 of region "rb1" is inside podSupernet 10.128.0.0/9`,
		},
		{
			name: "a range that is not a range",
			entries: func() []map[string]any {
				second := b()
				second["nodeCIDR"] = "10.1.0.0"
				return []map[string]any{a(), second}
			},
			want: `region "rb1": nodeCIDR "10.1.0.0" is not a range`,
		},
		{
			name: "two regions, one without a mesh endpoint",
			entries: func() []map[string]any {
				second := b()
				delete(second, "meshEndpoint")
				return []map[string]any{a(), second}
			},
			want: `region "rb1" has no mesh endpoint, and the Sovereign has 2 regions`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := decodeRegistry(registryJSON(t, 1450, tc.entries()...))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			err = checkMergedRegistry(doc)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("a clean registry was refused: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("the registry was accepted, want a refusal naming %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestPeerRegistry_EachPublishedAddressIsOneAddress(t *testing.T) {
	if got, err := peerRegistry(nil); err != nil || got != "" {
		t.Fatalf("no peers = %q, %v; want the variable's default \"\"", got, err)
	}
	entry := map[string]any{
		"code":            "rb1",
		"edgeAddress":     "198.51.100.50/32",
		"egressAddresses": []any{"198.51.100.70/32", "198.51.100.71"},
		"meshEndpoint":    map[string]any{"ips": []any{"198.51.100.40/32"}, "port": json.Number("2379")},
	}
	got, err := peerRegistry([]any{entry})
	if err != nil {
		t.Fatalf("peer registry: %v", err)
	}
	want := `[{"code":"rb1","edgeAddress":"198.51.100.50","egressAddresses":["198.51.100.70","198.51.100.71"],"meshEndpoint":{"ips":["198.51.100.40"],"port":2379}}]`
	if got != want {
		t.Fatalf("peer registry =\n%s\nwant\n%s", got, want)
	}
	if entry["edgeAddress"] != "198.51.100.50/32" {
		t.Fatalf("the region entry given was changed: edgeAddress = %v", entry["edgeAddress"])
	}
	if ips := entry["meshEndpoint"].(map[string]any)["ips"].([]any); ips[0] != "198.51.100.40/32" {
		t.Fatalf("the mesh endpoint given was changed: ips = %v", ips)
	}

	refusals := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{
			name:  "an edge range",
			entry: map[string]any{"code": "rb1", "edgeAddress": "198.51.100.0/24"},
			want:  `peer registry: region "rb1": edgeAddress: "198.51.100.0/24" is a range, not one address`,
		},
		{
			name:  "an egress range",
			entry: map[string]any{"code": "rb1", "egressAddresses": []any{"198.51.100.70", "198.51.100.64/26"}},
			want:  `egressAddresses: "198.51.100.64/26" is a range, not one address`,
		},
		{
			name:  "a mesh range",
			entry: map[string]any{"code": "rb1", "meshEndpoint": map[string]any{"ips": []any{"198.51.100.0/31"}}},
			want:  `meshEndpoint.ips: "198.51.100.0/31" is a range, not one address`,
		},
		{
			name:  "an empty egress address",
			entry: map[string]any{"code": "rb1", "egressAddresses": []any{" "}},
			want:  "egressAddresses: holds  , not an address",
		},
		{
			name:  "a mesh endpoint that is not an object",
			entry: map[string]any{"code": "rb1", "meshEndpoint": "198.51.100.40"},
			want:  "meshEndpoint is not an object",
		},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			got, err := peerRegistry([]any{tc.entry})
			if err == nil {
				t.Fatalf("peer registry accepted it: %s", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestSingleAddress(t *testing.T) {
	cases := []struct {
		in, want, err string
	}{
		{in: "", want: ""},
		{in: " 192.0.2.1 ", want: "192.0.2.1"},
		{in: "192.0.2.1/32", want: "192.0.2.1"},
		{in: "2001:db8::1/128", err: `"2001:db8::1/128" is not an IPv4 address`},
		{in: "2001:db8::1", err: `"2001:db8::1" is not an IPv4 address`},
		{in: "::ffff:192.0.2.1", err: `"::ffff:192.0.2.1" is not an IPv4 address`},
		{in: "192.0.2.0/24", err: `"192.0.2.0/24" is a range, not one address`},
		{in: "2001:db8::/64", err: `"2001:db8::/64" is a range, not one address`},
		{in: "192.0.2.1/33", err: `"192.0.2.1/33" is not an address`},
		{in: "edge.example", err: `"edge.example" is not an address`},
	}
	for _, tc := range cases {
		got, err := singleAddress(tc.in)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("singleAddress(%q) = %q, %v; want the refusal %s", tc.in, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("singleAddress(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestRefuseReplacingPlan(t *testing.T) {
	plan := func(actions ...string) string {
		return `{"format_version":"1.2","resource_changes":[` +
			`{"address":"network.kept","change":{"actions":["no-op"]}},` +
			`{"address":"rule.peer","change":{"actions":["` + strings.Join(actions, `","`) + `"]}}]}`
	}
	cases := []struct {
		name, plan, want string
	}{
		{name: "a rule created", plan: plan("create")},
		{name: "a rule updated in place", plan: plan("update")},
		{name: "nothing to change", plan: `{"format_version":"1.2"}`},
		{name: "a rule deleted", plan: plan("delete"), want: "deletes or replaces [rule.peer]; refused, nothing was applied"},
		{name: "a rule replaced, delete first", plan: plan("delete", "create"), want: "deletes or replaces [rule.peer]"},
		{name: "a rule replaced, create first", plan: plan("create", "delete"), want: "deletes or replaces [rule.peer]"},
		{name: "a document without a format version", plan: `{"resource_changes":[]}`, want: "cannot be read, so it is not applied"},
		{name: "not a document", plan: `plan: 1 to add`, want: "cannot be read, so it is not applied"},
		{name: "nothing at all", plan: ``, want: "cannot be read, so it is not applied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseReplacingPlan([]byte(tc.plan))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("a plan that deletes nothing was refused: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("the plan was accepted, want a refusal naming %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}
