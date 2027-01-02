package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// roundTrip is an http.RoundTripper of one function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// depsWith are the world's fakes with the Git writer of git.
func (w *world) depsWith(git func(context.Context, string) (gitwrite.Writer, string, error)) deps {
	return deps{cluster: w, tofu: tofuFake{w}, identity: identityFake{w},
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil },
		git:   git, peer: w.peerLogin}
}

// baoServer is an OpenBao that signs the identity token of the peer login
// for the own token "own", and logs in jwt-peer-<selfFix> with that token.
func baoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/identity/oidc/token/openbao-peer-sovereign-ops":
			switch r.Header.Get("X-Vault-Token") {
			case "own":
				_, _ = rw.Write([]byte(`{"data":{"token":"id-tok"}}`))
			case "own-empty":
				_, _ = rw.Write([]byte(`{"data":{"token":""}}`))
			default:
				rw.WriteHeader(http.StatusForbidden)
				_, _ = rw.Write([]byte(`{"errors":["permission denied"]}`))
			}
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/auth/jwt-peer-"):
			var body map[string]string
			if r.Header.Get("X-Vault-Token") != "" || json.NewDecoder(r.Body).Decode(&body) != nil || body["role"] != "sovereign-ops" || body["jwt"] != "id-tok" {
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = rw.Write([]byte(`{"errors":["bad login"]}`))
				return
			}
			switch r.URL.Path {
			case "/v1/auth/jwt-peer-" + selfFix + "/login":
				_, _ = rw.Write([]byte(`{"auth":{"client_token":"peer-tok"}}`))
			case "/v1/auth/jwt-peer-empty-region/login":
				_, _ = rw.Write([]byte(`{"auth":{"client_token":""}}`))
			default:
				rw.WriteHeader(http.StatusNotFound)
				_, _ = rw.Write([]byte(`{"errors":["no handler"]}`))
			}
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Fatalf("error %q lacks %q", err, p)
		}
	}
}

