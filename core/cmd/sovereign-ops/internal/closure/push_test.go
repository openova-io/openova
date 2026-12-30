package closure

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// pushRun is one pod of the CronJob pack-push: its environment and its mounts.
type pushRun struct {
	env             map[string]string
	gitDir, regFile string
}

func (p pushRun) run() ([]string, error) {
	return packPush(context.Background(), func(k string) string { return p.env[k] }, p.gitDir, p.regFile, io.Discard)
}

// newPushRun is a Sovereign that is not cut over: it consumes the origin.
func newPushRun(t *testing.T, x *fixture, gitURL string) pushRun {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	ca, err := os.ReadFile(x.origin.ca)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, v := range map[string]string{"username": "gitea_admin", "password": "pw"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return pushRun{gitDir: dir, regFile: filepath.Join(dir, "absent.json"), env: map[string]string{
		"RELEASE_RUNNING_VERSION": version, "GITOPS_REVISION": "v" + version,
		"GITOPS_REPO_URL": gitURL + "/openova/provider-pack", "PROVIDER_OVERLAY_PATH": "./clusters/_template/providers/local",
		"REGISTRY_PATH_PROVIDER_PACKS": path.Dir(packRep), "REGISTRY_PATH_RELEASE": relPath, "RELEASE_PUBLIC_KEY_B64": x.keyB64,
		"SOVEREIGN_CONSUME": "origin", "ORIGIN_REGISTRY_HOST": x.origin.host(), "ORIGIN_REGISTRY_SCHEME": "https",
		"ORIGIN_REGISTRY_CA_B64": base64.StdEncoding.EncodeToString(ca), "LOCAL_REGISTRY_HOST": x.dest.host(),
	}}
}

func pushGitea(t *testing.T) *gitea {
	return newGitea(t, base64.StdEncoding.EncodeToString([]byte("gitea_admin:pw")))
}

// A Sovereign that is not cut over: the tag of the running release arrives
// from the origin, the region's own registry is not touched, and a second run
// writes nothing and reads no registry.
func TestPackPushBeforeCutover(t *testing.T) {
	x, g := newFixture(t), pushGitea(t)
	// The channel names another release than the running one, and that one's
	// tag is not what must arrive.
	x.publish(t, "9.9.9", x.arts, "stable")
	p := newPushRun(t, x, g.srv.URL)
	ev, err := p.run()
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || !strings.Contains(ev[0], "pushed "+packRep+"@"+x.pack+" as the tag v"+version) {
		t.Fatalf("evidence %q", ev)
	}
	bare := filepath.Join(g.root, "openova", "provider-pack")
	if got := gitOut(t, bare, "tag", "--list"); got != "v"+version {
		t.Fatalf("tags %q, want v%s alone", got, version)
	}
	for n, want := range x.packFiles {
		if got := gitOut(t, bare, "show", "v"+version+":infra/providers/local/"+n); got+"\n" != want {
			t.Fatalf("%s holds %q, want %q", n, got, want)
		}
	}
	if s := x.dest.state(); len(s) != 0 {
		t.Fatalf("the region's own registry was written: %q", s)
	}
	commit := gitOut(t, bare, "rev-parse", "v"+version)

	x.origin.clearLog()
	ev, err = p.run()
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || !strings.Contains(ev[0], "the tag v"+version+" exists; nothing pushed") {
		t.Fatalf("second run: %q", ev)
	}
	if r, w := x.origin.log(); len(r)+len(w) != 0 {
		t.Fatalf("the second run asked the registry: %q %q", r, w)
	}
	if got := gitOut(t, bare, "rev-parse", "v"+version); got != commit {
		t.Fatalf("the tag moved from %s to %s", commit, got)
	}
}

const repoRoot = "../../../../.."

// pushRealPacks runs pack-push on a Sovereign of the provider own, for a
// release of the packs the tree holds (infra/providers/<pack> with a pack.yaml,
// as the release builder packs them), and returns the filled repository.
func pushRealPacks(t *testing.T, own string) string {
	t.Helper()
	x, g := newFixture(t), pushGitea(t)
	var arts []release.Artifact
	for _, a := range x.arts {
		if a.Kind != release.KindProviderPack {
			arts = append(arts, a)
		}
	}
	for _, name := range realPacks(t) {
		dir, files := filepath.Join(repoRoot, "infra", "providers", name), map[string]string{}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() && (d.Name() == "tests" || d.Name() == ".terraform") {
				// Left out as the release builder leaves them out (releasebuild/packtree.go):
				// a folder `tofu init` left here holds the provider binaries, and a push of
				// them goes in chunks, which the test's Git server does not take.
				return filepath.SkipDir
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the source tree
			rel, rerr := filepath.Rel(dir, p)
			files[filepath.ToSlash(rel)] = string(b)
			return errors.Join(err, rerr)
		})
		if err != nil {
			t.Fatal(err)
		}
		at := path.Dir(packRep) + "/" + name
		arts = append(arts, release.Artifact{Path: at, Digest: x.origin.artifact(at, tgz(t, files)), Kind: release.KindProviderPack})
	}
	const v = "1.4.0"
	x.publish(t, v, arts)
	p := newPushRun(t, x, g.srv.URL)
	p.env["RELEASE_RUNNING_VERSION"], p.env["GITOPS_REVISION"] = v, "v"+v
	p.env["PROVIDER_OVERLAY_PATH"] = "./clusters/_template/providers/" + own
	if _, err := p.run(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(g.root, "openova", "provider-pack")
}

func realPacks(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(repoRoot, "infra", "providers", "[^_]*", "pack.yaml"))
	if err != nil || len(found) == 0 {
		t.Fatalf("provider packs of the tree: %q, error %v", found, err)
	}
	var names []string
	for _, p := range found {
		names = append(names, filepath.Base(filepath.Dir(p)))
	}
	return names
}

