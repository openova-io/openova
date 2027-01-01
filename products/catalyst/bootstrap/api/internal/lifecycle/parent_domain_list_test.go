package lifecycle

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// pdlSeed is the variables document of a region whose list is value.
func pdlSeed(region, value string) []byte {
	return append(kkSeed(region), []byte("  PARENT_DOMAINS_YAML: '"+value+"'\n")...)
}

// pdlWriter seeds the regions alpha and beta as first boot does: both forms of
// the list that exist are in use, one in each region.
func pdlWriter(t *testing.T) *fake.Writer {
	w := fake.New()
	t.Cleanup(w.Close)
	w.Put(FleetRepo, kkPath("alpha"), pdlSeed("alpha", `[{name: "`+kkFQDN+`", role: "primary"}]`))
	w.Put(FleetRepo, kkPath("beta"), pdlSeed("beta", `[{"name":"`+kkFQDN+`","role":"primary"}]`))
	return w
}

func pdlAdd(g gitwrite.Writer, name string) error {
	l := &ParentDomainList{Git: g, FQDN: kkFQDN}
	return l.Apply(context.Background(), provisioner.ParentDomain{Name: name, Role: provisioner.ParentDomainRoleOrgPool}, "")
}

// pdlNames reads the names of one region's list as a chart of the kit does.
func pdlNames(t *testing.T, w *fake.Writer, region string) []string {
	t.Helper()
	data, _ := kkData(t, w, region)
	var list []struct{ Name, Role string }
	if err := yaml.Unmarshal([]byte(data["PARENT_DOMAINS_YAML"]), &list); err != nil {
		t.Fatalf("%s: %v", region, err)
	}
	names := []string{}
	for _, d := range list {
		names = append(names, d.Name+" "+d.Role)
	}
	return names
}

func TestParentDomainIsListedInEveryRegion(t *testing.T) {
	w := pdlWriter(t)
	for _, name := range []string{"pool.example", " Second.Example. ", "pool.example", "POOL.example."} {
		if err := pdlAdd(w, name); err != nil {
			t.Fatalf("add %q: %v", name, err)
		}
	}
	if c := w.Commits(); len(c) != 2 || !reflect.DeepEqual(c[0].Paths, []string{kkPath("alpha"), kkPath("beta")}) {
		t.Fatalf("commits %+v, want one of both regions for each new domain and none for a known one", c)
	}
	for _, region := range []string{"alpha", "beta"} {
		if got, want := pdlNames(t, w, region), []string{kkFQDN + " primary", "pool.example org-pool", "second.example org-pool"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s lists %v, want %v", region, got, want)
		}
		data, change := kkData(t, w, region)
		if got, want := data["PARENT_DOMAINS_FILTER"], `["`+kkFQDN+`","pool.example","second.example"]`; got != want {
			t.Errorf("%s PARENT_DOMAINS_FILTER %s, want %s", region, got, want)
		}
		if data["MODEL_X"] != "false" || change == "seed" {
			t.Errorf("%s data %v, change %s", region, data, change)
		}
	}
}

// An added domain is reserved, it does not become the domain under which new
// Organizations get their names: a Sovereign that gives them names under its own
// zone keeps doing so, and one that chose a pool domain keeps that one.
func TestParentDomainLeavesThePoolOfOrganizationNames(t *testing.T) {
	w := pdlWriter(t) // alpha has no such key
	w.Put(FleetRepo, kkPath("beta"), append(pdlSeed("beta", ""), []byte("  TENANT_PARENT_DOMAIN: first.example\n")...))
	if err := pdlAdd(w, "pool.example"); err != nil {
		t.Fatal(err)
	}
	if data, _ := kkData(t, w, "alpha"); data["PARENT_DOMAINS_YAML"] == "" {
		t.Fatal("the domain was not listed")
	} else if v, set := data["TENANT_PARENT_DOMAIN"]; set {
		t.Errorf("alpha: the pool of Organization names became %q, want it unset as before", v)
	}
	if data, _ := kkData(t, w, "beta"); data["TENANT_PARENT_DOMAIN"] != "first.example" {
		t.Errorf("beta: the pool of Organization names became %q, want first.example as before", data["TENANT_PARENT_DOMAIN"])
	}
}

