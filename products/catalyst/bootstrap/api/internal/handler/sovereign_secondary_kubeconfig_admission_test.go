package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// countedBody counts the bytes a handler reads of what is sent.
type countedBody struct {
	io.Reader
	read int
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

// report posts a region's report and returns the answer and the bytes read of it.
func report(h *Handler, bearer string, body io.Reader, mark func(*http.Request) *http.Request) (*httptest.ResponseRecorder, int) {
	sent := &countedBody{Reader: body}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/sovereign/secondary-kubeconfig", sent)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.HandleSovereignSecondaryKubeconfig(w, mark(r))
	return w, sent.read
}

func unmarked(r *http.Request) *http.Request { return r }

func reportOfRegionB(id string) string {
	raw, _ := json.Marshal(map[string]string{"deploymentId": id, "regionKey": "b-1", "kubeconfigYaml": completeKubeconfigSameCluster})
	return string(raw)
}

func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func deploymentOfTwoRegions(id, bearer string) *Deployment {
	return &Deployment{ID: id, Status: "phase1-watching", kubeconfigBearerHash: deploymentbearer.Hash(bearer), Request: provisioner.Request{
		SovereignFQDN: id + ".example.test", Regions: []provisioner.RegionSpec{{CloudRegion: "a"}, {CloudRegion: "b"}}}}
}

// A caller that may not report is refused before one byte of what it sends is
// read, and nothing is stored. The callers whose bearer is known to nobody here,
// or has ended, are all that can be told without the report.
func TestSecondaryKubeconfig_RefusesACallerBeforeItReads(t *testing.T) {
	const own = "own.example.test"
	for _, c := range []struct {
		name, bearer, fqdn string
		change             func(*Deployment)
		mark               func(*http.Request) *http.Request
		want               int
	}{
		{name: "no bearer", want: http.StatusUnauthorized},
		{name: "a bearer of nobody", bearer: "wrong", want: http.StatusForbidden},
		{name: "a record without a hash", bearer: "right", change: func(d *Deployment) { d.kubeconfigBearerHash = "" }, want: http.StatusForbidden},
		{name: "a hand-over whose wait is over", bearer: "right", change: func(d *Deployment) {
			at := time.Now().Add(-kubeconfigroute.FileWait() - time.Minute)
			d.Result = &provisioner.Result{HandoverFiredAt: &at}
		}, want: http.StatusForbidden},
		{name: "a deployment that is being wiped", bearer: "right", change: func(d *Deployment) { d.wipeInFlight = true }, want: http.StatusForbidden},
		{name: "a wiped deployment", bearer: "right", change: func(d *Deployment) { d.Status = "wiped" }, want: http.StatusForbidden},
		{name: "a Sovereign's own record", bearer: "right", fqdn: own, change: func(d *Deployment) { d.Request.SovereignFQDN = own },
			mark: kubeconfigroute.AsChildRegion, want: http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			h := newCompletenessTestHandler(t, dir)
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			dep := deploymentOfTwoRegions("dep-1", "right")
			if c.change != nil {
				c.change(dep)
			}
			h.deployments.Store("dep-1", dep)
			mark := c.mark
			if mark == nil {
				mark = unmarked
			}
			w, read := report(h, c.bearer, strings.NewReader(reportOfRegionB("dep-1")), mark)
			if w.Code != c.want || read != 0 {
				t.Errorf("%d %s after %d bytes were read, want %d and 0 bytes", w.Code, w.Body, read, c.want)
			}
			if files := filesIn(t, dir); len(files) != 0 {
				t.Errorf("a refused call stored %v", files)
			}
		})
	}
}

// The bearer of one deployment opens the reading only: a report that names
// another deployment is refused by that deployment's own bearer.
func TestSecondaryKubeconfig_ABearerReportsForItsOwnDeploymentOnly(t *testing.T) {
	dir := t.TempDir()
	h := newCompletenessTestHandler(t, dir)
	h.deployments.Store("dep-1", deploymentOfTwoRegions("dep-1", "one"))
	h.deployments.Store("dep-2", deploymentOfTwoRegions("dep-2", "two"))
	if w, _ := report(h, "one", strings.NewReader(reportOfRegionB("dep-2")), unmarked); w.Code != http.StatusForbidden || len(filesIn(t, dir)) != 0 {
		t.Errorf("another deployment's report: %d %s, files %v", w.Code, w.Body, filesIn(t, dir))
	}
	for bearer, id := range map[string]string{"one": "dep-1", "two": "dep-2"} {
		if w, _ := report(h, bearer, strings.NewReader(reportOfRegionB(id)), unmarked); w.Code != http.StatusCreated {
			t.Errorf("%s: %d %s", id, w.Code, w.Body)
		}
	}
}

