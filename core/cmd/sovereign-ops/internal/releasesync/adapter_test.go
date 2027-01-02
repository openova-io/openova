package releasesync

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"sigs.k8s.io/yaml"
)

var registryEnv = map[string]string{"ORIGIN_REGISTRY_HOST": "registry.origin.example", "ORIGIN_REGISTRY_SCHEME": "https",
	"LOCAL_REGISTRY_HOST": "harbor.region.example", "REGISTRY_PATH_RELEASE": "openova-io/release"}

func TestRegistryFlags(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	dir := t.TempDir()
	noChain := filepath.Join(dir, "no-chain", "ca.crt")
	flags, err := registryFlags(get(registryEnv), AuthFile, noChain, dir)
	if err != nil {
		t.Fatal(err)
	}
	want := flagSet{origin: []string{"--from", "registry.origin.example", "--from-scheme", "https"},
		local: []string{"--to", "harbor.region.example", "--release-path", "openova-io/release", "--auth-file", AuthFile},
		self:  []string{"--from", "harbor.region.example", "--from-scheme", "https"}}
	if !reflect.DeepEqual(flags, want) {
		t.Fatalf("flags %q", flags)
	}
	// The chain of the region's registry: trusted when the cutover wrote it,
	// for the region's registry as the target and as the source, and left out
	// while it is absent or empty (before the cutover).
	chain := filepath.Join(dir, "chain.crt")
	if err := os.WriteFile(chain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if flags, err := registryFlags(get(registryEnv), AuthFile, chain, dir); err != nil || !reflect.DeepEqual(flags, want) {
		t.Fatalf("empty chain: flags %q err %v", flags, err)
	}
	if err := os.WriteFile(chain, []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	chained := flagSet{origin: want.origin, local: append(slices.Clone(want.local), "--to-ca", chain),
		self: append(slices.Clone(want.self), "--from-ca", chain)}
	if flags, err := registryFlags(get(registryEnv), AuthFile, chain, dir); err != nil || !reflect.DeepEqual(flags, chained) {
		t.Fatalf("chain: flags %q err %v", flags, err)
	}
	if _, err := registryFlags(get(registryEnv), AuthFile, filepath.Join(chain, "ca.crt"), dir); err == nil {
		t.Fatal("a chain path under a file is not an error")
	}
	for _, k := range []string{"LOCAL_REGISTRY_HOST", "REGISTRY_PATH_RELEASE", "ORIGIN_REGISTRY_SCHEME"} {
		env := maps.Clone(registryEnv)
		env[k] = ""
		if _, err := registryFlags(get(env), AuthFile, noChain, dir); err == nil || !strings.Contains(err.Error(), k+" is empty") {
			t.Fatalf("without %s: %v", k, err)
		}
	}
	// Offline media: no origin, so no origin flag, and no origin scheme is
	// needed; the region's registry is named as before.
	env := maps.Clone(registryEnv)
	env["ORIGIN_REGISTRY_HOST"], env["ORIGIN_REGISTRY_SCHEME"] = "", ""
	env["ORIGIN_REGISTRY_CA_B64"] = "not base64!"
	if flags, err := registryFlags(get(env), AuthFile, noChain, dir); err != nil || !reflect.DeepEqual(flags, flagSet{local: want.local, self: want.self}) {
		t.Fatalf("offline: flags %q err %v", flags, err)
	}
	env = maps.Clone(registryEnv)
	env["ORIGIN_REGISTRY_CA_B64"] = base64.StdEncoding.EncodeToString([]byte("PEM"))
	flags, err = registryFlags(get(env), AuthFile, noChain, dir)
	ca := filepath.Join(dir, "origin-ca.pem")
	if err != nil || !reflect.DeepEqual(flags, flagSet{origin: append(want.origin, "--from-ca", ca), local: want.local, self: want.self}) {
		t.Fatalf("flags %q err %v", flags, err)
	}
	if b, err := os.ReadFile(filepath.Clean(ca)); err != nil || string(b) != "PEM" {
		t.Fatalf("CA file %q %v", b, err)
	}
	// The keys that say which registry an artifact of another registry is read at; the parent's projects are none.
	env = maps.Clone(registryEnv)
	env["REGISTRY_PROXY_PROJECTS_JSON"], env["ORIGIN_PROXY_ENDPOINTS_JSON"], env["REGISTRY_PATH_XPKG"] = `{"quay.io":"proxy-quay"}`, `{"quay.io":"https://p.example"}`, "proxy-xpkg"
	if flags, err = registryFlags(get(env), AuthFile, noChain, dir); err != nil || !slices.Equal(flags.origin, append(slices.Clone(want.origin),
		"--proxy-projects", `{"quay.io":"proxy-quay"}`, "--xpkg-path", "proxy-xpkg")) {
		t.Fatalf("with the registry rule: flags %q err %v", flags, err)
	}
	env["ORIGIN_REGISTRY_CA_B64"] = "not base64!"
	if _, err := registryFlags(get(env), AuthFile, noChain, dir); err == nil || !strings.Contains(err.Error(), "not base64") {
		t.Fatalf("bad CA: %v", err)
	}

	// The CronJob mounts AuthFile from the SecretProviderClass and ChainFile
	// from the key ca.crt of the optional Secret cutover-harbor-ca. Field names
	// match the manifests' keys case-insensitively.
	type podSpec struct {
		DNSPolicy  string
		Containers []struct {
			VolumeMounts []struct{ Name, MountPath string }
		}
		Volumes []struct {
			Name   string
			Secret struct {
				SecretName string
				Optional   bool
				Items      []struct{ Key, Path string }
			}
			CSI      struct{ VolumeAttributes map[string]string }
			EmptyDir *struct{ SizeLimit string }
		}
	}
	var cron struct {
		Spec struct {
			JobTemplate struct {
				Spec struct{ Template struct{ Spec podSpec } }
			}
		}
	}
	var spc struct {
		Metadata struct{ Name string }
		Spec     struct{ Parameters struct{ Objects string } }
	}
	tmpl := filepath.Join("..", "..", "..", "..", "..", "clusters", "_template", "release-sync")
	for f, v := range map[string]any{"cronjob.yaml": &cron, "secretproviderclass.yaml": &spc} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(tmpl, f)))
		if err == nil {
			err = yaml.Unmarshal(b, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var objects []struct{ ObjectName string }
	if err := yaml.Unmarshal([]byte(spc.Spec.Parameters.Objects), &objects); err != nil {
		t.Fatal(err)
	}
	pod := cron.Spec.JobTemplate.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("the CronJob has %d containers", len(pod.Containers))
	}
	mounted := map[string]string{}
	for _, m := range pod.Containers[0].VolumeMounts {
		for _, v := range pod.Volumes {
			switch {
			case v.Name != m.Name:
			case v.EmptyDir != nil:
				mounted[m.MountPath] = "an emptyDir of " + v.EmptyDir.SizeLimit
			case v.CSI.VolumeAttributes["secretProviderClass"] == spc.Metadata.Name:
				for _, o := range objects {
					mounted[filepath.Join(m.MountPath, o.ObjectName)] = "the SecretProviderClass"
				}
			case v.Secret.SecretName == "cutover-harbor-ca" && v.Secret.Optional:
				for _, it := range v.Secret.Items {
					if it.Key == "ca.crt" {
						mounted[filepath.Join(m.MountPath, it.Path)] = "cutover-harbor-ca"
					}
				}
			case v.Secret.SecretName == "${REGISTRY_PULL_SECRET:=ghcr-pull}" && v.Secret.Optional:
				for _, it := range v.Secret.Items {
					if it.Key == ".dockerconfigjson" {
						mounted[filepath.Join(m.MountPath, it.Path)] = "the pull login"
					}
				}
			}
		}
	}
	if mounted[AuthFile] != "the SecretProviderClass" || mounted[ChainFile] != "cutover-harbor-ca" {
		t.Fatalf("the CronJob mounts %v; want %s from the SecretProviderClass and %s from cutover-harbor-ca", mounted, AuthFile, ChainFile)
	}
	// An added region reads the writer region's registry with its pull login and
	// its node's resolvers (fill.go).
	if mounted[WriterAuthFile] != "the pull login" || pod.DNSPolicy != "${RELEASE_SYNC_DNS_POLICY:=ClusterFirst}" {
		t.Fatalf("the CronJob mounts %v with the dnsPolicy %q; want the pull login at %s", mounted, pod.DNSPolicy, WriterAuthFile)
	}
	// The mark is the object MarkFilled patches, made once and never written back by Flux.
	var mark struct {
		Kind     string
		Metadata struct {
			Name, Namespace string
			Annotations     map[string]string
		}
		Data map[string]string
	}
	b, err := os.ReadFile(filepath.Clean(filepath.Join(tmpl, "registry-filled.yaml")))
	if err == nil {
		err = yaml.Unmarshal(b, &mark)
	}
	if _, held := mark.Data[markKey]; err != nil || mark.Kind != "ConfigMap" || !held || mark.Metadata.Annotations["kustomize.toolkit.fluxcd.io/ssa"] != "IfNotPresent" ||
		markPath != "/api/v1/namespaces/"+mark.Metadata.Namespace+"/configmaps/"+mark.Metadata.Name {
		t.Fatalf("registry-filled.yaml %+v (%v) is not the mark %s with the key %s", mark, err, markPath, markKey)
	}
	// The blobs of a copy land in TMPDIR: a bounded emptyDir, so a run never
	// fills the node's disk.
	if mounted["/tmp"] != "an emptyDir of 8Gi" {
		t.Fatalf("the CronJob's /tmp is %q, want an emptyDir of 8Gi", mounted["/tmp"])
	}
}

func TestRegistryClosure(t *testing.T) {
	var reads, copies [][]string
	var readErr error
	log := &bytes.Buffer{}
	r := registryClosure{flags: flagSet{origin: []string{"--from", "o"}, local: []string{"--to", "l"}, self: []string{"--from", "l"}}, log: log,
		read: func(_ context.Context, args []string, _ io.Writer) (*release.Release, error) {
			reads = append(reads, args)
			if readErr != nil {
				return nil, readErr
			}
			return rel002(), nil
		},
		copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			copies = append(copies, args)
			if len(copies) == 2 {
				return []string{"verified 2 artifacts"}, errors.New("tag failed")
			}
			return []string{"copied 2 artifacts"}, nil
		}}
	if rel, err := r.Read(context.Background(), "edge"); err != nil || rel.Version != "0.0.2" {
		t.Fatal(rel, err)
	}
	if err := r.Copy(context.Background(), "0.0.2", []string{"linux/amd64", "linux/arm64"}); err != nil {
		t.Fatal(err)
	}
	if err := r.MoveChannel(context.Background(), "0.0.2", "edge", []string{"linux/arm64"}); err == nil || err.Error() != "tag failed" {
		t.Fatalf("the copy's error is lost: %v", err)
	}
	// Local reads the region's own tag: present, absent (the tag does not
	// exist) and unreadable (an error, never absent).
	if v, ok, err := r.Local(context.Background(), "edge"); v != "0.0.2" || !ok || err != nil {
		t.Fatalf("present: %q %v %v", v, ok, err)
	}
	readErr = fmt.Errorf("l/openova-io/release/bom:edge %w: the release is not on l", closure.ErrNoRelease)
	if v, ok, err := r.Local(context.Background(), "edge"); v != "" || ok || err != nil {
		t.Fatalf("absent: %q %v %v", v, ok, err)
	}
	readErr = errors.New("the signature does not verify")
	if v, ok, err := r.Local(context.Background(), "edge"); v != "" || ok || !errors.Is(err, readErr) ||
		err.Error() != "the channel tag edge of the region's registry: the signature does not verify" {
		t.Fatalf("unreadable: %q %v %v", v, ok, err)
	}
	// The region's own tag is read on the region's registry alone:
	// closure-copy refuses --verify-only beside --from.
	local := []string{"--verify-only", "--channel", "edge", "--to", "l"}
	if want := [][]string{{"--channel", "edge", "--from", "o", "--to", "l"}, local, local, local}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads %q", reads)
	}
	if want := [][]string{{"--version", "0.0.2", "--from", "o", "--to", "l", "--node-platforms", "linux/amd64,linux/arm64"},
		{"--version", "0.0.2", "--set-channel", "edge", "--from", "o", "--to", "l", "--node-platforms", "linux/arm64"}}; !reflect.DeepEqual(copies, want) {
		t.Fatalf("copies %q", copies)
	}
	if want := "release-sync: closure-copy: copied 2 artifacts\nrelease-sync: closure-copy: verified 2 artifacts\n"; log.String() != want {
		t.Fatalf("log %q", log.String())
	}
	if want := (flagSet{origin: []string{"--from", "o"}, local: []string{"--to", "l"}, self: []string{"--from", "l"}}); !reflect.DeepEqual(r.flags, want) {
		t.Fatalf("a call changed the shared flags: %q", r.flags)
	}
}