// TestCredentialsFromSecrets: with the two Secret flags a run reads the
// bootstrap cloud key and the bucket's key pair through the API server, from
// the keys the provider's module writes, and mounts no folder.
func TestCredentialsFromSecrets(t *testing.T) {
	secrets := func(w *world) {
		gone := filepath.Join(t.TempDir(), "not-mounted")
		w.cfg.bootstrapCreds, w.cfg.bucketCreds = gone, gone
		w.cfg.bootstrapSecret, w.cfg.bucketSecret = "flux-system/cloud-credentials", "flux-system/object-storage"
		w.secrets = map[string]map[string]string{
			"flux-system/cloud-credentials": {"huawei-ak": bootKey["access_key"], "huawei-sk": bootKey["secret_key"] + "\n", "huawei-project-id": bootKey["project_id"]},
			"flux-system/object-storage":    {"s3-access-key": bucketKey["access-key"], "s3-secret-key": bucketKey["secret-key"]},
		}
	}
	w := newWorld(t, "huawei", "supplied")
	secrets(w)
	w.setOwnKey(ownKeyFix)
	ev, err := w.run()
	if err != nil || len(ev) != 5 {
		t.Fatalf("a run of Secret mode: %v %q", err, ev)
	}
	if !bytes.Contains(w.planVars, []byte(ownKeyFix["secret_key"])) || bytes.Contains(w.planVars, []byte(bootKey["secret_key"])) {
		t.Errorf("the plan's variables hold the own key and not the bootstrap key read from the Secret: %s", w.planVars)
	}

	w = newWorld(t, "huawei", "supplied")
	secrets(w)
	delete(w.secrets, "flux-system/cloud-credentials")
	_, err = w.run()
	wantErr(t, err, "read the bootstrap cloud key: read ", "secrets/cloud-credentials: HTTP 404")

	w = newWorld(t, "huawei", "supplied")
	secrets(w)
	delete(w.secrets, "flux-system/object-storage")
	_, err = w.run()
	wantErr(t, err, "read the bucket's key pair: read ", "secrets/object-storage: HTTP 404")

	// A pack whose platform store is the kit's own: the run reads the state's own
	// bucket and key pair, and the shared login never.
	w = newWorld(t, "local", "minted")
	secrets(w)
	delete(w.secrets, "flux-system/object-storage")
	vars := w.cms["flux-system/sovereign-variables"]
	vars["STATE_BACKEND_BUCKET"], vars["STATE_BACKEND_SECRET"] = "kit-infrastructure-state", "object-storage-infrastructure-state"
	w.secrets["crossplane-system/object-storage-infrastructure-state"] = map[string]string{"access-key": "state-ak", "secret-key": "state-sk"}
	p, cleanup, err := openRun(context.Background(), w.cfg, deps{cluster: w, identityBin: "provider-identity", lookPath: w.lookPath}, &redactor{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if p.bucket["access-key"] != "state-ak" || p.bucket["secret-key"] != "state-sk" || !strings.Contains(backendHCL(p.kit, "k", "f"), `= "kit-infrastructure-state"`) {
		t.Error("the state does not go to its own bucket with its own key pair")
	}
	delete(w.secrets, "crossplane-system/object-storage-infrastructure-state")
	_, _, err = openRun(context.Background(), w.cfg, deps{cluster: w, identityBin: "provider-identity", lookPath: w.lookPath}, &redactor{})
	wantErr(t, err, "read the bucket's key pair: read ", "secrets/object-storage-infrastructure-state: HTTP 404")

	// The local pack has no cloud key: the run reads no Secret for it.
	w = newWorld(t, "local", "minted")
	secrets(w)
	delete(w.secrets, "flux-system/cloud-credentials")
	if ev, err := w.run(); err != nil || len(ev) == 0 {
		t.Fatalf("a local run of Secret mode: %v %q", err, ev)
	}

	ctx := context.Background()
	c := newWorld(t, "hetzner", "supplied")
	c.secrets = map[string]map[string]string{"flux-system/cloud-credentials": {"hcloud-token": " hc-fixture \n", "huawei-ak": "unused"}}
	hetzner := map[string]string{"hcloud_token": "hcloud-token"}
	got, err := readCreds(ctx, c, "bootstrap-credentials-secret", "flux-system/cloud-credentials", "", hetzner, nil)
	if err != nil || len(got) != 1 || got["hcloud_token"] != "hc-fixture" {
		t.Errorf("the Hetzner key: %v %v", got, err)
	}
	if got, err := readCreds(ctx, c, "bootstrap-credentials-secret", "flux-system/cloud-credentials", "", map[string]string{}, nil); err != nil || len(got) != 0 {
		t.Errorf("the local key: %v %v", got, err)
	}
	_, err = readCreds(ctx, c, "bootstrap-credentials-secret", "flux-system/cloud-credentials", "", nil, nil)
	wantErr(t, err, "--bootstrap-credentials-secret is set, but the run knows no key of the Secret flux-system/cloud-credentials")
	_, err = readCreds(ctx, c, "bucket-credentials-secret", "a", "", bucketSecretKeys, nil)
	wantErr(t, err, `--bucket-credentials-secret "a" is not namespace/name`)
	c.secrets["flux-system/cloud-credentials"]["hcloud-token"] = "  \n"
	_, err = readCreds(ctx, c, "bootstrap-credentials-secret", "flux-system/cloud-credentials", "", hetzner, nil)
	wantErr(t, err, "read hcloud_token: the Secret flux-system/cloud-credentials has no value hcloud-token")
}

// TestBootKeysAreThePacks: the keys a run reads from flux-system/
// cloud-credentials are the ones the pack's own module writes there from a
// credential field of the pack's profile. Each pack of the repository reads
// without a refusal, the known ones to their keys; the fixtures hold the three
// forms a module writes the Secret in (a heredoc, a heredoc of another name, a
// one-line string), a value written with jsonencode, a ConfigMap of another name and one of the
// Secret's name, which are not the Secret, and the refusals.
func TestBootKeysAreThePacks(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "infra", "providers")
	packs, err := filepath.Glob(filepath.Join(root, "*", "profile.yaml"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no pack profile under %s: %v", root, err)
	}
	want := map[string]map[string]string{
		"huawei":  {"access_key": "huawei-ak", "secret_key": "huawei-sk", "project_id": "huawei-project-id"},
		"hetzner": {"hcloud_token": "hcloud-token"},
		"aws":     {"aws_access_key": "aws-access-key-id", "aws_secret_key": "aws-secret-access-key"},
		"local":   {},
	}
	for _, file := range packs {
		pack := filepath.Base(filepath.Dir(file))
		got, err := packSecretKeys(filepath.Dir(file), pack)
		if err != nil {
			t.Errorf("the pack %s: %v", pack, err)
			continue
		}
		if keys, ok := want[pack]; ok && !reflect.DeepEqual(got, keys) {
			t.Errorf("the pack %s writes %v into cloud-credentials, want %v", pack, got, keys)
		}
		// A pack that declares a bootstrap key lists its bring-up readers, each
		// mapping exactly the credential fields of the bootstrap Secret, so the
		// hand-over can wait for every reader before the revoke.
		readers, found, err := bringup.Load(filepath.Dir(file))
		if err != nil || found != (len(got) > 0) {
			t.Errorf("the pack %s declares %d bootstrap fields and its bring-up readers are found=%v (%v)", pack, len(got), found, err)
		}
		if _, err := bringup.Consumers(nil, "flux-system", "cloud-credentials", got, readers); err != nil {
			t.Errorf("the pack %s: %v", pack, err)
		}
		delete(want, pack)
	}
	for pack := range want {
		t.Errorf("no pack %s under %s", pack, root)
	}

	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	_, err = packSecretKeys(dir, "p")
	wantErr(t, err, "read the pack's profile.yaml")
	write("profile.yaml", "spec:\n  credentials:\n    fields:\n      - {key: key}\n      - {key: token}\n      - {key: quoted}\n")
	_, err = packSecretKeys(dir, "p")
	wantErr(t, err, "read the pack's main.tf")
	write("main.tf", "locals {\n"+
		"  a = <<-EOT\n    apiVersion: v1\n    kind: Secret\n    metadata:\n      name: cloud-credentials\n    stringData:\n"+
		"      p-key: \"${var.p_key}\"\n      p-region: \"${local.region}\"\n  EOT\n"+
		"  b = <<-YAML\n    kind: ConfigMap\n    metadata:\n      name: other\n    data:\n      other-token: ${var.token}\n  YAML\n"+
		"  c = \"apiVersion: v1\\nkind: Secret\\nmetadata:\\n  name: cloud-credentials\\nstringData:\\n  p-token: ${var.token}\"\n"+
		"  d = <<-CREDS\n    kind: Secret\n    metadata:\n      name: cloud-credentials\n    stringData:\n      p-key: ${var.key}\n      p-quoted: ${jsonencode(var.quoted)}\n  CREDS\n"+
		"  e = <<-EOT\n    kind: ConfigMap\n    metadata:\n      name: cloud-credentials\n    data:\n      q-key: ${var.key}\n  EOT\n  f = \"p-key-other: ${var.key}\"\n}\n")
	got, err := packSecretKeys(dir, "p")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"key": "p-key", "token": "p-token", "quoted": "p-quoted"}) {
		t.Errorf("the fixture pack: %v %v", got, err)
	}
	write("main.tf", "locals {\n  b = <<-EOT\n    kind: Secret\n    metadata:\n      name: other\n    data:\n      p-key: ${var.key}\n  EOT\n}\n")
	_, err = packSecretKeys(dir, "p")
	wantErr(t, err, "writes no Secret cloud-credentials")
	write("main.tf", "  a = <<-EOT\n    kind: Secret\n    metadata:\n      name: cloud-credentials\n    stringData:\n      p-key: ${var.key}\n  EOT\n"+
		"  b = <<-EOT\n    kind: Secret\n    metadata:\n      name: cloud-credentials\n    stringData:\n      q-key: ${var.key}\n  EOT\n")
	_, err = packSecretKeys(dir, "p")
	wantErr(t, err, "writes the credential key to the keys p-key and q-key")
}

