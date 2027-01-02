package releasesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
)

// TestCapabilityImages: a capability switched on after the cutover: when the region's registry lacks
// one of its images, the release the Sovereign runs is copied again with the
// capability on, from the origin or, for a candidate, from beside its kit;
// offline nothing is copied. Any failure is the run's failure, so the capability
// does not start.
func TestCapabilityImages(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const id = "20261201T000000Z-abcdef1"
	kit := "https://registry.origin.example/staging/" + id + "/catalyst-kit"
	origin := []string{"--from", "registry.origin.example", "--from-scheme", "https"}
	local := []string{"--to", "harbor.region.example", "--release-path", "openova-io/release", "--auth-file", "/mounted/config.json"}
	const state = "MODEL_PLANE_EMBEDDINGS=true,MODEL_PLANE_TRANSCRIPTION=false"
	on := []string{"--capabilities", state}
	online := slices.Concat([]string{"--version", "0.0.1"}, origin, local, on)
	fromKit := slices.Concat([]string{"--version", "0.0.1"}, origin, []string{"--candidate", id, "--candidate-kit", kit}, local, on)
	held := slices.Concat([]string{"--verify-only", "--version", "0.0.1"}, local, on)
	missing := errors.New("1 of the release's artifacts is missing")
	unpublished := fmt.Errorf("bom:0.0.1 %w", closure.ErrNoRelease)
	for name, tc := range map[string]struct {
		env    map[string]string
		args   []string
		errs   []error // of each copy
		copies [][]string
		ev     string
		err    string
	}{
		"nothing is missing": {copies: [][]string{held},
			ev: "the region's registry holds the release 0.0.1 with every capability that is switched on"},
		"online": {errs: []error{missing}, copies: [][]string{held, online},
			ev: "the region's registry holds the release 0.0.1 with every capability that is switched on"},
		"online, an image is refused": {errs: []error{missing, errors.New("the signature does not verify")}, copies: [][]string{held, online},
			err: "the signature does not verify"},
		"a candidate that is not published": {env: map[string]string{"RELEASE_VERSION": id, "CATALOG_URL": kit},
			errs: []error{missing, unpublished}, copies: [][]string{held, online, fromKit},
			ev: "the region's registry holds the release 0.0.1 with every capability that is switched on"},
		"a version that is not published": {env: map[string]string{"RELEASE_VERSION": "0.0.1", "CATALOG_URL": kit},
			errs: []error{missing, unpublished}, copies: [][]string{held, online}, err: "does not exist"},
		"offline": {env: map[string]string{"ORIGIN_REGISTRY_HOST": ""}, copies: [][]string{held},
			ev: "the region's registry holds the release 0.0.1 with every capability that is switched on"},
		"offline, an image is missing": {env: map[string]string{"ORIGIN_REGISTRY_HOST": "", "RELEASE_VERSION": id, "CATALOG_URL": kit},
			errs: []error{missing}, copies: [][]string{held}, err: "load the whole offline bundle of this release"},
		"the origin is still read": {env: map[string]string{"SOVEREIGN_CONSUME": "origin"},
			ev: "SOVEREIGN_CONSUME is origin"},
		"no running version": {env: map[string]string{"RELEASE_RUNNING_VERSION": ""}, err: "RELEASE_RUNNING_VERSION is empty"},
		"an argument":        {args: []string{"x"}, err: "usage: capability-images"},
		"no registry":        {env: map[string]string{"LOCAL_REGISTRY_HOST": ""}, err: "LOCAL_REGISTRY_HOST is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"SOVEREIGN_CONSUME": "local", "RELEASE_RUNNING_VERSION": "0.0.1", "RELEASE_CAPABILITIES": state}
			for _, m := range []map[string]string{registryEnv, tc.env} {
				for k, v := range m {
					env[k] = v
				}
			}
			var copies [][]string
			w := wiring{getenv: func(k string) string { return env[k] },
				copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
					copies = append(copies, args)
					if len(copies) <= len(tc.errs) {
						return nil, tc.errs[len(copies)-1]
					}
					return nil, nil
				},
				auth: "/mounted/config.json", chainFile: filepath.Join(t.TempDir(), "ca.crt")}
			ev, err := w.capabilityImages(context.Background(), tc.args, io.Discard)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("evidence %q err %v, want the error %q", ev, err, tc.err)
				}
			} else if err != nil || len(ev) != 1 || !strings.HasPrefix(ev[0], tc.ev) {
				t.Fatalf("evidence %q err %v, want %q", ev, err, tc.ev)
			}
			if !reflect.DeepEqual(copies, tc.copies) {
				t.Fatalf("copies %q, want %q", copies, tc.copies)
			}
		})
	}
}

// A release that release-sync copies, moves the channel to or verifies from
// offline media is judged by the same switches, or a capability that is off
// would hold up every later release.
func TestEveryCopyKnowsTheCapabilities(t *testing.T) {
	const state = "MODEL_PLANE_EMBEDDINGS=false"
	for _, origin := range []string{"registry.origin.example", ""} {
		env := map[string]string{"RELEASE_CAPABILITIES": state}
		for k, v := range registryEnv {
			env[k] = v
		}
		env["ORIGIN_REGISTRY_HOST"] = origin
		var copies [][]string
		w := wiring{getenv: func(k string) string { return env[k] }, chainFile: filepath.Join(t.TempDir(), "ca.crt"),
			copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
				copies = append(copies, args)
				return nil, nil
			}}
		cl, done, err := w.closure(context.Background(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(cl.Copy(context.Background(), "0.0.2", nil), cl.MoveChannel(context.Background(), "0.0.2", "stable", nil)); err != nil {
			t.Fatal(err)
		}
		done()
		if len(copies) != 2 {
			t.Fatalf("copies %q", copies)
		}
		for _, args := range copies {
			if i := slices.Index(args, "--capabilities"); i < 0 || args[i+1] != state {
				t.Errorf("with the origin %q closure-copy ran without the switches: %q", origin, args)
			}
		}
	}
}