// Offline, without an origin, a run reads the releases a bundle loaded into
// the region's registry: the highest of the channel, never one that cannot be
// verified; it verifies instead of copying and moves the tag from the region's
// registry itself.
func TestRegistryClosureOffline(t *testing.T) {
	byVersion := map[string]*release.Release{}
	for _, c := range []struct{ v, channel string }{{"0.0.1", "stable"}, {"0.0.2", "stable"}, {"0.0.3", "edge"}, {"0.0.10-rc.1", "candidate"}} {
		r := rel002()
		r.Version, r.Channel = c.v, c.channel
		byVersion[c.v] = r
	}
	var reads, copies, lists [][]string
	var tags []string
	var tagsErr error
	unverified := map[string]bool{}
	r := registryClosure{flags: flagSet{local: []string{"--to", "l"}, self: []string{"--from", "l"}}, log: io.Discard,
		read: func(_ context.Context, args []string, _ io.Writer) (*release.Release, error) {
			reads = append(reads, args)
			v := args[2]
			if unverified[v] {
				return nil, errors.New("the signature does not verify")
			}
			if rel := byVersion[v]; rel != nil && args[1] == "--version" {
				return rel, nil
			}
			return nil, fmt.Errorf("bom:%s %w", v, closure.ErrNoRelease)
		},
		copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			copies = append(copies, args)
			return nil, nil
		},
		tags: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			lists = append(lists, args)
			return tags, tagsErr
		}}
	ctx := context.Background()
	verify := func(v string) []string { return []string{"--verify-only", "--version", v, "--to", "l"} }

	tags = []string{"stable", "0.0.1", "0.0.3", "sha256-" + strings.Repeat("a", 64) + ".sig", "0.0.2", "20261201T000000Z-abcdef1", "0.0.10-rc.1"}
	rel, err := r.Read(ctx, "stable")
	if err != nil || rel.Version != "0.0.2" {
		t.Fatalf("stable: %v %v", rel, err)
	}
	if want := [][]string{verify("0.0.10-rc.1"), verify("0.0.3"), verify("0.0.2")}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads %q", reads)
	}
	if want := [][]string{{"--to", "l"}}; !reflect.DeepEqual(lists, want) {
		t.Fatalf("tag lists %q", lists)
	}

	reads = nil
	if rel, err := r.Read(ctx, "edge"); err != nil || rel.Version != "0.0.3" {
		t.Fatalf("edge: %v %v", rel, err)
	}
	if _, err := r.Read(ctx, "nightly"); !errors.Is(err, closure.ErrNoRelease) || err.Error() != "the region's registry holds no release of the channel nightly: "+closure.ErrNoRelease.Error() {
		t.Fatalf("no release of the channel: %v", err)
	}
	tags = []string{"stable", "candidate"}
	if _, err := r.Read(ctx, "stable"); !errors.Is(err, closure.ErrNoRelease) {
		t.Fatalf("no release loaded: %v", err)
	}

	// A release that does not verify stops the run: an older one is never
	// taken in its place.
	tags = []string{"0.0.1", "0.0.2"}
	unverified["0.0.2"] = true
	reads = nil
	if rel, err := r.Read(ctx, "stable"); rel != nil || err == nil || errors.Is(err, closure.ErrNoRelease) ||
		err.Error() != "the release 0.0.2 of the region's registry: the signature does not verify" {
		t.Fatalf("unverified: %v %v", rel, err)
	}
	if want := [][]string{verify("0.0.2")}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads %q", reads)
	}
	// A listed release whose bill the registry does not serve cannot be read:
	// an error, never the closure.ErrNoRelease Run takes for no bundle loaded.
	tags = []string{"0.0.1", "0.0.4"}
	reads = nil
	if rel, err := r.Read(ctx, "stable"); rel != nil || err == nil || errors.Is(err, closure.ErrNoRelease) ||
		err.Error() != "the release 0.0.4 the region's registry lists cannot be read: bom:0.0.4 "+closure.ErrNoRelease.Error() {
		t.Fatalf("listed and unreadable: %v %v", rel, err)
	}
	if want := [][]string{verify("0.0.4")}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads %q", reads)
	}
	tagsErr = ops.Transient(errors.New("GET tags/list: HTTP 503"))
	if _, err := r.Read(ctx, "stable"); !errors.Is(err, ops.ErrTransient) || errors.Is(err, closure.ErrNoRelease) ||
		!strings.HasPrefix(err.Error(), "the releases of the region's registry: ") {
		t.Fatalf("tags: %v", err)
	}

	if err := r.Copy(ctx, "0.0.2", []string{"linux/arm64"}); err != nil {
		t.Fatal(err)
	}
	if err := r.MoveChannel(ctx, "0.0.2", "stable", nil); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{append(verify("0.0.2"), "--node-platforms", "linux/arm64"), {"--version", "0.0.2", "--set-channel", "stable", "--from", "l", "--to", "l"}}; !reflect.DeepEqual(copies, want) {
		t.Fatalf("copies %q", copies)
	}
}