func TestSecretRef(t *testing.T) {
	ns, name, key, err := secretRef("catalyst-system/catalyst-gitea-token/token")
	if err != nil || ns != "catalyst-system" || name != "catalyst-gitea-token" || key != "token" {
		t.Errorf("%s %s %s %v", ns, name, key, err)
	}
	for _, bad := range []string{"a/b", "a/b/c/d", "A/b/c", "a/b/c d", ""} {
		if _, _, _, err := secretRef(bad); err == nil || !strings.Contains(err.Error(), "is not namespace/name/key") {
			t.Errorf("secretRef(%q): %v", bad, err)
		}
	}
}

// TestAPIServerSecret: the value of a key of a Secret, as the API server
// gives it, base64 in data.
func TestAPIServerSecret(t *testing.T) {
	answer := ""
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/ns/secrets/n" || r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("%s %s with the authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		rw.WriteHeader(code)
		_, _ = rw.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	a := &apiServer{base: srv.URL, token: "t", client: srv.Client()}
	ctx := context.Background()
	answer = `{"data":{"k":"` + base64.StdEncoding.EncodeToString([]byte("  value \n")) + `"}}`
	if v, err := a.secret(ctx, "ns", "n", "k"); err != nil || v != "value" {
		t.Errorf("%q %v", v, err)
	}
	_, err := a.secret(ctx, "ns", "n", "other")
	wantErr(t, err, "the Secret ns/n has no value other")
	answer = `{"data":{"k":"` + base64.StdEncoding.EncodeToString([]byte(" \n")) + `"}}`
	_, err = a.secret(ctx, "ns", "n", "k")
	wantErr(t, err, "has no value k")
	answer = "not json"
	_, err = a.secret(ctx, "ns", "n", "k")
	wantErr(t, err, "the answer is not a Secret")
	answer, code = `{"kind":"Status","reason":"NotFound"}`, http.StatusNotFound
	_, err = a.secret(ctx, "ns", "n", "k")
	wantErr(t, err, "HTTP 404")
}

