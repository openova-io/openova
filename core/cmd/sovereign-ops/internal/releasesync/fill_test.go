package releasesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// region is a region's cluster without an API server.
type region struct {
	Cluster
	gateway         string
	filled          *bool
	steps           *[]string
	markErr, askErr error
}

func (r region) Gateway(context.Context) (string, error) {
	if r.gateway == "" {
		return "", ops.Transient(errors.New("no address yet"))
	}
	return r.gateway, nil
}
func (r region) Filled(context.Context) (bool, error) { return *r.filled, r.askErr }
func (r region) MarkFilled(context.Context) error {
	if r.markErr != nil {
		return r.markErr
	}
	*r.steps = append(*r.steps, "mark")
	*r.filled = true
	return nil
}

// filling is an added region: own and writer are the versions by reference that
// each of the two registries of the one name holds, told apart by --to-dial.
type filling struct {
	env          map[string]string
	own, writer  map[string]string
	steps        []string
	filled       bool
	copyErr      error
	region       region
	w            wiring
	copies, asks [][]string
}

func newFilling(t *testing.T) *filling {
	t.Setenv("TMPDIR", t.TempDir())
	f := &filling{own: map[string]string{}, writer: map[string]string{"0.0.1": "0.0.1", "stable": "0.0.1"},
		env: map[string]string{"SOVEREIGN_CONSUME": "local", "RELEASE_CHANNEL": "stable", "RELEASE_AUTO": "true",
			"RELEASE_RUNNING_VERSION": "0.0.1", fillKey: "true", "LOCAL_REGISTRY_HOST": "harbor.sov.example",
			"REGISTRY_PATH_RELEASE": "openova-io/release", "RELEASE_CAPABILITIES": "A=true"}}
	f.region = region{Cluster: cluster(), gateway: "203.0.113.7", filled: &f.filled, steps: &f.steps}
	value := func(args []string, name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	f.w = wiring{getenv: func(k string) string { return f.env[k] },
		cluster: func() (Region, error) { return f.region, nil },
		read: func(_ context.Context, args []string, _ io.Writer) (*release.Release, error) {
			f.asks = append(f.asks, args)
			held := f.writer
			if args[0] == "--verify-only" {
				held = f.own
			}
			v, ok := held[value(args, "--version")+value(args, "--channel")]
			if !ok {
				return nil, fmt.Errorf("bom %w", closure.ErrNoRelease)
			}
			rel := rel002()
			rel.Version = v
			return rel, nil
		},
		copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			f.copies = append(f.copies, args)
			if f.copyErr != nil {
				return nil, f.copyErr
			}
			v := value(args, "--version")
			f.steps = append(f.steps, "copy "+v+" "+value(args, "--set-channel"))
			f.own[v] = v
			if ch := value(args, "--set-channel"); ch != "" {
				f.own[ch] = v
			}
			return nil, nil
		},
		tags: func(context.Context, []string, io.Writer) ([]string, error) {
			return nil, errors.New("a region that is filled has a source and is never offline")
		},
		auth: "/own/config.json", writerAuth: "/writer/config.json", chainFile: filepath.Join(t.TempDir(), "ca.crt")}
	return f
}

// The release that runs comes first, with the origin's channel tag, and the
// mark last; a second run finds it and copies nothing.
func TestFillBringsTheRunningReleaseAndThenMarks(t *testing.T) {
	f := newFilling(t)
	ev, err := f.w.main(context.Background(), nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"copy 0.0.1 ", "copy 0.0.1 stable", "mark"}; !reflect.DeepEqual(f.steps, want) {
		t.Fatalf("steps %q, evidence %q", f.steps, ev)
	}
	from := []string{"--from", "harbor.sov.example", "--from-scheme", "https"}
	to := []string{"--to", "harbor.sov.example", "--to-dial", "203.0.113.7:443", "--to-auth-file", "/own/config.json",
		"--auth-file", "/writer/config.json", "--release-path", "openova-io/release"}
	if got, want := f.copies[0], slices.Concat([]string{"--version", "0.0.1"}, from, to, []string{"--capabilities", "A=true"}); !reflect.DeepEqual(got[:len(want)], want) ||
		(len(got) != len(want) && got[len(want)] != "--node-platforms") {
		t.Fatalf("the copy ran with %q", got)
	}
	f.steps = nil
	if _, err := f.w.main(context.Background(), nil, io.Discard); err != nil || f.steps != nil {
		t.Fatalf("the second run did %q: %v", f.steps, err)
	}
}

// A copy that fails leaves the region's nodes at the writer region's registry;
// the next run goes on. A failed mark is an error and is written by the next.
func TestFillMarksOnlyAWholeRelease(t *testing.T) {
	f := newFilling(t)
	f.copyErr = ops.Transient(errors.New("the writer does not answer"))
	if _, err := f.w.main(context.Background(), nil, io.Discard); !errors.Is(err, ops.ErrTransient) || f.filled || len(f.copies) != 1 {
		t.Fatalf("filled %v after %q: %v", f.filled, f.copies, err)
	}
	f.copyErr = nil
	// The bill alone is no proof while the mark is missing: the copy checks all.
	f.own["0.0.1"] = "0.0.1"
	f.region.markErr = errors.New("HTTP 403")
	if _, err := f.w.main(context.Background(), nil, io.Discard); err == nil || f.filled || !slices.Contains(f.steps, "copy 0.0.1 ") {
		t.Fatalf("filled %v, steps %q: %v", f.filled, f.steps, err)
	}
	f.region.markErr = nil
	if _, err := f.w.main(context.Background(), nil, io.Discard); err != nil || !f.filled {
		t.Fatalf("filled %v: %v", f.filled, err)
	}
	// A registry that lost the release after the mark gets it again.
	f.own, f.steps = map[string]string{}, nil
	if _, err := f.w.main(context.Background(), nil, io.Discard); err != nil || !reflect.DeepEqual(f.steps, []string{"copy 0.0.1 ", "copy 0.0.1 stable"}) {
		t.Fatalf("steps %q: %v", f.steps, err)
	}
}

