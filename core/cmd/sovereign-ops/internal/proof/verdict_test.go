package proof

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// verdictRegion is what one region's apiserver answers: the key of ConfigMap
// flux-system/sovereign-variables (cm, absent when !hasCM) and of
// Kustomization flux-system/bootstrap-kit (kit, absent when !hasKit).
type verdictRegion struct {
	cm, kit       string
	hasCM, hasKit bool
}

// verdictFake is the kubectl of the phase region-verdict: per kubeconfig the
// region's answers, and every patch of the status ConfigMap in order.
type verdictFake struct {
	regions   map[string]verdictRegion // by kubeconfig; "" is the region the step runs in
	patches   []map[string]string
	reads     []string
	patchFail bool
}

func (f *verdictFake) kubectl(_ context.Context, kc string, _ []byte, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	r := f.regions[kc]
	switch line {
	case "-n flux-system get configmap sovereign-variables -o jsonpath={.data.SOVEREIGN_REGION_KEY}":
		f.reads = append(f.reads, kc+" cm")
		if !r.hasCM {
			return nil, errors.New(`Error from server (NotFound): configmaps "sovereign-variables" not found`)
		}
		return []byte(r.cm), nil
	case "-n flux-system get kustomizations.kustomize.toolkit.fluxcd.io bootstrap-kit -o jsonpath={.spec.postBuild.substitute.SOVEREIGN_REGION_KEY}":
		f.reads = append(f.reads, kc+" kit")
		if !r.hasKit {
			return nil, errors.New(`Error from server (NotFound): kustomizations.kustomize.toolkit.fluxcd.io "bootstrap-kit" not found`)
		}
		return []byte(r.kit), nil
	}
	if kc == "" && strings.HasPrefix(line, "-n catalyst patch configmap cutover-status --type=merge -p ") {
		if f.patchFail {
			return nil, errors.New("the apiserver refused the patch")
		}
		var p struct{ Data map[string]string }
		if err := json.Unmarshal([]byte(args[len(args)-1]), &p); err != nil {
			return nil, err
		}
		f.patches = append(f.patches, p.Data)
		return nil, nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

const (
	verdictKA = "region-a-key"
	verdictKB = "region-b-key"
)

// verdictSetup is the run of case 11 of the chart's test egress-hold-workspaces:
// the region the step runs in has ConfigMap sovereign-variables and a
// bootstrap-kit with another key that must not be read; the secondary region-b
// has only the bootstrap-kit. It returns the prober, the fake, the regions and
// the two record files, empty.
func verdictSetup(t *testing.T) (*Prober, *verdictFake, []Region, string, string) {
	t.Helper()
	dir, work := t.TempDir(), t.TempDir()
	kc := filepath.Join(dir, "region-b.yaml")
	if err := os.WriteFile(kc, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := &verdictFake{regions: map[string]verdictRegion{
		"": {cm: verdictKA, hasCM: true, kit: "not-this-key", hasKit: true},
		kc: {kit: verdictKB, hasKit: true},
	}}
	failed, own := filepath.Join(work, "secondary_failed_regions.txt"), filepath.Join(work, "own_region_failed.txt")
	for _, n := range []string{failed, own} {
		if err := os.WriteFile(n, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 20, 4, 5, 6, 0, time.FixedZone("muscat", 4*3600))
	p := &Prober{Cfg: Config{StatusNamespace: "catalyst", StatusName: "cutover-status", SecondaryDir: dir},
		Kubectl: f.kubectl, Now: func() time.Time { return at }}
	return p, f, Regions(dir), failed, own
}

// verdictLines is one patch per region: the secondary's under its key, then
// the primary's, each with its finishedAt in UTC.
func verdictLines(b, a string) []map[string]string {
	at := "2026-12-20T00:05:06Z"
	return []map[string]string{
		{"step.egress-block-test.region." + verdictKB + ".result": b, "step.egress-block-test.region." + verdictKB + ".finishedAt": at},
		{"step.egress-block-test.region." + verdictKA + ".result": a, "step.egress-block-test.region." + verdictKA + ".finishedAt": at},
	}
}

// verdictFile writes a record file of the step.
func verdictFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestVerdict: each region's result is written under its SOVEREIGN_REGION_KEY,
// the secondary's and this region's: a secondary failed when its name is a
// whole line of the failed file, this region when its own file is not empty
// (cases 11a, 11b, 11c and 11e of the chart's test, which ran the shell block
// this phase replaces).
func TestVerdict(t *testing.T) {
	for _, c := range []struct {
		name, failed, own string
		b, a              string
	}{
		{"no regression", "", "", "success", "success"},
		{"a regression of the secondary", "region-b\n", "", "failed", "success"},
		{"a regression of this region (a Workspace)", "", "workspaces\n", "success", "failed"},
		{"a regression of this region (a HelmRelease)", "", "helmreleases-kustomizations\n", "success", "failed"},
		{"both", "region-b\n", "workspaces\nhelmreleases-kustomizations\n", "failed", "failed"},
		{"a line that is not the whole name", "region-b-old\n region-b\nregion\n", "", "success", "success"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, f, regions, failed, own := verdictSetup(t)
			verdictFile(t, failed, c.failed)
			verdictFile(t, own, c.own)
			ev := p.Verdict(context.Background(), regions, failed, own)
			if !reflect.DeepEqual(f.patches, verdictLines(c.b, c.a)) {
				t.Errorf("patches %v, want %v", f.patches, verdictLines(c.b, c.a))
			}
			want := []string{
				"region region-b: step.egress-block-test.region." + verdictKB + ".result=" + c.b,
				"region primary: step.egress-block-test.region." + verdictKA + ".result=" + c.a,
			}
			if !reflect.DeepEqual(ev, want) {
				t.Errorf("evidence %q, want %q", ev, want)
			}
			// The bootstrap-kit of this region is not read: its ConfigMap answered.
			kc := filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
			if wantReads := []string{kc + " cm", kc + " kit", " cm"}; !reflect.DeepEqual(f.reads, wantReads) {
				t.Errorf("reads %q, want %q", f.reads, wantReads)
			}
		})
	}
}

// TestVerdictNoKey: a region without the key is named and gets no line; the
// other region is still written (case 11d of the chart's test). A ConfigMap
// that answers with an empty key is taken as it is, as the shell's read took
// it: the bootstrap-kit is read only when the ConfigMap cannot be read.
func TestVerdictNoKey(t *testing.T) {
	for _, c := range []struct {
		name  string
		b     verdictRegion
		reads int
	}{
		{"neither object", verdictRegion{}, 2},
		{"a bootstrap-kit without the substitute", verdictRegion{hasKit: true}, 2},
		{"a ConfigMap without the key", verdictRegion{hasCM: true, kit: "not-this-key", hasKit: true}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, f, regions, failed, own := verdictSetup(t)
			kc := filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
			f.regions[kc] = c.b
			ev := p.Verdict(context.Background(), regions, failed, own)
			want := []string{
				"region region-b: no SOVEREIGN_REGION_KEY in flux-system/sovereign-variables or flux-system/bootstrap-kit; step.egress-block-test.region.<SOVEREIGN_REGION_KEY>.result not written",
				"region primary: step.egress-block-test.region." + verdictKA + ".result=success",
			}
			if !reflect.DeepEqual(ev, want) {
				t.Errorf("evidence %q, want %q", ev, want)
			}
			if lines := verdictLines("", "success")[1:]; !reflect.DeepEqual(f.patches, lines) {
				t.Errorf("patches %v, want only %v", f.patches, lines)
			}
			n := 0
			for _, r := range f.reads {
				if strings.HasPrefix(r, kc+" ") {
					n++
				}
			}
			if n != c.reads {
				t.Errorf("region-b was read %d times (%q), want %d", n, f.reads, c.reads)
			}
		})
	}
}

// TestVerdictFilesAbsent: an absent record file holds no failure, as the
// shell's grep and test -s read one; every region reads success.
func TestVerdictFilesAbsent(t *testing.T) {
	p, f, regions, failed, own := verdictSetup(t)
	for _, n := range []string{failed, own} {
		if err := os.Remove(n); err != nil {
			t.Fatal(err)
		}
	}
	ev := p.Verdict(context.Background(), regions, failed, own)
	if !reflect.DeepEqual(f.patches, verdictLines("success", "success")) || len(ev) != 2 {
		t.Errorf("patches %v, evidence %q: want success for both regions and no warning", f.patches, ev)
	}
}

// TestVerdictWriteFails: a write that fails is named, the next region is still
// tried, and the phase does not fail the step.
func TestVerdictWriteFails(t *testing.T) {
	p, f, regions, failed, own := verdictSetup(t)
	f.patchFail = true
	ev := p.Verdict(context.Background(), regions, failed, own)
	if len(ev) != 2 || !strings.HasPrefix(ev[0], "WARNING: region region-b: step.egress-block-test.region."+verdictKB+".result=success not written: ") ||
		!strings.HasPrefix(ev[1], "WARNING: region primary: step.egress-block-test.region."+verdictKA+".result=success not written: ") {
		t.Errorf("evidence %q: want both writes named as not written", ev)
	}
}

// TestVerdictSingleRegion: with no secondary only this region is written.
func TestVerdictSingleRegion(t *testing.T) {
	p, f, _, failed, own := verdictSetup(t)
	verdictFile(t, own, "workspaces\n")
	ev := p.Verdict(context.Background(), Regions(t.TempDir()), failed, own)
	if lines := verdictLines("", "failed")[1:]; !reflect.DeepEqual(f.patches, lines) || len(ev) != 1 {
		t.Errorf("patches %v, evidence %q: want only %v", f.patches, ev, lines)
	}
}

// TestVerdictSecondaryNamedPrimary: a secondary kubeconfig primary.yaml stays a
// secondary; the region the step runs in is still written, as the shell wrote both.
func TestVerdictSecondaryNamedPrimary(t *testing.T) {
	p, f, _, failed, own := verdictSetup(t)
	kc := filepath.Join(p.Cfg.SecondaryDir, "primary.yaml")
	verdictFile(t, kc, "")
	f.regions[kc] = verdictRegion{kit: "other-key", hasKit: true}
	ev := p.Verdict(context.Background(), Regions(p.Cfg.SecondaryDir), failed, own)
	if len(f.patches) != 3 || len(ev) != 3 || ev[2] != "region primary: step.egress-block-test.region."+verdictKA+".result=success" {
		t.Errorf("patches %v, evidence %q: want region-b, the secondary primary.yaml and the region the step runs in", f.patches, ev)
	}
}

// TestVerdictArgs: the phase needs the status ConfigMap and both record files;
// it needs neither the variables document nor the zone.
func TestVerdictArgs(t *testing.T) {
	c := Config{Run: "1766203506", StatusNamespace: "catalyst", StatusName: "cutover-status"}
	a := phaseArgs{phase: "region-verdict", timeout: 10, failedRegions: "/work/f", ownFailures: "/work/o"}
	if !valid(c, a) {
		t.Error("region-verdict with the status ConfigMap and both files must be valid")
	}
	for name, mutate := range map[string]func(*Config, *phaseArgs){
		"no status namespace":         func(c *Config, _ *phaseArgs) { c.StatusNamespace = "" },
		"no status ConfigMap":         func(c *Config, _ *phaseArgs) { c.StatusName = "" },
		"no failed-regions file":      func(_ *Config, a *phaseArgs) { a.failedRegions = "" },
		"no own-region-failures file": func(_ *Config, a *phaseArgs) { a.ownFailures = "" },
	} {
		c2, a2 := c, a
		mutate(&c2, &a2)
		if valid(c2, a2) {
			t.Errorf("%s: must not be valid", name)
		}
	}
	if _, err := Main(context.Background(), []string{"--phase", "region-verdict", "--status-namespace", "catalyst", "--status-configmap", "cutover-status"}, &strings.Builder{}); err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
		t.Errorf("region-verdict without its files: err %v, want the usage", err)
	}
}