// TestBaoPeer: the own OpenBao signs the identity token, the peer's
// jwt-peer-<self> logs in with it and no own token.
func TestBaoPeer(t *testing.T) {
	srv := baoServer(t)
	ctx := context.Background()
	own := func(token string) *bao { return &bao{addr: srv.URL, token: token, client: srv.Client()} }
	_, _, err := baoPeer(ctx, srv.Client(), memStore{}, selfFix, srv.URL)
	wantErr(t, err, "the own OpenBao is not logged in")
	_, _, err = baoPeer(ctx, srv.Client(), &bao{addr: srv.URL}, selfFix, srv.URL)
	wantErr(t, err, "the own OpenBao is not logged in")
	_, _, err = baoPeer(ctx, srv.Client(), own("own"), "A", srv.URL)
	wantErr(t, err, `the own region "A" is not the name of a region`)
	_, _, err = baoPeer(ctx, srv.Client(), own("own-empty"), selfFix, srv.URL)
	wantErr(t, err, "the own OpenBao answered the identity token of the peer login without a token")
	_, _, err = baoPeer(ctx, srv.Client(), own("bad"), selfFix, srv.URL)
	wantErr(t, err, "HTTP 403")
	_, _, err = baoPeer(ctx, srv.Client(), own("own"), "empty-region", srv.URL+"/")
	wantErr(t, err, "the OpenBao at "+srv.URL+" answered the peer login without a token")
	s, tok, err := baoPeer(ctx, srv.Client(), own("own"), selfFix, srv.URL+"/")
	if err != nil || tok != "peer-tok" {
		t.Fatalf("the peer login: %q %v", tok, err)
	}
	if b, ok := s.(*bao); !ok || b.addr != srv.URL || b.token != "peer-tok" {
		t.Errorf("the peer's store is %#v", s)
	}
}

