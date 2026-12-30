package releaseowners

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cluster answers `get` with the JSON of its key: <region>|<arguments>.
func cluster(objects map[string]string) func(context.Context, string, []byte, ...string) ([]byte, error) {
	return func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
		region := "primary"
		if kubeconfig != "" {
			region = strings.TrimSuffix(filepath.Base(kubeconfig), ".yaml")
		}
		key := region + "|" + strings.Join(args, " ")
		if out, ok := objects[key]; ok {
			return []byte(out), nil
		}
		return nil, errors.New("refused: " + key)
	}
}

func TestOwners(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "region-b.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apps := `{"items":[
	  {"metadata":{"namespace":"acme","name":"site","uid":"old"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
	  {"metadata":{"namespace":"globex","name":"site","uid":"u-1"},"status":{"conditions":[
	    {"type":"Synced","status":"True"},
	    {"type":"Ready","status":"False","reason":"BlueprintMissing","message":"Blueprint bp-site\nis not in the catalog"}]}},
	  {"metadata":{"namespace":"acme","name":"fresh","uid":"u-2"}}]}`
	release := func(labels string) string { return `{"metadata":{"labels":{` + labels + `}}}` }
	objects := map[string]string{
		"primary|get " + applications + " -A -o json":                apps,
		"region-b|get " + releases + " site-b -n globex -o json":     release(`"catalyst.openova.io/app":"site","catalyst.openova.io/app-uid":"u-1"`),
		"region-b|get " + releases + " fresh -n acme -o json":        release(`"catalyst.openova.io/app":"fresh"`),
		"region-b|get " + releases + " gone -n acme -o json":         release(`"catalyst.openova.io/app":"gone"`),
		"region-b|get " + releases + " vcluster -n acme -o json":     release(`"openova.io/organization":"acme"`),
		"region-b|get " + releases + " bare -n globex -o json":       release(``),
		"region-b|get " + releases + " stray -n plain -o json":       release(``),
		"region-b|get namespace globex -o json":                      release(`"openova.io/organization":"globex"`),
		"region-b|get namespace plain -o json":                       release(``),
		"primary|get organizations.orgs.openova.io acme -o json":     `{"status":{"conditions":[{"type":"Ready","status":"False","reason":"Held","message":"step vcluster is held"}]}}`,
		"primary|get applications.apps.openova.io unused -A -o json": "",
		"region-b|get organizations.orgs.openova.io acme -o json":    `{"status":{"conditions":[{"type":"Ready","status":"True"}]}}`,
		"region-b|get " + applications + " -A -o json":               `{"items":[]}`,
	}
	got, err := run(t.Context(), []string{"--region", "region-b", "--secondary-kubeconfigs", dir,
		"--releases", "globex/site-b acme/fresh acme/gone acme/vcluster globex/bare plain/stray acme/lost"}, io.Discard, cluster(objects))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{
		"region region-b: release globex/site-b: its owner Application globex/site: Ready=False (BlueprintMissing): Blueprint bp-site is not in the catalog",
		"region region-b: release acme/fresh: its owner Application acme/fresh: it reports no Ready condition",
		"region region-b: release acme/gone: its owner Application gone does not exist any more",
		"region region-b: release acme/vcluster: its owner Organization acme: Ready=False (Held): step vcluster is held",
		"region region-b: release globex/bare: its owner Organization globex cannot be read: refused: primary|get organizations.orgs.openova.io globex -o json",
		"region region-b: release plain/stray: neither it nor its namespace names an owner",
		"region region-b: release acme/lost: it cannot be read: refused: region-b|get " + releases + " lost -n acme -o json",
	} {
		if i >= len(got) || got[i] != want {
			t.Errorf("line %d:\n got %q\nwant %q", i, slices.Concat(got, make([]string, 8))[i], want)
		}
	}
}

func TestApplicationsThatCannotBeRead(t *testing.T) {
	got, err := run(t.Context(), []string{"--region", "primary", "--releases", "acme/site"}, io.Discard, cluster(map[string]string{
		"primary|get " + releases + " site -n acme -o json": `{"metadata":{"labels":{"catalyst.openova.io/app":"site"}}}`,
	}))
	if err != nil || len(got) != 1 || !strings.Contains(got[0], "its owner Application site cannot be read: refused") {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--region", "primary"}, {"--releases", "a/b"}, {"--region", "nowhere", "--releases", "a/b"}} {
		if _, err := run(t.Context(), args, io.Discard, cluster(nil)); err == nil {
			t.Errorf("%q is taken", args)
		}
	}
}