// A newer release of the writer region is taken after the one that runs, and
// the channel tag is never set to another release than the writer's.
func TestFillThenTheWritersNewerRelease(t *testing.T) {
	f := newFilling(t)
	f.writer["0.0.2"], f.writer["stable"] = "0.0.2", "0.0.2"
	f.env["RELEASE_AUTO"] = "false"
	ev, err := f.w.main(context.Background(), nil, io.Discard)
	if err != nil || !f.filled || f.steps[0] != "copy 0.0.1 " || f.steps[1] != "mark" {
		t.Fatalf("steps %q, evidence %q: %v", f.steps, ev, err)
	}
	if v, ok := f.own["stable"]; ok {
		t.Fatalf("the channel tag names %s", v)
	}
	f.env["RELEASE_AUTO"] = "true"
	if _, err := f.w.main(context.Background(), nil, io.Discard); err != nil || f.own["stable"] != "0.0.2" {
		t.Fatalf("own %q: %v", f.own, err)
	}
}

func TestFillRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change    func(*filling)
		want      string
		transient bool
	}{
		"no address":         {func(f *filling) { f.region.gateway = "" }, "no address yet", true},
		"no running version": {func(f *filling) { f.env["RELEASE_RUNNING_VERSION"] = "" }, "RELEASE_RUNNING_VERSION is empty", false},
		"an origin as well": {func(f *filling) {
			f.env["ORIGIN_REGISTRY_HOST"], f.env["ORIGIN_REGISTRY_SCHEME"] = "registry.origin.example", "https"
		}, "filled from one source", false},
		"the mark unread":       {func(f *filling) { f.region.askErr = errors.New("HTTP 403") }, "HTTP 403", false},
		"the writer has it not": {func(f *filling) { f.copyErr = fmt.Errorf("bom %w", closure.ErrNoRelease) }, "not whole", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFilling(t)
			tc.change(f)
			_, err := f.w.main(context.Background(), nil, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ops.ErrTransient) != tc.transient || f.filled {
				t.Fatalf("filled %v: %v", f.filled, err)
			}
		})
	}
	// Elsewhere nothing of this is asked or changed.
	f := newFilling(t)
	maps.Copy(f.env, map[string]string{fillKey: "false", "ORIGIN_REGISTRY_HOST": "registry.origin.example", "ORIGIN_REGISTRY_SCHEME": "https"})
	f.region.gateway = ""
	if _, err := f.w.main(context.Background(), nil, io.Discard); err != nil || f.filled || slices.Contains(slices.Concat(f.copies...), "--to-dial") {
		t.Fatalf("filled %v, copies %q: %v", f.filled, f.copies, err)
	}
}

// With a chain of the registry both sides trust it, and a capability that is
// switched on later takes its images from the writer region as well.
func TestFillFlagsReachEverySubcommand(t *testing.T) {
	f := newFilling(t)
	if err := os.WriteFile(f.w.chainFile, []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	verify := true
	copied := f.w.copy
	f.w.copy = func(ctx context.Context, args []string, log io.Writer) ([]string, error) {
		if verify {
			verify = false
			return nil, errors.New("an image is missing")
		}
		return copied(ctx, args, log)
	}
	if _, err := f.w.capabilityImages(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(f.copies[0], " ")
	for _, want := range []string{"--from harbor.sov.example --from-scheme https --from-ca " + f.w.chainFile, "--to-dial 203.0.113.7:443", "--to-ca " + f.w.chainFile} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in %q", want, got)
		}
	}
}

func TestTheRegionsOwnGatewayAndMark(t *testing.T) {
	var data map[string]string
	ingress, code := `[{"hostname":"x"},{"ip":"203.0.113.9"}]`, 200
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "{}", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(code)
		switch {
		case r.Method == "GET" && r.URL.Path == gatewayPath:
			_, _ = io.WriteString(w, `{"spec":{"clusterIP":"10.0.0.1"},"status":{"loadBalancer":{"ingress":`+ingress+`}}}`)
		case r.Method == "PATCH" && r.URL.Path == markPath && r.Header.Get("Content-Type") == "application/merge-patch+json":
			var in struct{ Data map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			data = in.Data
			_, _ = io.WriteString(w, `{}`)
		case r.Method == "GET" && r.URL.Path == markPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		default:
			t.Errorf("%s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	a := &apiServer{base: srv.URL, token: "tok", client: srv.Client()}
	if ip, err := a.Gateway(ctx); err != nil || ip != "203.0.113.9" {
		t.Fatalf("gateway %q: %v", ip, err)
	}
	ingress = `null`
	if ip, err := a.Gateway(ctx); ip != "" || !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("a gateway without an address: %q %v", ip, err)
	}
	data = map[string]string{markKey: "{}\n"}
	if ok, err := a.Filled(ctx); ok || err != nil {
		t.Fatalf("filled before the mark: %v %v", ok, err)
	}
	if err := a.MarkFilled(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.Filled(ctx); !ok || err != nil {
		t.Fatalf("not filled after the mark: %v %v", ok, err)
	}
	code = 403
	if err := a.MarkFilled(ctx); err == nil || !strings.Contains(err.Error(), "PATCH "+markPath+": HTTP 403") {
		t.Fatalf("a refused mark: %v", err)
	}
	code = 503
	if _, err := a.Filled(ctx); !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("an API server that is not there: %v", err)
	}
}
