package release

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestOnDemandTable: every line is a repository at its registry with a size
// above the limit and a reason, once, in order; any other repository is none.
func TestOnDemandTable(t *testing.T) {
	repository := regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(/[a-z0-9._-]+)+$`)
	var names []string
	for _, line := range strings.Split(strings.TrimSuffix(ondemandTable, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || !repository.MatchString(f[0]) || f[2] == "" || strings.Contains(f[0], "proxy-") {
			t.Fatalf("%q is not <repository at its origin> TAB <MiB> TAB <what it is>", line)
		}
		if n, err := strconv.Atoi(f[1]); err != nil || n <= OnDemandLimitMiB {
			t.Errorf("%s: %q is not above the limit of %d MiB", f[0], f[1], OnDemandLimitMiB)
		} else if got, ok := OnDemand(f[0]); !ok || got != n {
			t.Errorf("OnDemand(%s) = %d, %t", f[0], got, ok)
		}
		names = append(names, f[0])
	}
	if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("not sorted, or one twice: %q", names)
	}
	if _, ok := OnDemand("docker.io/library/busybox"); ok {
		t.Error("an image that is not in the table is fetched at its origin")
	}
}

// TestFetchIsValidated: fetch is absent or origin, and origin needs an image
// with a source and a size. Both fields survive Marshal and Parse.
func TestFetchIsValidated(t *testing.T) {
	rel := func(a Artifact) Release {
		a.Path, a.Digest = "proxy-ghcr/team/big", "sha256:"+strings.Repeat("a", 64)
		return Release{SchemaVersion: SchemaVersion, Version: "1.0.0", Channel: "stable", Kubernetes: Kubernetes{"v1.35.1", "v1.35.99"},
			Kit: Kit{"team/kit", "sha256:" + strings.Repeat("b", 64)}, Artifacts: []Artifact{a}}
	}
	good := Artifact{Kind: KindImage, Source: "ghcr.io", Fetch: FetchOrigin, SizeMiB: 900}
	b, err := Marshal(rel(good))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil || got.Artifacts[0].Fetch != FetchOrigin || got.Artifacts[0].SizeMiB != 900 {
		t.Errorf("%+v, %v", got, err)
	}
	for name, change := range map[string]func(*Artifact){
		"another word": func(a *Artifact) { a.Fetch = "parent" },
		"no source":    func(a *Artifact) { a.Source = "" },
		"no size":      func(a *Artifact) { a.SizeMiB = 0 },
		"no image":     func(a *Artifact) { a.Kind = KindChart },
	} {
		a := good
		change(&a)
		if _, err := Marshal(rel(a)); err == nil || !strings.Contains(err.Error(), "artifacts[0].fetch") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