// TestWire: the Git writer reads the Gitea of --git-url with the token of
// --git-token-secret, and the peer login goes to the OpenBao Service of the
// peer region.
func TestWire(t *testing.T) {
	path := "/api/v1/repos/openova/sovereign-regions/contents/" + rootFix + "kustomization.yaml"
	gitea := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Header.Get("Authorization") != "token "+giteaFix {
			t.Errorf("GET %s, with the Gitea token: %v", r.URL.Path, r.Header.Get("Authorization") == "token "+giteaFix)
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]string{"type": "file", "sha": "s1", "path": rootFix + "kustomization.yaml",
			"content": base64.StdEncoding.EncodeToString([]byte(kustomFix))})
	}))
	t.Cleanup(gitea.Close)
	baoSrv := baoServer(t)
	target, err := url.Parse(baoSrv.URL)
	must(t, err)
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "openbao-"+peerID+".openbao.svc.cluster.local:8200" {
			return nil, errors.New("the peer login went to " + r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}

	w := newWorld(t, "huawei", "supplied")
	w.cfg.gitURL, w.cfg.gitTokenSecret = gitea.URL, "catalyst-system/catalyst-gitea-token/token"
	w.secrets = map[string]map[string]string{"catalyst-system/catalyst-gitea-token": {"token": giteaFix}}
	d := wire(w.cfg, w, hc, "tofu", "provider-identity")
	ctx := context.Background()
	gw, tok, err := d.git(ctx, "t42.omani.works")
	if err != nil || tok != giteaFix {
		t.Fatalf("the Git writer: %v (the token is the Secret's: %v)", err, tok == giteaFix)
	}
	b, sha, err := gw.Read(ctx, gitwrite.RegionPlatform("t42.omani.works", []string{"root"}, []string{selfFix}), repoFix, rootFix+"kustomization.yaml")
	if err != nil || string(b) != kustomFix || sha != "s1" {
		t.Errorf("the read through the Gitea: %q %s %v", b, sha, err)
	}
	delete(w.secrets, "catalyst-system/catalyst-gitea-token")
	_, _, err = d.git(ctx, "t42.omani.works")
	wantErr(t, err, "read the Gitea token: GET /api/v1/namespaces/catalyst-system/secrets/catalyst-gitea-token: HTTP 404")
	w.cfg.gitTokenSecret = "a/b"
	_, _, err = wire(w.cfg, w, hc, "tofu", "provider-identity").git(ctx, "t42.omani.works")
	wantErr(t, err, `--git-token-secret "a/b" is not namespace/name/key`)

	own := &bao{addr: baoSrv.URL, token: "own", client: baoSrv.Client()}
	if _, tok, err := d.peer(ctx, own, selfFix, peerID); err != nil || tok != "peer-tok" {
		t.Errorf("the peer login: %q %v", tok, err)
	}
	if _, _, err := d.peer(ctx, own, selfFix, "me-east-215-c"); err == nil || !strings.Contains(err.Error(), "openbao-me-east-215-c.openbao.svc.cluster.local:8200") {
		t.Errorf("the peer login of another region: %v", err)
	}
	if r, ok := d.tofu.(execRunner); !ok || r.bin != "tofu" || r.baoCA != "" {
		t.Errorf("tofu is %#v", d.tofu)
	}
	if r, ok := d.identity.(execRunner); !ok || r.bin != "provider-identity" {
		t.Errorf("provider-identity is %#v", d.identity)
	}
}

// TestBaseStepsRunAgainWhenTheyNoLongerHold: base-inputs and base-commit run
// again when the store, a peer region or the repository lost what they
// wrote; a file already in the repository stays as it is.
func TestBaseStepsRunAgainWhenTheyNoLongerHold(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	step := func(fails bool, want ...string) []string {
		t.Helper()
		ev, err := w.run()
		got := strings.Join(ev, "\n")
		if err != nil {
			got += "\n" + err.Error()
		}
		if (err != nil) != fails {
			t.Fatalf("want a failure: %v, got %v: %q", fails, err, ev)
		}
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Fatalf("want %q, got %v: %q", s, err, ev)
			}
		}
		return ev
	}
	step(false, "base-inputs: wrote the secret inputs; cloud values in 2 regions: 4 written, 0 in place", "base-commit: committed ")
	w.kv[baseSecretPath][cloudvalues.Key] = "changed"
	step(false, "base-inputs: done before, but the store's secret inputs at "+baseSecretPath+" are not this run's; it runs again",
		"base-inputs: wrote the secret inputs; cloud values in 2 regions: 0 written, 4 in place")
	delete(w.peer, cloudvalues.ReaderPath("cluster-autoscaler/cloud-credential"))
	step(false, "base-inputs: done before, but region "+peerID+": "+cloudvalues.ReaderPath("cluster-autoscaler/cloud-credential")+" lacks its cloud value; it runs again",
		"base-inputs: the secret inputs were in place; cloud values in 2 regions: 1 written, 3 in place")
	scope := gitwrite.RegionPlatform("t42.omani.works", []string{"root"}, []string{selfFix})
	_, err := w.repo.Commit(ctx, gitwrite.Change{Scope: scope, Repo: repoFix, Summary: "test: delete the base Workspace",
		Files:    []gitwrite.FileChange{{Path: rootFix + "workspace-sovereign-base.yaml", Op: gitwrite.OpDelete}},
		ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaController})
	must(t, err)
	step(false, "base-commit: done before, but "+rootFix+"workspace-sovereign-base.yaml is not in the repository; it runs again",
		"base-commit: committed workspace-sovereign-base.yaml in ")
	w.repo.Put(repoFix, rootFix+"kustomization.yaml", []byte(kustomFix))
	step(false, "base-commit: done before, but "+rootFix+"kustomization.yaml does not list the base Workspace and its inputs; it runs again",
		"base-commit: listed the base Workspace and its inputs in kustomization.yaml in ")
	for _, e := range step(false) {
		if !strings.Contains(e, ": done before; ") {
			t.Errorf("a step ran again with nothing lost: %q", e)
		}
	}

	// Git wins: a file already in the repository is not written over.
	w = newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	mine := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: infrastructure-facts\n  namespace: catalyst-infra\ndata:\n  facts.auto.tfvars.json: '{\"vpc_id\":\"vpc-of-git\"}'\n")
	w.repo.Put(repoFix, rootFix+"infrastructure-facts.yaml", mine)
	step(false, "base-commit: committed sovereign-base-inputs.yaml, workspace-sovereign-base.yaml in ")
	if b, _, err := w.repo.Read(ctx, scope, repoFix, rootFix+"infrastructure-facts.yaml"); err != nil || !bytes.Equal(b, mine) {
		t.Errorf("the facts in the repository were written over: %q %v", b, err)
	}

	// A peer region that refuses the login stops base-inputs; the next run
	// does it.
	w = newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.failAt = "peer"
	step(true, "log in to the OpenBao of region "+peerID)
	if st := w.status(); st["pivot.base-inputs"] != "" || st["pivot.plan-gate"] != "done" {
		t.Errorf("after a refused peer login the status is %v", st)
	}
	step(false, "base-inputs: the secret inputs were in place; cloud values in 2 regions: 4 written, 0 in place")
}