func TestNodes(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
		want       []Node
		err        string
		transient  bool
	}{
		{"two nodes", `{"items":[{"metadata":{"name":"a"},"status":{"nodeInfo":{"kubeletVersion":"v1.31.4+k3s1","operatingSystem":"linux","architecture":"arm64"}}},` +
			`{"metadata":{"name":"b"},"status":{"nodeInfo":{"kubeletVersion":"v1.31.5+k3s1"}}}]}`, 200,
			[]Node{{"a", "v1.31.4+k3s1", "linux/arm64"}, {"b", "v1.31.5+k3s1", ""}}, "", false},
		{"no node", `{"items":[]}`, 200, nil, "lists no node", false},
		{"not found", `{"message":"the server could not find the requested resource"}`, 404, nil, "HTTP 404 the server could not find", false},
		{"forbidden", `{"message":"nodes is forbidden"}`, 403, nil, "HTTP 403 nodes is forbidden", false},
		{"unavailable", ``, 503, nil, "HTTP 503", true},
		{"throttled", ``, 429, nil, "HTTP 429", true},
		{"not JSON", `<html>`, 200, nil, "invalid character", false},
		{"too large", `{"items":[` + strings.Repeat(" ", nodeListLimit) + `]}`, 200, nil, "larger than", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/nodes" || r.Header.Get("Authorization") != "Bearer tok" {
					http.Error(w, "unexpected", http.StatusTeapot)
					return
				}
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			a := &apiServer{base: srv.URL, token: "tok", client: srv.Client()}
			got, err := a.Nodes(context.Background())
			if tc.err == "" {
				if err != nil || !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("nodes %v err %v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) || got != nil {
				t.Fatalf("nodes %v err %v, want %q", got, err, tc.err)
			}
			if errors.Is(err, ops.ErrTransient) != tc.transient {
				t.Fatalf("transient %v for %v", !tc.transient, err)
			}
		})
	}
	a := &apiServer{base: "https://127.0.0.1:1", token: "tok", client: http.DefaultClient}
	if _, err := a.Nodes(context.Background()); !errors.Is(err, ops.ErrTransient) {
		t.Fatalf("an unreachable API server: %v", err)
	}
}

