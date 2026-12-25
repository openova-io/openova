package compliance_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The secrets signals of route R18 (CMP-154): per region, the Secrets that no
// register entry covers, the entries whose review is overdue and the static
// secrets older than their rotation period; shown beside the region, never
// scored, and never a 0 where nothing was read.

const (
	secretRegisterSource = "../../../../../../scripts/secret-guard-baselines/secret-object-register.yaml" //nolint:gosec // G101: a path, not a credential
	secretRegisterCopy   = "secret-object-register.yaml"

	rotationPeriod = 90 * 24 * time.Hour
)

var secretKinds = []string{"secret", "namespace", "pushsecret", "externalsecret"}

// registerFacts reads from the register file its limit, the first review date
// and the number of entries of class U or T with that date.
func registerFacts(t *testing.T) (limit int, first time.Time, dated int) {
	t.Helper()
	b, err := os.ReadFile(secretRegisterCopy)
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		AllowedUnmatched int `json:"allowedUnmatched"`
		Entries          []struct {
			Class    string `json:"class"`
			ReviewBy string `json:"reviewBy"`
		} `json:"entries"`
	}
	if err := yaml.Unmarshal(b, &reg); err != nil {
		t.Fatal(err)
	}
	day := ""
	for _, e := range reg.Entries {
		switch {
		case (e.Class != "U" && e.Class != "T") || e.ReviewBy == "":
		case day == "" || e.ReviewBy < day:
			day, dated = e.ReviewBy, 1
		case e.ReviewBy == day:
			dated++
		}
	}
	first, err = time.Parse("2006-01-02", day)
	if err != nil || reg.AllowedUnmatched == 0 {
		t.Fatalf("the register: limit %d, first review %q: %v", reg.AllowedUnmatched, day, err)
	}
	return reg.AllowedUnmatched, first, dated
}

func secretKindsListed() map[string]bool {
	l := allListed()
	for _, k := range secretKinds {
		l[k] = true
	}
	return l
}

// secretStore is a cache of cluster c1 that lists listed and holds the
// definitions of PushSecret and ExternalSecret and two namespaces: platform,
// and one of an Organization.
func secretStore(listed map[string]bool) *regionStore {
	s := &regionStore{objs: map[string]map[string][]*unstructured.Unstructured{}, listed: map[string]map[string]bool{"c1": listed}}
	s.add("c1", "namespace", map[string]any{"metadata": map[string]any{"name": "platform"}})
	s.add("c1", "namespace", map[string]any{"metadata": map[string]any{"name": "acme", "labels": map[string]any{"openova.io/organization": "acme"}}})
	s.add("c1", k8scache.KindCustomResourceDefinition, definition("external-secrets.io", "externalsecrets", "v1", true))
	s.add("c1", k8scache.KindCustomResourceDefinition, definition("external-secrets.io", "pushsecrets", "v1alpha1", true))
	return s
}

func addSecret(s *regionStore, namespace, name, kind string) {
	s.add("c1", "secret", map[string]any{"metadata": map[string]any{"namespace": namespace, "name": name}, "type": kind})
}

// unmatched adds n Secrets that no entry of the register covers.
func unmatched(n int) func(*regionStore) {
	return func(s *regionStore) {
		for i := range n {
			addSecret(s, "platform", fmt.Sprintf("unregistered-%d", i), "Opaque")
		}
	}
}

// addPushed adds a PushSecret of the secrets library created at created.
func addPushed(s *regionStore, namespace, name string, created time.Time) {
	s.add("c1", "pushsecret", map[string]any{"metadata": map[string]any{
		"namespace": namespace, "name": name, "creationTimestamp": created.UTC().Format(time.RFC3339),
		"labels": map[string]any{"secrets.openova.io/library": "secrets-lib"},
	}})
}

// addExternal adds an ExternalSecret whose target has the template type kind.
func addExternal(s *regionStore, namespace, name, kind string) {
	s.add("c1", "externalsecret", map[string]any{"metadata": map[string]any{"namespace": namespace, "name": name}, "spec": map[string]any{
		"target": map[string]any{"template": map[string]any{"type": kind}},
	}})
}

// secretsOf answers the secrets signals of row c1 of route R18.
func secretsOf(t *testing.T, rm *compliance.ReadModel) map[string]any {
	t.Helper()
	got, _ := row(accessGet(t, rm, "/clusters")["items"], "cluster", "c1")["secrets"].(map[string]any)
	return got
}

