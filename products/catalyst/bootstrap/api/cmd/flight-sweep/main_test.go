package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// plain is a provider without a leftover lister; lister has one.
type plain struct{ providers.CloudProvider }

type lister struct {
	plain
	rep *providers.LeftoverReport
	err error
}

func (l lister) ListLeftovers(context.Context, providers.LeftoverSpec) (*providers.LeftoverReport, error) {
	return l.rep, l.err
}

func doc(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunExitCodes(t *testing.T) {
	good := `{"provider":"x","sovereign_fqdn":"t1.omani.works","deployment_id":"0123abcd","secret":"s"}`
	clean := &providers.LeftoverReport{NamePrefix: "p", Kinds: []providers.LeftoverKind{{Kind: "servers", Used: 1, Leftovers: []string{}}}}
	left := &providers.LeftoverReport{NamePrefix: "p", Kinds: []providers.LeftoverKind{{Kind: "servers", Used: 1, Leftovers: []string{"p-a"}}}}
	with := func(p providers.CloudProvider) func(string) (providers.CloudProvider, error) {
		return func(string) (providers.CloudProvider, error) { return p, nil }
	}
	dnsGone := func(context.Context, string) (*dnsKind, error) {
		return &dnsKind{Kind: "dns_records", Asked: 3, Leftovers: []string{}}, nil
	}
	dnsLeft := func(context.Context, string) (*dnsKind, error) {
		return &dnsKind{Kind: "dns_records", Asked: 3, Leftovers: []string{"console.t1.omani.works"}}, nil
	}
	dnsFailed := func(context.Context, string) (*dnsKind, error) { return nil, errors.New("no reply") }
	cases := []struct {
		name string
		args []string
		get  func(string) (providers.CloudProvider, error)
		dns  func(context.Context, string) (*dnsKind, error)
		want int
	}{
		{"no flag", nil, with(lister{rep: clean}), dnsGone, 2},
		{"a document that is not there", []string{"-vars", "/nonexistent/doc.json"}, with(lister{rep: clean}), dnsGone, 2},
		{"a document that is not JSON", []string{"-vars", doc(t, "x")}, with(lister{rep: clean}), dnsGone, 2},
		{"a document without deployment_id", []string{"-vars", doc(t, `{"provider":"x","sovereign_fqdn":"f"}`)}, with(lister{rep: clean}), dnsGone, 2},
		{"an unknown provider", []string{"-vars", doc(t, good)}, func(string) (providers.CloudProvider, error) { return nil, errors.New("unknown") }, dnsGone, 3},
		{"a provider without a lister", []string{"-vars", doc(t, good)}, with(plain{}), dnsGone, 3},
		{"a listing that failed", []string{"-vars", doc(t, good)}, with(lister{err: errors.New("status 500")}), dnsGone, 3},
		{"a DNS name that could not be asked", []string{"-vars", doc(t, good)}, with(lister{rep: clean}), dnsFailed, 3},
		{"leftovers", []string{"-vars", doc(t, good)}, with(lister{rep: left}), dnsGone, 1},
		{"a DNS name that still answers", []string{"-vars", doc(t, good)}, with(lister{rep: clean}), dnsLeft, 1},
		{"a clean account", []string{"-vars", doc(t, good)}, with(lister{rep: clean}), dnsGone, 0},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		if got := run(c.args, &out, &errb, c.get, c.dns); got != c.want {
			t.Errorf("%s: exit %d, want %d (stderr %q)", c.name, got, c.want, errb.String())
		}
		var rep struct {
			Clouds []struct {
				LeftoverCount *int
				Kinds         []map[string]any
			}
			DNS struct{ Leftovers []string } `json:"dns_records"`
		}
		if c.want < 2 && (json.Unmarshal(out.Bytes(), &rep) != nil || len(rep.Clouds) != 1 || rep.Clouds[0].LeftoverCount == nil ||
			*rep.Clouds[0].LeftoverCount+len(rep.DNS.Leftovers) != c.want || len(rep.Clouds[0].Kinds) != 1) {
			t.Errorf("%s: stdout %q is not a report of one cloud with %d leftovers in all", c.name, out.String(), c.want)
		}
		if c.want >= 2 && out.Len() != 0 {
			t.Errorf("%s: exit %d printed a report: %q", c.name, c.want, out.String())
		}
	}
}

// TestTheKeysComeFromTheEnvironment: a document without a key gets it from
// TF_VAR_<name>; a value of the document wins, and what names the deployment is
// never taken from the environment.
func TestTheKeysComeFromTheEnvironment(t *testing.T) {
	t.Setenv("TF_VAR_huawei_access_key", "from-the-environment")
	t.Setenv("TF_VAR_huawei_region", "other")
	t.Setenv("TF_VAR_deployment_id", "another")
	d, err := readDocument(doc(t, `{"provider":"x","sovereign_fqdn":"t1.omani.works","deployment_id":"0123abcd","huawei_region":"r1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if raw := d.spec.Creds.Raw; raw["huawei_access_key"] != "from-the-environment" || raw["huawei_region"] != "r1" || d.spec.DeploymentID != "0123abcd" {
		t.Errorf("the sweep asks with %v for %s", raw, d.spec.DeploymentID)
	}
	if _, err := readDocument(doc(t, `{"provider":"x","sovereign_fqdn":"t1.omani.works"}`)); err == nil {
		t.Error("a document without deployment_id was completed from the environment")
	}
}

// The registry the command uses holds an adapter with a leftover lister.
func TestTheRegisteredAdapterHasALister(t *testing.T) {
	p, err := providers.Get("huawei")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(providers.LeftoverLister); !ok {
		t.Fatal("the adapter registered as huawei does not implement providers.LeftoverLister")
	}
}

// cloudsOf answers for the named providers and refuses every other name.
func cloudsOf(m map[string]providers.CloudProvider) func(string) (providers.CloudProvider, error) {
	return func(name string) (providers.CloudProvider, error) {
		if p, ok := m[name]; ok {
			return p, nil
		}
		return nil, errors.New("unknown provider " + name)
	}
}

// varsOf writes one variables document per provider and returns the arguments.
func varsOf(t *testing.T, provs ...string) []string {
	t.Helper()
	var args []string
	for _, p := range provs {
		args = append(args, "-vars", doc(t, `{"provider":"`+p+`","sovereign_fqdn":"t1.omani.works","deployment_id":"0123abcd","regions":[{"cloud_region":"r-`+p+`"}]}`))
	}
	return args
}

func rep(left ...string) *providers.LeftoverReport {
	return &providers.LeftoverReport{NamePrefix: "p", Kinds: []providers.LeftoverKind{{Kind: "servers", Used: 4, Leftovers: append([]string{}, left...)}}}
}

func noDNS(context.Context, string) (*dnsKind, error) {
	return &dnsKind{Kind: "dns_records", Asked: 3, Leftovers: []string{}}, nil
}

// regional is a cloud that must be told the region of its own document.
type regional struct {
	lister
	region string
}

func (r regional) ListLeftovers(ctx context.Context, s providers.LeftoverSpec) (*providers.LeftoverReport, error) {
	if s.CloudRegion != r.region {
		return nil, errors.New("asked for the region " + s.CloudRegion)
	}
	return r.lister.ListLeftovers(ctx, s)
}

func TestRunJudgesEachCloud(t *testing.T) {
	clean, left, broken := lister{rep: rep()}, lister{rep: rep("p-b1", "p-b2")}, lister{err: errors.New("list volumes: refused")}
	other := doc(t, `{"provider":"b","sovereign_fqdn":"t2.omani.works","deployment_id":"0123abcd"}`)
	cases := []struct {
		name   string
		args   []string
		a, b   providers.CloudProvider
		want   int
		stderr string
	}{
		{"both clean", varsOf(t, "a", "b"), clean, clean, 0, ""},
		{"a leftover in the second cloud", varsOf(t, "a", "b"), clean, left, 1, ""},
		{"a leftover in the first cloud, the second not read", varsOf(t, "a", "b"), left, broken, 3, "not measured: b: list volumes: refused"},
		{"the first cloud not read", varsOf(t, "a", "b"), broken, clean, 3, "not measured: a: list volumes: refused"},
		{"a second cloud whose adapter cannot list", varsOf(t, "a", "b"), clean, plain{}, 3, `provider "b" has no leftover lister`},
		{"a second cloud that is not registered", varsOf(t, "a", "c"), clean, clean, 3, "unknown provider c"},
		{"two documents of one cloud", varsOf(t, "a", "a"), clean, clean, 2, "two documents are of the cloud a"},
		{"two Sovereigns", append(varsOf(t, "a"), "-vars", other), clean, clean, 2, "is of another deployment"},
		{"each document names its own region", varsOf(t, "a", "b"), regional{clean, "r-a"}, regional{clean, "r-b"}, 0, ""},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		got := run(c.args, &out, &errb, cloudsOf(map[string]providers.CloudProvider{"a": c.a, "b": c.b}), noDNS)
		if got != c.want || !strings.Contains(errb.String(), c.stderr) {
			t.Errorf("%s: exit %d, want %d; stderr %q, want %q in it", c.name, got, c.want, errb.String(), c.stderr)
		}
		if c.want >= 2 {
			if out.Len() != 0 {
				t.Errorf("%s: printed a report: %q", c.name, out.String())
			}
			continue
		}
		var r report
		if err := json.Unmarshal(out.Bytes(), &r); err != nil || len(r.Clouds) != 2 || r.Clouds[0].Provider != "a" || r.Clouds[1].Provider != "b" {
			t.Fatalf("%s: %q is not one report per cloud in the order of the documents (%v)", c.name, out.String(), err)
		}
		if *r.Clouds[0].LeftoverCount != 0 || *r.Clouds[1].LeftoverCount != 2*c.want {
			t.Errorf("%s: leftovers %d and %d", c.name, *r.Clouds[0].LeftoverCount, *r.Clouds[1].LeftoverCount)
		}
		var top map[string]json.RawMessage
		if _ = json.Unmarshal(out.Bytes(), &top); len(top) != 2 {
			t.Errorf("%s: the report holds more than clouds and dns_records: %q", c.name, out.String())
		}
	}
}

// recordOf writes the document of one cloud whose record of the deployment
// counts and names regions as given.
func recordOf(t *testing.T, provider, record string) string {
	t.Helper()
	return doc(t, `{"provider":"`+provider+`","sovereign_fqdn":"t1.omani.works","deployment_id":"0123abcd","regions":[{"cloud_region":"r"}],`+record+`}`)
}

// The record of a deployment names every cloud it ran in: a cloud of the record
// that no document was given for is named, and nothing is listed.
func TestRunNamesACloudOfTheRecordThatWasNotAsked(t *testing.T) {
	two := `"region_count_total":2,"regions_total_json":"[{\"provider\":\"a\"},{\"provider\":\"b\"}]"`
	three := `"region_count_total":3,"regions_total_json":"[{\"provider\":\"a\"},{\"provider\":\"b\"},{\"provider\":\"c\"}]"`
	a, b := recordOf(t, "a", two), recordOf(t, "b", two)
	for _, c := range []struct {
		name   string
		docs   []string
		want   int
		stderr string
	}{
		{"both clouds of the record", []string{a, b}, 0, ""},
		{"the first cloud alone", []string{a}, 3, "not measured: the cloud b was not asked"},
		{"the second cloud alone", []string{b}, 3, "not measured: the cloud a was not asked"},
		{"two of three clouds", []string{recordOf(t, "a", three), recordOf(t, "b", three)}, 3, "not measured: the cloud c was not asked"},
		{"only the second document has the record", []string{recordOf(t, "a", `"x":1`), recordOf(t, "b", three)}, 3, "the cloud c was not asked"},
		{"one cloud with an empty record", []string{recordOf(t, "a", `"region_count_total":0,"regions_total_json":""`)}, 0, ""},
		{"more regions counted than described", []string{recordOf(t, "a", `"region_count_total":2`)}, 3, "counts 2 regions and names the cloud of 1"},
		{"more regions counted than named", []string{recordOf(t, "a", `"region_count_total":2,"regions_total_json":"[{\"provider\":\"a\"}]"`)}, 3, "counts 2 regions and names the cloud of 1"},
		{"a region without a cloud", []string{recordOf(t, "a", `"regions_total_json":"[{\"provider\":\"a\"},{}]"`)}, 3, "counts 2 regions and names the cloud of 1"},
		{"regions that are no list", []string{recordOf(t, "a", `"regions_total_json":"{"`)}, 2, "regions_total_json"},
		{"regions that are no text", []string{recordOf(t, "a", `"regions_total_json":[]`)}, 2, "regions_total_json"},
		{"a count that is no number", []string{recordOf(t, "a", `"region_count_total":"2"`)}, 2, "region_count_total"},
	} {
		var args []string
		for _, d := range c.docs {
			args = append(args, "-vars", d)
		}
		clean := lister{rep: rep()}
		var out, errb bytes.Buffer
		got := run(args, &out, &errb, cloudsOf(map[string]providers.CloudProvider{"a": clean, "b": clean, "c": clean}), noDNS)
		if got != c.want || !strings.Contains(errb.String(), c.stderr) || (out.Len() != 0) != (c.want == 0) {
			t.Errorf("%s: exit %d, want %d; stderr %q, want %q in it; stdout %q", c.name, got, c.want, errb.String(), c.stderr, out.String())
		}
	}
}

func TestRunCountsDNSOnce(t *testing.T) {
	asked := 0
	dns := func(_ context.Context, fqdn string) (*dnsKind, error) {
		asked++
		return &dnsKind{Kind: "dns_records", Asked: 3, Leftovers: []string{"console." + fqdn}}, nil
	}
	var out, errb bytes.Buffer
	get := cloudsOf(map[string]providers.CloudProvider{"a": lister{rep: rep()}, "b": lister{rep: rep()}})
	if got := run(varsOf(t, "a", "b"), &out, &errb, get, dns); got != 1 {
		t.Errorf("a name that still answers: exit %d, want 1 (%s)", got, errb.String())
	}
	var r report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || asked != 1 || r.DNS == nil || len(r.DNS.Leftovers) != 1 {
		t.Fatalf("asked %d times, report %q (%v)", asked, out.String(), err)
	}
	for _, c := range r.Clouds {
		if *c.LeftoverCount != 0 || len(c.Kinds) != 1 {
			t.Errorf("the cloud %s counts the names too: %+v", c.Provider, c)
		}
	}
}

// Every registered cloud can be listed after a wipe. An exception carries its
// reason and ends by itself: one whose adapter gained the lister fails here.
func TestEveryRegisteredCloudHasALister(t *testing.T) {
	without := map[string]string{
		"local":   "it has no cloud account: its machines are containers of the machine that runs the module",
		"hetzner": "its adapter has none yet: the program refuses the cloud as not measured and never reports it empty",
	}
	for _, name := range providers.Names() {
		p, err := providers.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := p.(providers.LeftoverLister)
		reason, excepted := without[name]
		if ok == excepted {
			t.Errorf("%s: has a lister: %v, excepted: %v (%s)", name, ok, excepted, reason)
		}
	}
}

// counter is a cloud that builds plus machines beside the workers, and
// atNone workers where none are asked for.
type counter struct {
	plain
	label        string
	plus, atNone int
}

func (c counter) RegionNodes(code, _ string, workers int) (string, int) {
	if workers == 0 {
		workers = c.atNone
	}
	return c.label + "-" + code, c.plus + workers
}

// sized is a cloud that builds a control plane only in a region with a size.
type sized struct{ plain }

func (sized) RegionNodes(code, size string, workers int) (string, int) {
	if size != "" {
		workers++
	}
	return "ss-" + code, workers
}

func TestNodesPerCloud(t *testing.T) {
	get := cloudsOf(map[string]providers.CloudProvider{"a": counter{label: "aa", plus: 1, atNone: 3}, "b": counter{label: "bb"}, "s": sized{}, "mute": plain{}})
	cases := []struct {
		name, body string
		want       int
		out        string
	}{
		{"one cloud", `{"regions":[{"provider":"a","cloudRegion":"ra","workerCount":5},{"provider":"a","cloudRegion":"rb","code":"cb","workerCount":2}]}`, 0, "aa-ra=6,aa-cb=3\n"},
		{"two clouds, in the order of the regions", `{"regions":[{"provider":"b","code":"r1","workerCount":2},{"provider":"a","code":"r2","workerCount":2}]}`, 0, "bb-r1=2,aa-r2=3\n"},
		{"no workers in each cloud", `{"regions":[{"provider":"a","code":"r1","workerCount":0},{"provider":"b","code":"r2"}]}`, 0, "aa-r1=4,bb-r2=0\n"},
		{"a control plane made by its size", `{"regions":[{"provider":"s","code":"r1","controlPlaneSize":"c","workerCount":3},{"provider":"a","code":"r2","workerCount":2}]}`, 0, "ss-r1=4,aa-r2=3\n"},
		{"no size where the control plane needs one", `{"regions":[{"provider":"a","code":"r1"},{"provider":"s","code":"r2","workerCount":3}]}`, 3, ""},
		{"a provider that is not registered", `{"regions":[{"provider":"a","code":"r1"},{"provider":"c","code":"r2"}]}`, 3, ""},
		{"a provider that states no count", `{"regions":[{"provider":"mute","code":"r1"}]}`, 3, ""},
		{"a region without a code", `{"regions":[{"provider":"a"}]}`, 3, ""},
		{"no region", `{}`, 3, ""},
		{"not JSON", `x`, 2, ""},
	}
	for _, c := range cases {
		var out, errb bytes.Buffer
		if got := run([]string{"-nodes", doc(t, c.body)}, &out, &errb, get, noDNS); got != c.want || out.String() != c.out {
			t.Errorf("%s: exit %d, want %d; %q, want %q (%s)", c.name, got, c.want, out.String(), c.out, errb.String())
		}
	}
	var out, errb bytes.Buffer
	if got := run([]string{"-nodes", filepath.Join(t.TempDir(), "none.json")}, &out, &errb, get, noDNS); got != 2 || out.Len() != 0 {
		t.Errorf("an unreadable file: exit %d, want 2 (%q)", got, out.String())
	}
	if got := run(append(varsOf(t, "a"), "-nodes", doc(t, `{}`)), &out, &errb, get, noDNS); got != 2 {
		t.Errorf("two modes at once: exit %d, want 2", got)
	}
}