// Contract C6: every module address a Workspace of the tree renders,
// //infra/providers/<pack>/<folder>?ref=${GITOPS_REVISION}, is a folder with
// OpenTofu files in the tag the tool pushes, on a Sovereign of each provider.
func TestPackPushServesEveryWorkspaceAddress(t *testing.T) {
	address := regexp.MustCompile(`//(infra/providers/[^?"'\s]+)\?ref=\$\{GITOPS_REVISION\}`)
	addresses := map[string]string{} // the folder, and a file that names it
	for _, root := range []string{"clusters/_template", "infra/providers"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, root), func(p string, d fs.DirEntry, err error) error {
			if err != nil || filepath.Ext(p) != ".yaml" || !d.Type().IsRegular() {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the source tree
			for _, m := range address.FindAllStringSubmatch(string(b), -1) {
				addresses[m[1]] = p
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(addresses) == 0 {
		t.Fatal("no Workspace module address found: the search no longer finds them")
	}
	for _, own := range realPacks(t) {
		t.Run(own, func(t *testing.T) {
			bare := pushRealPacks(t, own)
			for folder, file := range addresses {
				if out := gitOut(t, bare, "ls-tree", "--name-only", "v1.4.0", folder+"/"); !strings.Contains(out+"\n", ".tf\n") {
					t.Errorf("%s names //%s, which holds no OpenTofu file in the tag: %q", file, folder, out)
				}
			}
		})
	}
}

// The candidate of the tests: the release train stages it in a repository apart
// from the releases, under its id, and its version gets no tag there or among
// the releases before the promotion.
const (
	candID      = "20260102T030405Z-0a1b2c3"
	candVersion = "1.20260102.30405"
	candPath    = "openova-io/release-candidates"
)

// stage publishes the candidate as the train does: the kit, the pack and the
// bill of materials, signed with key, all below candPath. The bill is of the
// version v and names the release paths.
func (x *fixture) stage(t *testing.T, v string, key *ecdsa.PrivateKey) {
	t.Helper()
	rel, err := release.Marshal(release.Release{SchemaVersion: release.SchemaVersion, Version: v, Channel: "stable",
		Kubernetes: release.Kubernetes{Minimum: "v1.31.0", Maximum: "v1.33.99"}, Kit: release.Kit{Path: kitRepo, Digest: x.kit}, Artifacts: x.arts})
	if err != nil {
		t.Fatal(err)
	}
	kit := x.origin.artifact(candPath+"/catalyst-kit", tgz(t, map[string]string{"bootstrap-kit/kustomization.yaml": "resources: []\n"}))
	pack := x.origin.artifact(candPath+"/provider-packs/local", tgz(t, x.packFiles))
	if kit != x.kit || pack != x.pack {
		t.Fatalf("the staged kit %s and pack %s are not the bill's %s and %s", kit, pack, x.kit, x.pack)
	}
	x.origin.sign(candPath+"/catalyst-kit", kit, kit, key)
	d := x.origin.bom(candPath+"/catalyst-bom", rel, candID)
	x.origin.sign(candPath+"/catalyst-bom", d, d, key)
	x.origin.clearLog()
}

// ofCandidate gives p the settings of an environment made from the candidate.
func (p pushRun) ofCandidate(x *fixture) pushRun {
	p.env["RELEASE_RUNNING_VERSION"], p.env["GITOPS_REVISION"] = candVersion, "v"+candVersion
	p.env["RELEASE_VERSION"] = candID
	p.env["CATALOG_URL"] = "https://" + x.origin.host() + "/" + candPath + "/catalyst-kit"
	return p
}

// An environment made from a candidate runs a version no release repository
// holds: the pack is read beside the kit the environment itself was made from,
// and its tag is added beside an earlier one.
func TestPackPushOfACandidate(t *testing.T) {
	x, g := newFixture(t), pushGitea(t)
	p := newPushRun(t, x, g.srv.URL)
	if _, err := p.run(); err != nil {
		t.Fatal(err)
	}
	x.stage(t, candVersion, x.key)
	ev, err := p.ofCandidate(x).run()
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || !strings.Contains(ev[0], x.pack+" as the tag v"+candVersion) {
		t.Fatalf("evidence %q", ev)
	}
	bare := filepath.Join(g.root, "openova", "provider-pack")
	if got := gitOut(t, bare, "tag", "--list"); got != "v"+version+"\nv"+candVersion {
		t.Fatalf("tags %q", got)
	}
	for n, want := range x.packFiles {
		if got := gitOut(t, bare, "show", "v"+candVersion+":infra/providers/local/"+n); got+"\n" != want {
			t.Fatalf("%s holds %q, want %q", n, got, want)
		}
	}
	reads, _ := x.origin.log()
	for _, r := range reads {
		if strings.Contains(r, relPath+"/") || strings.Contains(r, packRep) {
			t.Errorf("the run of a candidate read a release path: %s", r)
		}
	}
}

// A promoted release is read among the releases, by its version: the candidate
// repository holds nothing here, so a run that asked it would fail. CATALOG_URL
// alone (left over, or of a local pack) names no candidate.
func TestPackPushOfAPromotedRelease(t *testing.T) {
	for name, c := range map[string]struct{ release, catalog string }{
		"no CATALOG_URL":        {version, ""},
		"CATALOG_URL left over": {version, candPath + "/catalyst-kit"},
		"no RELEASE_VERSION":    {"", candPath + "/catalyst-kit"},
		"a local pack":          {"0.0.0-pack.0123456789ab", "openova-io/pack/catalyst-kit"},
	} {
		t.Run(name, func(t *testing.T) {
			x, g := newFixture(t), pushGitea(t)
			p := newPushRun(t, x, g.srv.URL)
			p.env["RELEASE_VERSION"] = c.release
			if c.catalog != "" {
				p.env["CATALOG_URL"] = "https://" + x.origin.host() + "/" + c.catalog
			}
			if _, err := p.run(); err != nil {
				t.Fatal(err)
			}
			if got := gitOut(t, filepath.Join(g.root, "openova", "provider-pack"), "tag", "--list"); got != "v"+version {
				t.Fatalf("tags %q", got)
			}
		})
	}
}

// The candidate gets the checks of a release: the running version and the
// release key. A refused run pushes nothing.
func TestPackPushRefusesACandidate(t *testing.T) {
	for name, c := range map[string]struct {
		staged     string
		key, value string
		foreign    bool
		want       string
	}{
		"of another version":       {staged: "1.20260102.30406", want: "holds the release 1.20260102.30406, not " + candVersion},
		"of another key":           {staged: candVersion, foreign: true, want: "catalyst-bom"},
		"not staged":               {staged: candVersion, key: "RELEASE_VERSION", value: "20260102T030405Z-fffffff", want: "does not exist"},
		"a CATALOG_URL of no kit":  {staged: candVersion, key: "CATALOG_URL", value: "https://registry.example.org/", want: "CATALOG_URL"},
		"a CATALOG_URL of no host": {staged: candVersion, key: "CATALOG_URL", value: "oci://registry.example.org/a/catalyst-kit", want: "CATALOG_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			x, g := newFixture(t), pushGitea(t)
			key := x.key
			if c.foreign {
				key, _ = newKey(t)
			}
			x.stage(t, c.staged, key)
			p := newPushRun(t, x, g.srv.URL).ofCandidate(x)
			if c.key != "" {
				p.env[c.key] = c.value
			}
			ev, err := p.run()
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ops.ErrTransient) {
				t.Fatalf("evidence %q, error %v; want %q", ev, err, c.want)
			}
			if got := gitOut(t, filepath.Join(g.root, "openova", "provider-pack"), "tag", "--list"); got != "" {
				t.Fatalf("a refused run pushed %q", got)
			}
		})
	}
}

// The form of a candidate id is the one of core/controllers/pkg/upstream,
// which this program does not import (it brings the controller runtime).
func TestCandidateFormMatchesUpstream(t *testing.T) {
	src, err := os.ReadFile(repoRoot + "/core/controllers/pkg/upstream/upstream.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "candidateForm = `"+candidateForm.String()+"`") {
		t.Fatalf("upstream.go does not hold the candidate form %s", candidateForm)
	}
}

// After the cutover the origin is not asked.
func TestPackPushAfterCutoverReadsTheLocalRegistry(t *testing.T) {
	x := newFixture(t)
	p := newPushRun(t, x, "http://unused.invalid")
	p.env["SOVEREIGN_CONSUME"] = "local"
	p.ofCandidate(x) // its own registry holds no candidate repository
	auth := `{"auths":{"` + x.dest.host() + `":{"auth":"` + x.dest.login + `"}}}`
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(k string) string { return p.env[k] }
	for _, c := range []struct{ file, login string }{{file, x.dest.login}, {p.regFile, ""}} {
		r, err := consumedRegistry(get, c.file, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if r.host != x.dest.host() || r.login != c.login {
			t.Fatalf("registry %s, login as wanted: %v; want %s", r.host, r.login == c.login, x.dest.host())
		}
		if k, err := candidateKit(get); k != nil || err != nil {
			t.Fatalf("after the cutover the candidate kit %v, error %v is named; want none", k, err)
		}
	}
}

func TestPackPushDoesNothing(t *testing.T) {
	x := newFixture(t)
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"no release yet":  {map[string]string{"RELEASE_RUNNING_VERSION": ""}, "no running release is recorded yet"},
		"follower region": {map[string]string{"SOVEREIGN_WRITER_REGION_ID": "a", "SOVEREIGN_REGION_CANONICAL_LABEL": "b"}, "the region b is not the writer region a"},
	} {
		t.Run(name, func(t *testing.T) {
			g := pushGitea(t)
			p := newPushRun(t, x, g.srv.URL)
			for k, v := range c.set {
				p.env[k] = v
			}
			ev, err := p.run()
			if err != nil || !has(ev, c.want) {
				t.Fatalf("evidence %q, error %v; want %q", ev, err, c.want)
			}
			if l := g.log(); len(l) != 0 {
				t.Fatalf("Gitea was asked: %q", l)
			}
		})
	}
}

func TestPackPushRefusals(t *testing.T) {
	x := newFixture(t)
	_, otherKey := newKey(t)
	starting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	t.Cleanup(starting.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	goneTLS := httptest.NewTLSServer(http.NotFoundHandler())
	goneTLS.Close()
	for name, c := range map[string]struct {
		key, value, want string
		transient        bool
	}{
		"revision of another release": {"GITOPS_REVISION", "v9.9.9", `GITOPS_REVISION is "v9.9.9"`, false},
		"no repository":               {"GITOPS_REPO_URL", "", "GITOPS_REPO_URL is empty", false},
		"a pack not of the release":   {"PROVIDER_OVERLAY_PATH", "./clusters/_template/providers/other", "provider-packs/other", false},
		"another key":                 {"RELEASE_PUBLIC_KEY_B64", otherKey, "", false},
		"unknown consume":             {"SOVEREIGN_CONSUME", "both", `SOVEREIGN_CONSUME is "both"`, false},
		"Gitea still starts":          {"GITOPS_REPO_URL", starting.URL + "/openova/provider-pack", "answered HTTP 502", true},
		"Gitea does not answer":       {"GITOPS_REPO_URL", gone.URL + "/openova/provider-pack", "--pack-repo: GET", true},
		"registry does not answer":    {"ORIGIN_REGISTRY_HOST", goneTLS.Listener.Addr().String(), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			g := pushGitea(t)
			p := newPushRun(t, x, g.srv.URL)
			p.env[c.key] = c.value
			ev, err := p.run()
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ops.ErrTransient) != c.transient {
				t.Fatalf("evidence %q, error %v; want %q, transient %v", ev, err, c.want, c.transient)
			}
			bare := filepath.Join(g.root, "openova", "provider-pack")
			if _, serr := os.Stat(bare); serr == nil {
				if got := gitOut(t, bare, "tag", "--list"); got != "" {
					t.Fatalf("a refused run pushed %q", got)
				}
			}
		})
	}
}