// countOf is a counted signal as the route writes it.
func countOf(n, limit int) map[string]any {
	return map[string]any{"state": "counted", "count": float64(n), "limit": float64(limit), "over": n > limit}
}

func staticOf(n, withoutPeriod int) map[string]any {
	c := countOf(n, 0)
	c["withoutPeriod"] = float64(withoutPeriod)
	return c
}

func unread(state, reason string) map[string]any {
	return map[string]any{"state": state, "reason": reason}
}

func TestEveryAnswerOfTheSecretSignals(t *testing.T) {
	limit, review, dated := registerFacts(t)
	now := review.Add(-24 * time.Hour)
	database := func(age time.Duration) func(*regionStore) {
		return func(s *regionStore) {
			addPushed(s, "platform", "shop-db-e1", now.Add(-age))
			addExternal(s, "platform", "shop-db", "kubernetes.io/basic-auth")
		}
	}
	gitea := func(age time.Duration) func(*regionStore) {
		return func(s *regionStore) { addPushed(s, "flux-system", "gitea-webhook-token-e1", now.Add(-age)) }
	}
	for _, c := range []struct {
		name   string
		at     time.Time
		fill   func(*regionStore)
		signal string
		want   map[string]any
	}{
		{"unregistered at the limit", now, unmatched(limit), "unregistered", countOf(limit, limit)},
		{"unregistered above the limit", now, unmatched(limit + 1), "unregistered", countOf(limit+1, limit)},
		{"a Secret of an Organization namespace", now, func(s *regionStore) { addSecret(s, "acme", "unregistered", "Opaque") }, "unregistered", countOf(0, limit)},
		{"the skipped types", now, func(s *regionStore) {
			for _, kind := range []string{"kubernetes.io/service-account-token", "helm.sh/release.v1", "bootstrap.kubernetes.io/token"} {
				addSecret(s, "platform", "unregistered", kind)
			}
		}, "unregistered", countOf(0, limit)},
		{"a registered Secret, its name with an ending, and its name elsewhere", now, func(s *regionStore) {
			addSecret(s, "keycloak", "keycloak-admin", "Opaque")
			addSecret(s, "keycloak", "keycloak-admin-x", "Opaque")
			addSecret(s, "platform", "keycloak-admin", "Opaque")
		}, "unregistered", countOf(2, limit)},

		{"reviewed by today, in the last second of the day", review.Add(24*time.Hour - time.Second), nil, "reviewsOverdue", countOf(0, 0)},
		{"reviewed by yesterday", review.Add(24 * time.Hour), nil, "reviewsOverdue", countOf(dated, 0)},

		{"a database password of 90 days", now, database(rotationPeriod), "staticOverAge", staticOf(0, 0)},
		{"a database password of 90 days and a second", now, database(rotationPeriod + time.Second), "staticOverAge", staticOf(1, 0)},
		{"a Gitea token of 90 days", now, gitea(rotationPeriod), "staticOverAge", staticOf(0, 0)},
		{"a Gitea token of 90 days and a second", now, gitea(rotationPeriod + time.Second), "staticOverAge", staticOf(1, 0)},
		{"two epochs, the higher one young", now, func(s *regionStore) {
			database(2 * rotationPeriod)(s)
			addPushed(s, "platform", "shop-db-e10", now.Add(-time.Hour))
			addPushed(s, "platform", "shop-db-e9", now.Add(-2*rotationPeriod))
		}, "staticOverAge", staticOf(0, 0)},
		{"two epochs, both old, are one secret", now, func(s *regionStore) {
			database(3 * rotationPeriod)(s)
			addPushed(s, "platform", "shop-db-e2", now.Add(-2*rotationPeriod))
		}, "staticOverAge", staticOf(1, 0)},
		{"old secrets with no stated period", now, func(s *regionStore) {
			addPushed(s, "platform", "session-key-e1", now.Add(-4*rotationPeriod))
			addExternal(s, "platform", "session-key", "Opaque")
			addPushed(s, "platform", "gitea-webhook-token-e1", now.Add(-4*rotationPeriod)) // the name of the Gitea token elsewhere
			addPushed(s, "platform", "shop-db-e1", now.Add(-4*rotationPeriod))
			addExternal(s, "acme", "shop-db", "kubernetes.io/basic-auth") // of another namespace
		}, "staticOverAge", staticOf(0, 3)},
		{"a PushSecret that the library did not write", now, func(s *regionStore) {
			s.add("c1", "pushsecret", map[string]any{"metadata": map[string]any{"namespace": "flux-system", "name": "gitea-webhook-token-e1", "creationTimestamp": "2020-01-01T00:00:00Z"}})
		}, "staticOverAge", staticOf(0, 0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := secretStore(secretKindsListed())
			if c.fill != nil {
				c.fill(s)
			}
			got := secretsOf(t, accessModel(s, c.at))
			if !reflect.DeepEqual(got[c.signal], c.want) {
				t.Errorf("%s = %v, want %v", c.signal, got[c.signal], c.want)
			}
		})
	}

	filled := func(listed map[string]bool) *regionStore {
		s := secretStore(listed)
		unmatched(1)(s)
		database(2 * rotationPeriod)(s)
		return s
	}
	unserved := filled(without(secretKindsListed(), "pushsecret"))
	unserved.objs["c1"][k8scache.KindCustomResourceDefinition] = nil
	unserved.add("c1", k8scache.KindCustomResourceDefinition, definition("external-secrets.io", "externalsecrets", "v1", true))
	notYetListed := func(kind string) *regionStore {
		l := secretKindsListed()
		l[kind] = false
		return filled(l)
	}
	notListed := func(kind string) map[string]any {
		return unread("not-known", compliance.ReasonRegionNotListed+": "+kind)
	}
	noCache := unread("not-known", compliance.ReasonRegionNoCache)
	for _, c := range []struct {
		name                 string
		store                compliance.Lister
		unregistered, static map[string]any
	}{
		{"a region that does not serve PushSecret", unserved, countOf(1, limit), unread("not-installed", "pushsecret "+compliance.ReasonProducerAbsent)},
		{"the ExternalSecret cache has not synced", notYetListed("externalsecret"), countOf(1, limit), notListed("externalsecret")},
		{"the PushSecret cache has not synced", notYetListed("pushsecret"), countOf(1, limit), notListed("pushsecret")},
		{"the Secret cache has not synced", notYetListed("secret"), notListed("secret"), staticOf(1, 0)},
		{"the Namespace cache has not synced", notYetListed("namespace"), notListed("namespace"), staticOf(1, 0)},
		{"a region with no cache", &regionStore{listed: map[string]map[string]bool{}}, noCache, noCache},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The overdue reviews are read from the file: they need no cache.
			want := map[string]any{"unregistered": c.unregistered, "reviewsOverdue": countOf(0, 0), "staticOverAge": c.static}
			if got := secretsOf(t, accessModel(c.store, now)); !reflect.DeepEqual(got, want) {
				t.Errorf("the secrets signals = %v, want %v", got, want)
			}
		})
	}

	t.Run("the answer holds no name of a Secret", func(t *testing.T) {
		s := filled(secretKindsListed())
		gitea(2 * rotationPeriod)(s)
		b, err := json.Marshal(accessGet(t, accessModel(s, now), "/clusters"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"unregistered-0", "shop-db", "gitea-webhook-token", "flux-system", `"platform"`} {
			if strings.Contains(string(b), name) {
				t.Errorf("the answer of R18 holds %q: %s", name, b)
			}
		}
	})
}