// TestBaseRefusals: base-commit commits nothing from a pack whose base
// Workspace does more than observe, without the facts, into a repository the
// seed has not made, or under a repository that is no owner/name.
func TestBaseRefusals(t *testing.T) {
	cases := []struct {
		name string
		set  func(w *world) deps
		want []string
	}{
		{"a base Workspace that manages", func(w *world) deps {
			w.base = strings.Replace(baseFix, `["Observe"]`, `["*"]`, 1)
			return w.depsWith(w.git)
		}, []string{"the pack's workspaces/base.yaml has managementPolicies [*], not [Observe]"}},
		{"no base Workspace", func(w *world) deps {
			w.base = ""
			return w.depsWith(w.git)
		}, []string{"read the pack's workspaces/base.yaml: "}},
		{"no facts", func(w *world) deps {
			w.cms["catalyst-infra/infrastructure-facts"]["facts.auto.tfvars.json"] = " "
			return w.depsWith(w.git)
		}, []string{"ConfigMap catalyst-infra/infrastructure-facts has no value facts.auto.tfvars.json"}},
		{"no seed", func(w *world) deps {
			empty := fake.New()
			t.Cleanup(empty.Close)
			return w.depsWith(func(context.Context, string) (gitwrite.Writer, string, error) { return empty, giteaFix, nil })
		}, []string{rootFix + "kustomization.yaml does not exist: the seed of the repository has not run"}},
		{"a repository that is no owner/name", func(w *world) deps {
			w.cfg.repo = "bad"
			return w.depsWith(w.git)
		}, []string{`--repo "bad" is not owner/name`}},
		{"a Gitea that fails", func(w *world) deps {
			return w.depsWith(func(context.Context, string) (gitwrite.Writer, string, error) {
				return readFails{w.repo}, giteaFix, nil
			})
		}, []string{"read " + rootFix + "infrastructure-facts.yaml: ", "HTTP 500"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "local", "minted")
			_, err := w.runWith(c.set(w))
			wantErr(t, err, c.want...)
			if st := w.status(); st["pivot.base-commit"] != "" || st["pivot.base-inputs"] != "done" {
				t.Errorf("after the refusal the status is %v", st)
			}
			if len(w.repo.Commits()) != 0 {
				t.Errorf("a refused base-commit committed %d times", len(w.repo.Commits()))
			}
		})
	}
}

