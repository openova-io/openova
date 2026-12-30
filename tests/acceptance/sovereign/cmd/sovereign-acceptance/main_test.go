package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/suite"
)

// The subcommand waf-proof runs the firewall proof once, in the region its
// flag or ACCEPT_REGION_A names, and its exit code says whether it failed.
func TestDispatchWAFProof(t *testing.T) {
	defer func(p func(context.Context, string, io.Writer) error) { proveWAFs = p }(proveWAFs)
	for name, c := range map[string]struct {
		args       []string
		env        string
		err        error
		want       int
		wantRegion string // "": the proof must not run
	}{
		"the region of the flag":        {[]string{"waf-proof", "--region", "hw307-b"}, "hw307-a", nil, 0, "hw307-b"},
		"the region of the environment": {[]string{"waf-proof"}, "hw307-a", nil, 0, "hw307-a"},
		"no region: self":               {[]string{"waf-proof"}, "", nil, 0, "self"},
		"a status not written":          {[]string{"waf-proof"}, "hw307-a", errors.New("web/edge: the status was not written"), 1, "hw307-a"},
		"an unknown flag":               {[]string{"waf-proof", "--force"}, "", nil, 2, ""},
		"an unknown subcommand":         {[]string{"prove"}, "", nil, 2, ""},
		"no subcommand":                 {nil, "", nil, 2, ""},
	} {
		t.Setenv("ACCEPT_REGION_A", c.env)
		region := ""
		proveWAFs = func(ctx context.Context, r string, out io.Writer) error {
			if ctx == nil || out == nil {
				t.Errorf("%s: no context or log", name)
			}
			region = r
			return c.err
		}
		if got := dispatch(c.args); got != c.want || region != c.wantRegion {
			t.Errorf("%s: exit code %d in region %q, want %d in %q", name, got, region, c.want, c.wantRegion)
		}
	}
}

// The subcommand outside-addresses exits 0 when every region has an address
// and 2, not the 1 of a FAIL, when one has none.
func TestDispatchOutsideAddresses(t *testing.T) {
	file := func(kind string) string {
		path := filepath.Join(t.TempDir(), "a.json")
		nodes := `{"items": [{"metadata": {"labels": {"catalyst.openova.io/role": "control-plane"}}, "status": {"addresses": [{"type": "` + kind + `", "address": "192.0.2.7"}]}}]}`
		if err := os.WriteFile(path, []byte(nodes), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, c := range map[string]struct {
		args []string
		want int
	}{
		"an address":       {[]string{"outside-addresses", file("ExternalIP")}, 0},
		"no address":       {[]string{"outside-addresses", file("InternalIP")}, 2},
		"no file is named": {[]string{"outside-addresses"}, 2},
	} {
		if got := dispatch(c.args); got != c.want {
			t.Errorf("%s: exit code %d, want %d", name, got, c.want)
		}
	}
}

// A run that is NOT-MEASURED has an exit code of its own, apart from a FAIL.
func TestExitCode(t *testing.T) {
	for name, c := range map[string]struct {
		res  *suite.Run
		err  error
		want int
	}{
		"PASS":                  {&suite.Run{Result: suite.Pass}, nil, 0},
		"FAIL":                  {&suite.Run{Result: suite.Fail}, nil, 1},
		"a manifest that fails": {nil, fmt.Errorf("x: %w", suite.ErrManifest), 2},
		"a harness error":       {&suite.Run{Result: suite.Fail}, errors.New("record: disk full"), 3},
		"NOT-MEASURED":          {&suite.Run{Result: suite.NotMeasured}, nil, 4},
	} {
		if got := exitCode(c.res, c.err); got != c.want {
			t.Errorf("%s: exit code %d, want %d", name, got, c.want)
		}
	}
}