// TestTheSecretSignalsAreNeverScored holds the answers of the posture, checks,
// findings and frameworks equal whether the region holds secrets objects over
// every limit or none, with the objects given as the events of the cache too.
func TestTheSecretSignalsAreNeverScored(t *testing.T) {
	limit, _, _ := registerFacts(t)
	now := time.Now().Truncate(time.Second)
	listed := secretKindsListed()
	for _, k := range []string{"compliancemodel", "policyreport", "clusterpolicyreport"} {
		listed[k] = true
	}
	with, none := secretStore(listed), secretStore(listed)
	unmatched(limit + 1)(with)
	addPushed(with, "platform", "shop-db-e1", now.Add(-2*rotationPeriod))
	addExternal(with, "platform", "shop-db", "kubernetes.io/basic-auth")
	rms := [2]*compliance.ReadModel{}
	for i, s := range []*regionStore{with, none} {
		s.add("c1", "compliancemodel", sampleModel(t))
		rms[i] = accessModel(s, now)
		rep := policyReport("PolicyReport", "kyverno", "KyvernoValidatingPolicy", "probes-present", "fail", now)
		rms[i].Apply(k8scache.Event{Cluster: "c1", Kind: "policyreport", Type: k8scache.EventAdded, Object: &unstructured.Unstructured{Object: rep}, At: now})
	}
	// The region holds a subject, so an event answered with the region's
	// subjects is caught below.
	if subjects := accessGet(t, rms[0], "/posture")["subjects"]; subjects == nil || subjects == float64(0) {
		t.Fatalf("the posture of c1 counts subjects %v: an event answered with the region's subjects would pass", subjects)
	}
	events := 0
	for _, k := range []string{"secret", "pushsecret", "externalsecret"} {
		for _, o := range with.objs["c1"][k] {
			if current, gone := rms[0].Apply(k8scache.Event{Cluster: "c1", Kind: k, Type: k8scache.EventAdded, Object: o}); len(current)+len(gone) != 0 {
				t.Errorf("the event of %s %s changes the subjects %v, %v", k, o.GetName(), current, gone)
			}
			events++
		}
	}
	if events != limit+3 {
		t.Fatalf("%d events given, want %d: the comparison below proves less than it says", events, limit+3)
	}
	a, b := row(accessGet(t, rms[0], "/clusters")["items"], "cluster", "c1"), row(accessGet(t, rms[1], "/clusters")["items"], "cluster", "c1")
	if reflect.DeepEqual(a["secrets"], b["secrets"]) {
		t.Fatalf("the two regions answer the same secrets signals %v: the comparison below proves nothing", a["secrets"])
	}
	delete(a, "secrets")
	delete(b, "secrets")
	if !reflect.DeepEqual(a, b) {
		t.Errorf("the row of c1 differs beside its secrets signals:\n%v\n%v", a, b)
	}
	for _, path := range []string{"/posture", "/checks", "/findings", "/frameworks"} {
		if x, y := accessGet(t, rms[0], path), accessGet(t, rms[1], path); !reflect.DeepEqual(x, y) {
			t.Errorf("GET %s differs with the secrets objects:\n%v\n%v", path, x, y)
		}
	}
}