func TestMainWiring(t *testing.T) {
	ctx := context.Background()
	if _, err := Main(ctx, []string{"--channel", "stable"}, io.Discard); err == nil || err.Error() != "usage: release-sync" {
		t.Fatalf("arguments: %v", err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	for k, v := range registryEnv {
		t.Setenv(k, v)
	}
	t.Setenv("RELEASE_CHANNEL", "stable")
	t.Setenv("RELEASE_AUTO", "true")
	t.Setenv("RELEASE_RUNNING_VERSION", "0.0.1")

	t.Setenv("SOVEREIGN_CONSUME", "origin")
	if ev, err := Main(ctx, nil, io.Discard); err != nil || len(ev) != 1 || !strings.Contains(ev[0], "SOVEREIGN_CONSUME is origin") {
		t.Fatalf("origin: %q %v", ev, err)
	}
	t.Setenv("SOVEREIGN_CONSUME", "elsewhere")
	if _, err := Main(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "SOVEREIGN_CONSUME") {
		t.Fatalf("unknown consume: %v", err)
	}
	t.Setenv("SOVEREIGN_CONSUME", "local")
	t.Setenv("LOCAL_REGISTRY_HOST", "")
	if _, err := Main(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "LOCAL_REGISTRY_HOST is empty") {
		t.Fatalf("no local registry: %v", err)
	}
	t.Setenv("LOCAL_REGISTRY_HOST", registryEnv["LOCAL_REGISTRY_HOST"])
	if _, err := Main(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod of the region's cluster") {
		t.Fatalf("outside a cluster: %v", err)
	}
	t.Setenv("ORIGIN_REGISTRY_SCHEME", "")
	if _, err := Main(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "ORIGIN_REGISTRY_SCHEME is empty") {
		t.Fatalf("an origin without a scheme: %v", err)
	}
	// Offline media: no origin is a run on the region's registry alone, not
	// an idle one.
	t.Setenv("ORIGIN_REGISTRY_HOST", "")
	if _, err := Main(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod of the region's cluster") {
		t.Fatalf("no origin: %v", err)
	}
}

// The CronJob's wiring: the process environment, the Pod's cluster, the
// reader and the copier of closure-copy and the mounted files; and a run
// hands each of them on, the flags of the variables to every call.
func TestRunWiring(t *testing.T) {
	ptr := func(f any) uintptr { return reflect.ValueOf(f).Pointer() }
	if ptr(production.getenv) != ptr(os.Getenv) || ptr(production.cluster) != ptr(regionCluster) ||
		ptr(production.read) != ptr(closure.ReadRelease) || ptr(production.copy) != ptr(closure.Main) ||
		ptr(production.tags) != ptr(closure.ReleaseTags) || production.auth != AuthFile || production.chainFile != ChainFile || production.writerAuth != WriterAuthFile {
		t.Fatalf("the production wiring is not the CronJob's: %+v", production)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if k, err := regionCluster(); k != nil || err == nil {
		t.Fatalf("outside a cluster: %v %v", k, err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	env := map[string]string{"SOVEREIGN_CONSUME": "local", "RELEASE_CHANNEL": "stable", "RELEASE_AUTO": "true", "RELEASE_RUNNING_VERSION": "0.0.1"}
	for k, v := range registryEnv {
		env[k] = v
	}
	var reads, copies, lists [][]string
	nodes := cluster()
	w := wiring{getenv: func(k string) string { return env[k] },
		cluster: func() (Region, error) { return region{Cluster: nodes}, nil },
		read: func(_ context.Context, args []string, _ io.Writer) (*release.Release, error) {
			reads = append(reads, args)
			if args[0] == "--verify-only" && args[1] == "--channel" {
				return nil, fmt.Errorf("bom:stable %w", closure.ErrNoRelease)
			}
			rel := rel002()
			if args[1] == "--version" && args[2] == "0.0.3" {
				rel.Version, rel.Channel = "0.0.3", "edge"
			}
			return rel, nil
		},
		copy: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			copies = append(copies, args)
			return nil, nil
		},
		tags: func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
			lists = append(lists, args)
			return []string{"stable", "0.0.1", "0.0.3", "0.0.2", "20261201T000000Z-abcdef1"}, nil
		},
		auth: "/mounted/config.json", chainFile: filepath.Join(t.TempDir(), "ca.crt")}
	ev, err := w.main(context.Background(), nil, io.Discard)
	if err != nil || len(ev) != 2 || !strings.Contains(ev[1], "moved the channel tag stable of the region's registry to the release 0.0.2") {
		t.Fatalf("evidence %q err %v", ev, err)
	}
	origin := []string{"--from", "registry.origin.example", "--from-scheme", "https"}
	local := []string{"--to", "harbor.region.example", "--release-path", "openova-io/release", "--auth-file", "/mounted/config.json"}
	with := func(lead []string, sets ...[]string) []string {
		return slices.Concat(append([][]string{lead}, sets...)...)
	}
	if want := [][]string{with([]string{"--channel", "stable"}, origin, local), with([]string{"--verify-only", "--channel", "stable"}, local)}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads %q", reads)
	}
	if want := [][]string{with([]string{"--version", "0.0.2"}, origin, local), with([]string{"--version", "0.0.2", "--set-channel", "stable"}, origin, local)}; !reflect.DeepEqual(copies, want) {
		t.Fatalf("copies %q", copies)
	}
	if nodes.reads != 1 || lists != nil {
		t.Fatalf("the cluster's nodes were read %d times, the tags listed %q", nodes.reads, lists)
	}

	// Offline media: the release comes from the region's registry, where a
	// bundle loaded it, and the channel tag moves there without an origin.
	env["ORIGIN_REGISTRY_HOST"], env["ORIGIN_REGISTRY_SCHEME"] = "", ""
	reads, copies = nil, nil
	ev, err = w.main(context.Background(), nil, io.Discard)
	if err != nil || len(ev) != 2 || ev[0] != "verified the release 0.0.2 of the channel stable, which an offline bundle loaded, in the region's registry" ||
		!strings.Contains(ev[1], "moved the channel tag stable of the region's registry to the release 0.0.2") {
		t.Fatalf("offline evidence %q err %v", ev, err)
	}
	if want := [][]string{local}; !reflect.DeepEqual(lists, want) {
		t.Fatalf("tag lists %q", lists)
	}
	if want := [][]string{with([]string{"--verify-only", "--version", "0.0.3"}, local), with([]string{"--verify-only", "--version", "0.0.2"}, local),
		with([]string{"--verify-only", "--channel", "stable"}, local)}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("offline reads %q", reads)
	}
	self := []string{"--from", "harbor.region.example", "--from-scheme", "https"}
	if want := [][]string{with([]string{"--verify-only", "--version", "0.0.2"}, local), with([]string{"--version", "0.0.2", "--set-channel", "stable"}, self, local)}; !reflect.DeepEqual(copies, want) {
		t.Fatalf("offline copies %q", copies)
	}
	w.cluster = func() (Region, error) { return nil, errors.New("no cluster") }
	if _, err := w.main(context.Background(), nil, io.Discard); err == nil || err.Error() != "no cluster" {
		t.Fatalf("a cluster that cannot be reached: %v", err)
	}
}