// git writes warnings to the standard error and exits 0; the tag exists only
// when the answer names it.
func TestPackPushAWarningIsNotTheTag(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		want   bool
	}{
		"warning, no tag":      {"echo 'warning: something' >&2", false},
		"warning with the tag": {`printf 'warning: 0123\trefs/tags/v1\n' >&2`, false},
		"another tag":          {`printf '0123\trefs/tags/v10\n'`, false},
		"the tag":              {`printf '0123\trefs/tags/v1\n'`, true},
		"warning and a tag":    {`echo 'warning: something' >&2; printf '0123\trefs/tags/v1\n'`, true},
	} {
		t.Run(name, func(t *testing.T) {
			git := filepath.Join(t.TempDir(), "git")
			err := os.WriteFile(git, []byte("#!/bin/sh\n"+c.script+"\nexit 0\n"), 0o700) //nolint:gosec // G306: a program of the test, it must be executable
			if err != nil {
				t.Fatal(err)
			}
			p, err := newPackRepo("http://git.example.test/openova/provider-pack", "", "eA==", git)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := p.tagExists(context.Background(), "v1"); err != nil || got != c.want {
				t.Fatalf("tag exists %v, error %v; want %v", got, err, c.want)
			}
		})
	}
}

// Every request to Gitea can meet a server that restarts or is busy: the Job
// tries again (exit code 75) and the pack arrives once Gitea answers.
func TestPackPushTriesAgainWhenGiteaIsBusy(t *testing.T) {
	x := newFixture(t)
	for name, c := range map[string]struct {
		part string // of the request that is refused
		code int
		want string
	}{
		"API 429":       {"/api/v1/", http.StatusTooManyRequests, "answered HTTP 429"},
		"API 408":       {"/api/v1/", http.StatusRequestTimeout, "answered HTTP 408"},
		"ls-remote 503": {"service=git-upload-pack", http.StatusServiceUnavailable, "git ls-remote"},
		"push 503":      {"service=git-receive-pack", http.StatusServiceUnavailable, "git push"},
	} {
		t.Run(name, func(t *testing.T) {
			g := pushGitea(t)
			var ready atomic.Bool
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !ready.Load() && strings.Contains(r.URL.RequestURI(), c.part) {
					w.WriteHeader(c.code)
					return
				}
				g.srv.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			p := newPushRun(t, x, front.URL)
			ev, err := p.run()
			if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("evidence %q, error %v; want %q, transient", ev, err, c.want)
			}
			ready.Store(true)
			if ev, err := p.run(); err != nil || !has(ev, "pushed "+packRep) {
				t.Fatalf("Gitea answers again: evidence %q, error %v", ev, err)
			}
		})
	}
}