// TestTheSecretRegisterCopyIsCurrent holds the register that the API embeds
// equal to the one the guards read.
func TestTheSecretRegisterCopyIsCurrent(t *testing.T) {
	source, err := os.ReadFile(secretRegisterSource)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.ReadFile(secretRegisterCopy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(source, held) {
		t.Error("the API embeds an old copy of the register of Secret objects: a change of the register changes the copy in the same commit. From the root of the repository run\n" +
			"cp scripts/secret-guard-baselines/secret-object-register.yaml products/catalyst/bootstrap/api/internal/compliance/secret-object-register.yaml")
	}
}

// TestTheKindsOfStaticSecretsInRenderedObjects recognises the kinds in the
// objects that the charts render, not in objects of this test's making.
func TestTheKindsOfStaticSecretsInRenderedObjects(t *testing.T) {
	b, err := os.ReadFile("testdata/static-secrets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	store := func(databaseExternal bool) *regionStore {
		s, n := secretStore(secretKindsListed()), 0
		for _, doc := range strings.Split(string(b), "\n---\n")[1:] {
			var o map[string]any
			if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
				t.Fatal(err)
			}
			u := unstructured.Unstructured{Object: o}
			kind := strings.ToLower(u.GetKind())
			n++
			if kind == "externalsecret" && u.GetNamespace() == "acme" && !databaseExternal {
				continue
			}
			if kind == "pushsecret" {
				o["metadata"].(map[string]any)["creationTimestamp"] = now.Add(-91 * 24 * time.Hour).UTC().Format(time.RFC3339)
			}
			s.add("c1", kind, o)
		}
		if n != 4 {
			t.Fatalf("%d rendered objects, want 4", n)
		}
		return s
	}
	if got, want := secretsOf(t, accessModel(store(true), now))["staticOverAge"], staticOf(2, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("staticOverAge of the rendered objects = %v, want %v", got, want)
	}
	if got, want := secretsOf(t, accessModel(store(false), now))["staticOverAge"], staticOf(1, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("staticOverAge without the database's ExternalSecret = %v, want %v", got, want)
	}
}
