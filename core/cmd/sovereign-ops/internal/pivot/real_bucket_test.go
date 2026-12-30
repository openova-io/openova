package pivot

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// memS3 is an object store in memory: OpenTofu's s3 back end reads and writes
// it as it does the Sovereign's bucket. An object nobody wrote answers 404
// NoSuchKey.
type memS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // by /<bucket>/<key>
}

func (s *memS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.objects[r.URL.Path] = b
	case http.MethodGet, http.MethodHead:
		if strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0 { // tofu init lists the bucket's workspaces: none
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return
		}
		b, ok := s.objects[r.URL.Path]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			}
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.Header().Set("ETag", `"fixture"`)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	default:
		w.WriteHeader(http.StatusForbidden)
	}
}

func (s *memS3) object(path string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[path]
}

// applied is the state of module, applied in a folder of its own.
func (r *realRig) applied(t *testing.T, module string) []byte {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o600))
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TF_CLI_CONFIG_FILE=" + r.tofurc, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1"}
	runProgram(t, dir, env, r.tofu, "init", "-input=false", "-no-color")
	runProgram(t, dir, env, r.tofu, "apply", "-input=false", "-auto-approve", "-no-color")
	b, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate")) // #nosec G304 -- the state of the test module
	must(t, err)
	return b
}

// twoClouds gives the rig a bootstrap unit and a further cloud, so a run moves
// three states: the base's, the unit's and the further cloud's. It returns the
// bootstrap state of each by its key.
func (r *realRig) twoClouds(t *testing.T) map[string][]byte {
	t.Helper()
	unitMod := "resource \"terraform_data\" \"access\" { input = \"" + stateMarker + "\" }\n"
	awsMod := "resource \"terraform_data\" \"peer\" { input = \"" + stateMarker + "\" }\n"
	mixedWorld(r.w, awsValuesFix)
	base, err := os.ReadFile(filepath.Join(repoRoot, "infra", "providers", "huawei", "workspaces", "base.yaml"))
	must(t, err)
	for name, body := range map[string]string{"huawei/pack.yaml": "spec:\n  bootstrapUnits: [" + unitFix + "]\n", "huawei/day2/" + unitFix + "/main.tf": unitMod, "huawei/workspaces/base.yaml": string(base),
		"aws/main.tf": awsMod, "aws/profile.yaml": r.w.packs["aws"]["profile.yaml"], "aws/workspaces/cloud-values.yaml": awsValuesFix} {
		p := filepath.Join(r.repo, "infra/providers", name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, []byte(body), 0o600))
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test"}
	runProgram(t, r.repo, env, "git", "checkout", "-q", "v1.4.0")
	runProgram(t, r.repo, env, "git", "add", "infra")
	runProgram(t, r.repo, env, "git", "commit", "-q", "--no-gpg-sign", "-m", "two clouds")
	runProgram(t, r.repo, env, "git", "tag", "two-clouds")
	r.w.cms["flux-system/sovereign-release"]["GITOPS_REVISION"] = "two-clouds"

	states := map[string][]byte{stateKey: r.bootstrap, unitKeyFix: r.applied(t, unitMod), awsKeyName: r.applied(t, awsMod)}
	r.w.kv[custodyPath] = r.bao.kv[custodyPath]
	r.w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/terraform.tfstate": states[unitKeyFix], "tofu-state/" + unitFix + "/" + varsName: unitTfvars(),
		awsFolder + "terraform.tfstate": states[awsKeyName], awsFolder + varsName: awsTfvars()})
	return states
}

// TestRealFirstPushOverS3: the first pivot of a Sovereign of two clouds finds
// no object at any of its state keys. With the s3 back end the production
// writes, OpenTofu then pulls a document without a lineage, a serial or a
// resource, where the local back end of the other tests pulls nothing, and
// gives the first object a lineage of its own. The run passes every sub-step,
// each object is encrypted and opens to its bootstrap state, and the next run
// does nothing.
func TestRealFirstPushOverS3(t *testing.T) {
	r := newRealRig(t)
	s3 := &memS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(s3)
	t.Cleanup(srv.Close)
	r.w.cfg.backend = "" // the back end of the bucket, as in production
	kit := r.w.cms["flux-system/sovereign-variables"]
	kit["OBJECT_STORAGE_ENDPOINT"] = srv.URL
	at := func(key string) string { return "/" + kit["OBJECT_STORAGE_BUCKET"] + "/" + key }
	states := r.twoClouds(t)

	ev, err := r.run(t)
	must(t, err)
	if len(ev) != 5 {
		t.Errorf("the first run did not pass its five sub-steps: %q", ev)
	}
	objects := map[string][]byte{}
	for key, bootstrap := range states {
		if !strings.Contains(strings.Join(ev, "\n"), "pushed to the empty "+key) {
			t.Errorf("the first run did not push to the empty %s: %q", key, ev)
		}
		objects[key] = s3.object(at(key))
		if bytes.Contains(objects[key], []byte(stateMarker)) {
			t.Errorf("%s holds the state in clear", key)
		}
		plain, err := decryptObject(r.bao.master, objects[key])
		if err != nil {
			t.Fatalf("%s does not open with the Sovereign's transit key: %v", key, err)
		}
		got, err := parseState(plain)
		must(t, err)
		want, err := parseState(bootstrap)
		must(t, err)
		gotSum, err := got.sum()
		must(t, err)
		wantSum, err := want.sum()
		must(t, err)
		if got.Lineage != want.Lineage || got.Serial < want.Serial || gotSum != wantSum {
			t.Errorf("%s opens to another state than the bootstrap run's: lineage %s at serial %d", key, got.Lineage, got.Serial)
		}
	}

	ev, err = r.run(t)
	must(t, err)
	for _, e := range ev {
		if !strings.Contains(e, ": done before; ") {
			t.Errorf("the second run did %q", e)
		}
	}
	for key, obj := range objects {
		if !bytes.Equal(s3.object(at(key)), obj) {
			t.Errorf("the second run wrote %s again", key)
		}
	}
}
