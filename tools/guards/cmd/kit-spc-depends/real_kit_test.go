package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/kitunits"
)

// The SecretProviderClass slot 86 held as a raw object of the shared kit
// before AIP-204's repair (an audit of 22 December): its kind arrives only
// with the driver's release of slot 15b, so the kit's dry-run failed on a
// fresh cluster and no release of any slot was created.
const oldSlot86SPC = `apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: podcertificate-controller-ca-pools
  namespace: ate-system
  labels:
    catalyst.openova.io/slot: "86"
spec:
  provider: openbao
  parameters:
    roleName: workload
    audience: openbao
    objects: |
      - objectName: service-dns-pool.json
        secretPath: mounted/data/ate-system/podcert/ca-pools
        secretKey: service-dns
`

const (
	realKit   = "clusters/_template/bootstrap-kit/kustomization.yaml"
	slot86    = "clusters/_template/bootstrap-kit/86-bp-kagent.yaml"
	slot86Old = "kit-spc-depends: FINDING " + realKit + ": " + slot86 + " holds the object SecretProviderClass ate-system/podcertificate-controller-ca-pools (secrets-store.csi.x-k8s.io)"
)

// realKitRaws reads the raw objects (every object but a HelmRelease) of the
// files the shared kit of this tree lists, as readKit reads them, without
// rendering a chart. extra appends text to one kit file, in a copy.
func realKitRaws(t *testing.T, file, extra string) []raw {
	t.Helper()
	needTools(t)
	top, err := gitTop(".")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{root: top, self: top, work: t.TempDir()}
	if err := e.setup(); err != nil {
		t.Fatal(err)
	}
	// The value set of the first unit that judges the shared kit (a pack, in
	// its primary role), as run substitutes the kit.
	units, err := kitunits.Plan(top, e.work)
	if err != nil {
		t.Fatal(err)
	}
	var vargs []string
	for _, u := range units {
		if u.Kit == realKit {
			for _, v := range u.Vars {
				vargs = append(vargs, "-vars", v)
			}
			break
		}
	}
	if len(vargs) == 0 {
		t.Fatalf("no unit judges %s", realKit)
	}
	path := filepath.Join(top, realKit)
	b, err := e.cmd(nil, "", nil, "yq", "-o=json", "-I=0", ".resources", path)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	if err := json.Unmarshal(b, &files); err != nil || len(files) == 0 {
		t.Fatalf("%s lists no resource: %v", realKit, err)
	}
	var raws []raw
	for _, f := range files {
		full := filepath.Clean(filepath.Join(filepath.Dir(path), f))
		rel, err := filepath.Rel(top, full)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.ToSlash(rel) == file {
			text, err := os.ReadFile(full)
			if err != nil {
				t.Fatal(err)
			}
			full = filepath.Join(e.work, "kit-file.yaml")
			if err := os.WriteFile(full, append(text, []byte("\n---\n"+extra)...), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		objs, err := e.substituted(full, `select(.kind != "HelmRelease")`, vargs)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		for _, o := range objs {
			raws = append(raws, rawObject(filepath.ToSlash(rel), o))
		}
	}
	return raws
}

// The shared kit of this tree holds no raw SecretProviderClass: it applies on
// a cluster that serves none of the kinds its releases install.
func TestRealKitHoldsNoRawSecretProviderClass(t *testing.T) {
	raws := realKitRaws(t, "", "")
	if len(raws) == 0 {
		t.Fatalf("%s: no raw object read; the reading is broken", realKit)
	}
	if _, findings := rawVerdict(realKit, nil, raws); len(findings) > 0 {
		t.Fatalf("the shared kit of this tree fails:\n%s", strings.Join(findings, "\n"))
	}
}

// The same kit with slot 86's former raw SecretProviderClass fails, naming the
// file and the object.
func TestRealKitWithSlot86sFormerObjectFails(t *testing.T) {
	_, findings := rawVerdict(realKit, nil, realKitRaws(t, slot86, oldSlot86SPC))
	if len(findings) != 1 || !strings.HasPrefix(findings[0], slot86Old) {
		t.Fatalf("want one finding starting %q, got %d:\n%s", slot86Old, len(findings), strings.Join(findings, "\n"))
	}
}