// A wipe can start while an admitted caller still sends: the report is judged
// again once it is read.
func TestSecondaryKubeconfig_AWipeThatStartsWhileAReportArrives(t *testing.T) {
	dir := t.TempDir()
	h := newCompletenessTestHandler(t, dir)
	dep := deploymentOfTwoRegions("dep-1", "right")
	h.deployments.Store("dep-1", dep)
	wipeStarts := readerFunc(func([]byte) (int, error) {
		dep.mu.Lock()
		dep.wipeInFlight = true
		dep.mu.Unlock()
		return 0, io.EOF
	})
	w, _ := report(h, "right", io.MultiReader(strings.NewReader(reportOfRegionB("dep-1")), wipeStarts), unmarked)
	if w.Code != http.StatusForbidden || len(filesIn(t, dir)) != 0 {
		t.Errorf("%d %s, files %v; want 403 and none", w.Code, w.Body, filesIn(t, dir))
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// endless is a body without an end: a handler that reads all of it never ends,
// so it fails after a megabyte.
type endless struct{ sent int }

func (e *endless) Read(p []byte) (int, error) {
	if e.sent > 1<<20 {
		return 0, errors.New("the handler read on")
	}
	for i := range p {
		p[i] = ' '
	}
	e.sent += len(p)
	return len(p), nil
}

// No more is taken than a report needs, from a region and from the parent, also
// when what is too much follows a whole report.
func TestSecondaryKubeconfig_AReportThatIsTooLarge(t *testing.T) {
	for name, fqdn := range map[string]string{"from a region": "", "from the parent": "own.example.test"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			h := newCompletenessTestHandler(t, dir)
			t.Setenv("SOVEREIGN_FQDN", fqdn)
			h.deployments.Store("dep-1", deploymentOfTwoRegions("dep-1", "right"))
			whole := reportOfRegionB("dep-1")
			w, read := report(h, "right", io.MultiReader(strings.NewReader(whole), &endless{}), unmarked)
			if w.Code != http.StatusRequestEntityTooLarge || read > kubeconfigroute.MaxReportBytes+1 {
				t.Errorf("%d %s after %d bytes, want 413 after at most %d", w.Code, w.Body, read, kubeconfigroute.MaxReportBytes+1)
			}
			if files := filesIn(t, dir); len(files) != 0 {
				t.Errorf("a refused call stored %v", files)
			}
			full := whole + strings.Repeat(" ", kubeconfigroute.MaxReportBytes-len(whole))
			if w, _ := report(h, "right", strings.NewReader(full), unmarked); fqdn == "" && w.Code != http.StatusCreated {
				t.Errorf("a report of exactly the limit: %d %s", w.Code, w.Body)
			}
		})
	}
}

// After a wipe the parent holds no file that led to a cluster of the deployment,
// in either directory. The first-boot logs and every file of another deployment stay.
func TestWipe_LeavesNoFileOfADestroyedCluster(t *testing.T) {
	s5Reset()
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	first, second := t.TempDir(), t.TempDir()
	t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", second)
	st, err := store.New(storeDirForBackgroundWriters(t))
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStoreAndKubeconfigsDir(silentLogger(), &fakePDM{}, st, first)
	const id, other = "0a1b2c3d4e5f6a70", "0a1b2c3d4e5f6a71"
	stay := []string{id + "-cloudinit.log", id + "-cloudinit-cp1.log", other + ".yaml", other + "-rb-1.yaml", other + "-rb-1.peer"}
	for _, dir := range []string{first, second} {
		region := id + "-rb-1"
		for _, n := range append([]string{id + ".yaml", region + ".yaml", filepath.Base(lifecycle.PeerKubeconfigPath(dir, region)),
			filepath.Base(lifecycle.NodeIPPath(dir, region)), "." + region + ".yaml.7.tmp"}, stay...) {
			if err := os.WriteFile(filepath.Join(dir, n), []byte("none"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dep := s5Dep(id, true)
	h.deployments.Store(id, dep)
	h.persistDeployment(dep)

	if w := callWipeDeployment(h, id, "", hetznerWipeBody); w.Code != http.StatusAccepted {
		t.Fatalf("wipe: %d %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)

	if got := reportOf(t, dep); got["tofuDestroyed"] != true || got["recordRetained"] != nil {
		t.Fatalf("the wipe did not end well: %v", got)
	}
	sameSet(t, "the first directory", filesIn(t, first), stay)
	sameSet(t, "the second directory", filesIn(t, second), stay)
}