// A region that missed a domain receives it, and the other one stays.
func TestParentDomainFillsTheRegionThatMissesIt(t *testing.T) {
	w := pdlWriter(t)
	w.Put(FleetRepo, kkPath("beta"), pdlSeed("beta", `[{name: pool.example, role: org-pool, note: kept}]`))
	if err := pdlAdd(w, "pool.example"); err != nil {
		t.Fatal(err)
	}
	if got := pdlNames(t, w, "alpha"); len(got) != 2 || got[1] != "pool.example org-pool" {
		t.Errorf("alpha lists %v", got)
	}
	if data, _ := kkData(t, w, "beta"); !strings.Contains(data["PARENT_DOMAINS_YAML"], "note: kept") {
		t.Errorf("beta lists %s, want the entry as it stood", data["PARENT_DOMAINS_YAML"])
	}
}

// An absent or empty list means the Sovereign's own domain alone; it must not
// get lost when a second domain is listed.
func TestParentDomainKeepsTheOwnDomainOfAnEmptyList(t *testing.T) {
	for name, seed := range map[string][]byte{"absent": kkSeed("alpha"), "empty": pdlSeed("alpha", ""), "no entry": pdlSeed("alpha", "[]")} {
		w := fake.New()
		t.Cleanup(w.Close)
		w.Put(FleetRepo, kkPath("alpha"), seed)
		if err := pdlAdd(w, "pool.example"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, want := pdlNames(t, w, "alpha"), []string{kkFQDN + " primary", "pool.example org-pool"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: list %v, want %v", name, got, want)
		}
	}
}

func TestParentDomainRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		domain, want string
		change       func(w *fake.Writer)
	}{
		"unreadable list":   {"pool.example", "is not a list of domains", func(w *fake.Writer) { w.Put(FleetRepo, kkPath("beta"), pdlSeed("beta", "{a: b}")) }},
		"entry, no name":    {"pool.example", "entry 1 has no name", func(w *fake.Writer) { w.Put(FleetRepo, kkPath("beta"), pdlSeed("beta", "[{role: primary}]")) }},
		"another document":  {"pool.example", "not the ConfigMap", func(w *fake.Writer) { w.Put(FleetRepo, kkPath("beta"), []byte("kind: Secret\n")) }},
		"region not seeded": {"pool.example", "region gamma: region is not seeded", func(w *fake.Writer) { w.Put(FleetRepo, strings.Replace(kkPath("gamma"), "root/", "apps/", 1), nil) }},
		"Git unreachable":   {"pool.example", "list the regions", func(w *fake.Writer) { w.Close() }},
		"other letters":     {"b\u00fccher.example", "xn-- form", func(*fake.Writer) {}},
		"one label":         {"localhost", "is no domain name", func(*fake.Writer) {}},
		"a quote":           {`pool.example", role: "primary`, "is no domain name", func(*fake.Writer) {}},
	} {
		t.Run(name, func(t *testing.T) {
			w := pdlWriter(t)
			tc.change(w)
			if err := pdlAdd(w, tc.domain); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if c := w.Commits(); len(c) != 0 {
				t.Fatalf("a refused domain made %d commits", len(c))
			}
		})
	}
	empty := fake.New()
	t.Cleanup(empty.Close)
	if err := pdlAdd(empty, "pool.example"); err == nil || !strings.Contains(err.Error(), "holds no region") {
		t.Errorf("without a region folder: %v", err)
	}
	if err := pdlAdd(nil, "pool.example"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("without a commit library: %v", err)
	}
}

// pdlRace lets another writer in once between the first read and the commit.
type pdlRace struct {
	*fake.Writer
	once  sync.Once
	other func()
}

func (r *pdlRace) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.once.Do(r.other)
	return r.Writer.Commit(ctx, c)
}

func TestParentDomainsAddedAtOnceAreAllListed(t *testing.T) {
	w := pdlWriter(t)
	race := &pdlRace{Writer: w, other: func() {
		if err := pdlAdd(w, "other.example"); err != nil {
			t.Error(err)
		}
	}}
	if err := pdlAdd(race, "pool.example"); err != nil {
		t.Fatal(err)
	}
	for _, region := range []string{"alpha", "beta"} {
		if got := pdlNames(t, w, region); len(got) != 3 || got[1] != "other.example org-pool" || got[2] != "pool.example org-pool" {
			t.Errorf("%s lists %v, want both new domains", region, got)
		}
	}
}
