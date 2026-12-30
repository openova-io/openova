package pivot

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// roomCheck looks, after each init of the real OpenTofu, for the provider of
// the test: no copy of it is in the memory folder, and each folder that needs
// it reaches the one copy of the tree folder.
type roomCheck struct {
	recorder
	t          *testing.T
	work, tree string
	states     int // inits of a state folder that installed the provider
}

const roomProvider = "terraform-provider-room"

func (c *roomCheck) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	out, errOut, code, err := c.recorder.run(ctx, dir, env, stdin, args...)
	if args[0] != "init" {
		return out, errOut, code, err
	}
	copies := func(root string) (found []string) {
		must(c.t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), roomProvider) && !strings.HasSuffix(d.Name(), ".lock") {
				found = append(found, p)
			}
			return err
		}))
		return found
	}
	if in := copies(c.work); len(in) != 0 {
		c.t.Errorf("tofu init unpacked a provider into the memory folder: %v", in)
	}
	if in := copies(c.tree); len(in) > 1 {
		c.t.Errorf("the tree folder holds the provider %d times: %v", len(in), in)
	}
	if reach, _ := filepath.Glob(filepath.Join(dir, ".terraform/providers/*/*/*/*/*", roomProvider+"*")); len(reach) == 1 && strings.HasPrefix(dir, c.work) {
		c.states++
	}
	return out, errOut, code, err
}

// TestRealProvidersStayOutOfMemory: a run that reads the state again which an
// earlier run pushed installs the providers of its resources. They go once to
// the tree folder, on the disk, and never to the work folder, which is memory
// and smaller than the providers of a second cloud.
func TestRealProvidersStayOutOfMemory(t *testing.T) {
	r := newRealRig(t)
	r.w.cfg.treeDir = t.TempDir()
	// The mirror holds the provider packed, as a registry serves it.
	mirror := t.TempDir()
	pkg := filepath.Join(mirror, "registry.opentofu.org/example/room")
	must(t, os.MkdirAll(pkg, 0o700))
	f, err := os.Create(filepath.Join(pkg, fmt.Sprintf("%s_1.0.0_%s_%s.zip", roomProvider, runtime.GOOS, runtime.GOARCH))) // #nosec G304 -- a file of the test's folder
	must(t, err)
	z := zip.NewWriter(f)
	h := &zip.FileHeader{Name: roomProvider + "_v1.0.0"}
	h.SetMode(0o755)
	e, err := z.CreateHeader(h)
	must(t, err)
	_, err = e.Write([]byte("not a program\n"))
	must(t, err)
	must(t, z.Close())
	must(t, f.Close())
	must(t, os.WriteFile(r.tofurc, []byte(fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror)), 0o600))
	// The bootstrap state holds a resource of that provider.
	var state map[string]interface{}
	must(t, json.Unmarshal(r.bootstrap, &state))
	resources, _ := state["resources"].([]interface{})
	state["resources"] = append(resources, map[string]interface{}{"mode": "managed", "type": "room_disk", "name": "a",
		"provider":  `provider["registry.opentofu.org/example/room"]`,
		"instances": []interface{}{map[string]interface{}{"schema_version": 0, "attributes": map[string]interface{}{"id": "a"}}}})
	raw, err := json.Marshal(state)
	must(t, err)
	files, err := json.Marshal(map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString(raw),
		"tofu.auto.tfvars.json": base64.StdEncoding.EncodeToString(custodyTfvars())})
	must(t, err)
	r.bao.kv[custodyPath]["files"] = string(files)

	check := &roomCheck{recorder: recorder{r, execRunner{bin: r.tofu, cliConfig: r.tofurc}}, t: t, work: r.w.cfg.workdir, tree: r.w.cfg.treeDir}
	// The provider is no program, so each run ends at the plan gate, behind the
	// state: the first pushes it, the second reads it again.
	for i, want := range []string{"state-push: pushed to the empty ", "state-push: done before; "} {
		ev, err := r.w.runWith(deps{cluster: r.w, identity: identityFake{r.w}, tofu: check,
			login: func(ctx context.Context) (store, string, error) {
				return baoLogin(ctx, &http.Client{Timeout: 10 * time.Second}, r.w.cfg.baoAddr, "sovereign-ops", r.jwt)
			}, git: r.w.git, peer: r.w.peerLogin, bringUp: r.w.upRegions(&r.w.upLog)})
		if err == nil || !strings.HasPrefix(err.Error(), "plan-gate: ") || len(ev) != 2 || !strings.HasPrefix(ev[1], want) {
			t.Fatalf("run %d: want %q and a stop at the plan gate, got %q, %v", i+1, want, ev, err)
		}
	}
	if check.states != 1 {
		t.Errorf("%d inits of a state folder installed the provider, want the one of the second run", check.states)
	}
}