// TestTheGitLoginReachesTofuOnlyByFile: the pack's repository is private, and
// the fetch of its tree logs in only through git's credential helper, which
// reads the Gitea's login from a file of the run's in-memory folder. The
// Gitea token is in no argument and no environment value of a program the
// run starts, in no form, and the file is gone when the run ends, after a
// success and after a failure before or after the fetch. An address of the
// Gitea that is no http or https address is refused before any fetch.
func TestTheGitLoginReachesTofuOnlyByFile(t *testing.T) {
	login := url.UserPassword("sovereign-ops", giteaFix).String()
	forms := []string{giteaFix, url.QueryEscape(giteaFix), url.PathEscape(giteaFix), login, base64.StdEncoding.EncodeToString([]byte(login))}
	for _, point := range []string{"", "init-module", "plan", "patch:base-commit"} {
		t.Run("fail at "+point, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			w.failAt = point
			if _, err := w.run(); (err != nil) != (point != "") || w.failAt != "" {
				t.Fatalf("the run: %v; the failure at %q was reached: %v", err, point, w.failAt == "")
			}
			if len(w.gitFiles) != 1 {
				t.Fatalf("%d fetches of the pack's tree logged in, want 1", len(w.gitFiles))
			}
			for i, a := range append(append([][]string{}, w.tofuArgs...), w.envs...) {
				for _, f := range forms {
					if strings.Contains(strings.Join(a, "\x00"), f) {
						t.Errorf("program call %d holds the Gitea token as %q: %q", i, f, a)
					}
				}
			}
			if filepath.Base(w.gitFiles[0]) != "git-credentials" || !strings.HasPrefix(w.gitFiles[0], w.cfg.workdir+string(filepath.Separator)) {
				t.Errorf("the login's file %s is not in the run's folder below %s", w.gitFiles[0], w.cfg.workdir)
			}
			if _, err := os.Stat(w.gitFiles[0]); !os.IsNotExist(err) {
				t.Errorf("the login's file %s is still there after the run: %v", w.gitFiles[0], err)
			}
			if left, err := os.ReadDir(w.cfg.workdir); err != nil || len(left) != 0 {
				t.Errorf("the work folder holds %v after the run (%v)", left, err)
			}
		})
	}
	for _, addr := range []string{"ftp://gitea.test", "gitea-http:3000", "http:///no-host"} {
		t.Run("refuse "+addr, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			w.cfg.gitURL = addr
			_, err := w.run()
			// The check of the archive's keys reads the pack's profile before the
			// first sub-step, so it is the first that fetches the tree.
			wantErr(t, err, "read the cloud keys of the custody bundle: log in to the Gitea of the pack's repository: --git-url "+strconv.Quote(addr)+" is not an http or https address")
			for _, a := range w.tofuArgs {
				if strings.HasPrefix(a[len(a)-1], "-from-module=") {
					t.Errorf("the run fetched %v with a refused address", a)
				}
			}
			if st := w.status(); st["pivot.plan-gate"] != "" || st["pivot.state-push"] != "" || st["pivot.credential-install"] != "" {
				t.Errorf("after the refusal the status is %v", st)
			}
		})
	}
}

// TestMintedNeedsProviderIdentity: in mode minted a run whose image lacks
// provider-identity stops before it reads a key or changes anything, and
// names the binary; in mode supplied the run does not look for it.
func TestMintedNeedsProviderIdentity(t *testing.T) {
	w := newWorld(t, "huawei", "minted")
	w.noBin = true
	_, err := w.run()
	wantErr(t, err, "CLOUD_CREDENTIAL_MODE is minted and the binary provider-identity (--provider-identity) is not on PATH: ",
		exec.ErrNotFound.Error())
	if w.logins != 0 || len(w.tofuArgs) != 0 || len(w.rotates) != 0 || len(w.status()) != 1 || strings.Join(w.looked, " ") != "provider-identity" {
		t.Errorf("the refused run logged in %d times, ran tofu %v, rotated %d times, left the status %v and looked for %v",
			w.logins, w.tofuArgs, len(w.rotates), w.status(), w.looked)
	}
	w.noBin, w.looked = false, nil
	_, err = w.run()
	must(t, err)
	if strings.Join(w.looked, " ") != "provider-identity" || len(w.rotates) != 1 {
		t.Errorf("a minted run looked for %v and rotated %d times", w.looked, len(w.rotates))
	}
	w = newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.noBin = true
	_, err = w.run()
	must(t, err)
	if len(w.looked) != 0 {
		t.Errorf("a supplied run looked for %v", w.looked)
	}
}
