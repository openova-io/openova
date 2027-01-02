package bootstrapkit

// No product names a domain of the installation as its sender (SVC-677).
//
// The notification service refuses a sender domain that is one of
// NOTIFICATION_RESERVED_DOMAINS, or lies above or below one. Kit slot 13g hands
// it the installation's list: PARENT_DOMAINS_YAML, the list catalyst-api writes
// a domain into that a sovereign-admin adds in the console, and
// ORG_POOL_DOMAINS. These tests render the slot as Flux does, the variables put
// in, and read what the service holds.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const nrdSlot = "13g-bp-notification.yaml"

// nrdRender is the render of slot 13g with the region's variables.
func nrdRender(t *testing.T, vars map[string]string) ([]map[string]any, error) {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	hr := pgwReleaseWith(t, nrdSlot, vars)
	values, _ := ftbDig(hr, "spec", "values").(map[string]any)
	release, _ := ftbDig(hr, "spec", "releaseName").(string)
	namespace, _ := ftbDig(hr, "spec", "targetNamespace").(string)
	// No entry of ftbSwitchedOn has this name: the values stay the slot's own.
	return ftbRender(t, helmBin, filepath.Join(repoRoot(t), "platform", "notification", "chart"),
		ftbRelease{Name: nrdSlot, ReleaseName: release, Namespace: namespace, Values: values}, 0)
}

// nrdReserved is the list the service's Pod holds.
func nrdReserved(t *testing.T, docs []map[string]any) []string {
	t.Helper()
	for _, d := range docs {
		if d["kind"] != "Deployment" {
			continue
		}
		pods, _ := ftbDig(d, "spec", "template", "spec", "containers").([]any)
		for _, c := range pods {
			env, _ := ftbDig(c.(map[string]any), "env").([]any)
			for _, e := range env {
				if m, _ := e.(map[string]any); m["name"] == "NOTIFICATION_RESERVED_DOMAINS" {
					v, _ := m["value"].(string)
					return strings.Split(v, ",")
				}
			}
		}
	}
	t.Fatal("the render holds no NOTIFICATION_RESERVED_DOMAINS")
	return nil
}

func TestNotificationSlot_HoldsEachDomainOfTheInstallation(t *testing.T) {
	// The list as first boot writes it, and as catalyst-api leaves it after one
	// more domain was added in the console.
	const (
		first = `[{name: "example.org", role: "primary"}, {name: "pool.example", role: "org-pool"}]`
		added = `[{name: "example.org", role: "primary"}, {name: "pool.example", role: "org-pool"}, {name: added.example, role: org-pool}]`
	)
	for _, tc := range []struct {
		name string
		vars map[string]string
		want []string
	}{
		{"an offer", map[string]string{"NOTIFY_OFFER_DOMAIN": "notify.example.org", "PARENT_DOMAINS_YAML": first},
			[]string{"sov.example.org", "example.org", "pool.example"}},
		{"a domain added later", map[string]string{"NOTIFY_OFFER_DOMAIN": "notify.example.org", "PARENT_DOMAINS_YAML": added},
			[]string{"example.org", "pool.example", "added.example"}},
		{"the pool of the Organizations", map[string]string{"NOTIFY_OFFER_DOMAIN": "notify.example.org", "PARENT_DOMAINS_YAML": first, "ORG_POOL_DOMAINS": "one.example,two.example"},
			[]string{"example.org", "one.example", "two.example"}},
		{"through the parent", map[string]string{"MAIL_MODE": "parent", "ORIGIN_PARENT_NOTIFY_URL": "https://notification.parent.example", "SOVEREIGN_DEPLOYMENT_ID": "0123456789abcdef", "PARENT_DOMAINS_YAML": added},
			[]string{"sov.example.org", "added.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.vars["SOVEREIGN_FQDN"] = "sov.example.org"
			docs, err := nrdRender(t, tc.vars)
			if err != nil {
				t.Fatal(err)
			}
			got := nrdReserved(t, docs)
			for _, w := range tc.want {
				if !slices.Contains(got, w) {
					t.Errorf("the service holds %v, want %s among them", got, w)
				}
			}
		})
	}
}

// An offer on an installation whose list is empty is refused: the service would
// reserve too little and nobody would read it.
func TestNotificationSlot_RefusesAnOfferWithoutTheList(t *testing.T) {
	for _, list := range []string{"", "[]"} {
		_, err := nrdRender(t, map[string]string{"SOVEREIGN_FQDN": "sov.example.org", "NOTIFY_OFFER_DOMAIN": "notify.example.org", "PARENT_DOMAINS_YAML": list})
		if err == nil || !strings.Contains(err.Error(), "parentDomains") {
			t.Errorf("PARENT_DOMAINS_YAML %q: %v, want a refusal that names parentDomains", list, err)
		}
	}
}

// Without an offer and without a parent to send through there is no service,
// and the release holds nothing.
func TestNotificationSlot_HoldsNothingWhereNobodyUsesIt(t *testing.T) {
	docs, err := nrdRender(t, map[string]string{"SOVEREIGN_FQDN": "sov.example.org", "ORIGIN_PARENT_NOTIFY_URL": "https://notification.parent.example",
		"PARENT_DOMAINS_YAML": `[{name: "example.org", role: "primary"}]`})
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 0 {
		t.Errorf("the release holds %d objects, the first is %v %v", len(docs), docs[0]["kind"], ftbDig(docs[0], "metadata", "name"))
	}
}