// A git that is not in the image is not repaired by a retry.
func TestPackPushWithoutGitIsPermanent(t *testing.T) {
	p, err := newPackRepo("http://git.example.test/openova/provider-pack", "", "eA==", filepath.Join(t.TempDir(), "absent"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.tagExists(context.Background(), "v1"); err == nil || errors.Is(err, ops.ErrTransient) {
		t.Fatalf("error %v; want a permanent one", err)
	}
}

// The CronJob gives the subcommand every variable it reads and mounts the
// files it opens; the Secret of the Gitea login exists in no other namespace
// than the one it runs in.
func TestPackPushManifest(t *testing.T) {
	raw, err := os.ReadFile("../../../../../clusters/_template/release-sync/pack-push.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cj struct {
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			ConcurrencyPolicy string
			JobTemplate       struct {
				Spec struct {
					ActiveDeadlineSeconds int
					Template              struct {
						Metadata struct{ Labels map[string]string }
						Spec     struct {
							AutomountServiceAccountToken *bool
							Containers                   []struct {
								Args         []string
								Env          []struct{ Name, Value string }
								VolumeMounts []struct{ Name, MountPath string }
							}
							Volumes []struct {
								Name   string
								Secret *struct {
									SecretName string
									Optional   bool
									Items      []struct{ Key, Path string }
								}
							}
						}
					}
				}
			}
		}
	}
	// suspend is a substitution: a string here, a boolean once Flux replaced it.
	if err := yaml.Unmarshal(raw, &cj); err != nil {
		t.Fatal(err)
	}
	pod := cj.Spec.JobTemplate.Spec.Template
	if cj.Metadata.Name != "pack-push" || cj.Metadata.Namespace != "catalyst" || cj.Spec.ConcurrencyPolicy != "Forbid" ||
		pod.Metadata.Labels["app.kubernetes.io/name"] != "pack-push" || len(pod.Spec.Containers) != 1 ||
		pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("the CronJob is %+v", cj)
	}
	// The bill may be waited for, and after it the packs, side by side.
	if got := time.Duration(cj.Spec.JobTemplate.Spec.ActiveDeadlineSeconds) * time.Second; got < 2*realFillBound {
		t.Errorf("the Job is ended after %s, before a mirror's two waits of up to %s", got, realFillBound)
	}
	c := pod.Spec.Containers[0]
	if len(c.Args) != 1 || c.Args[0] != "pack-push" {
		t.Fatalf("args %q", c.Args)
	}
	src, err := os.ReadFile("push.go")
	if err != nil {
		t.Fatal(err)
	}
	given, read := map[string]bool{}, 0
	for _, e := range c.Env {
		given[e.Name] = true
		if e.Name != "TMPDIR" && !strings.HasPrefix(e.Value, "${"+e.Name+":=") {
			t.Errorf("%s is %q, not the variable of its name", e.Name, e.Value)
		}
	}
	names := regexp.MustCompile(`"((?:RELEASE|GITOPS|SOVEREIGN|PROVIDER|REGISTRY|ORIGIN|LOCAL|CATALOG)_[A-Z0-9_]+)"`)
	for _, m := range names.FindAllStringSubmatch(string(src), -1) {
		read++
		if !given[m[1]] {
			t.Errorf("pack-push reads %s, which the CronJob does not give", m[1])
		}
	}
	if read < 15 {
		t.Errorf("found %d variables in push.go: the search no longer finds them", read)
	}
	mounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m.Name
	}
	found := 0
	for _, v := range pod.Spec.Volumes {
		switch v.Name {
		case mounts[pushGitLogin]:
			if v.Secret == nil || v.Secret.SecretName != "gitea-admin-secret" || v.Secret.Optional {
				t.Errorf("the Gitea login is %+v", v.Secret)
			}
			found++
		case mounts[path.Dir(pushRegistryLogin)]:
			if v.Secret == nil || !v.Secret.Optional || len(v.Secret.Items) != 1 || v.Secret.Items[0].Path != path.Base(pushRegistryLogin) {
				t.Errorf("the registry login is %+v", v.Secret)
			}
			found++
		}
	}
	if found != 2 {
		t.Errorf("mounted %d of the 2 folders the code reads: %v", found, mounts)
	}
}
