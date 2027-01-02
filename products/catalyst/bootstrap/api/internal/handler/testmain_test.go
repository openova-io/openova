package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// pvcDirEnvs are the folders New() reads from the environment and, unset, puts under
// /var/lib/catalyst: the deployment store, the kubeconfigs and the jobs store.
var pvcDirEnvs = []string{"CATALYST_DEPLOYMENTS_DIR", "CATALYST_KUBECONFIGS_DIR", jobs.EnvDir}

// hetznerRoundTrip is how long the Hetzner refusal takes, as a round trip does. It
// keeps TestWipeDeployment_PurgeSurvivesRequestContextCancellation meaningful: a purge
// that ran on the cancelled request context ends at once, with the context's error.
const hetznerRoundTrip = 10 * time.Millisecond

// hetznerRefusesTheTestToken answers a call of the Hetzner purge as Hetzner answers a
// token it does not know: 401 from the Cloud API, 403 InvalidAccessKeyId from Object
// Storage. It waits on the request's context, so a cancelled purge sees the cancellation.
func hetznerRefusesTheTestToken(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(hetznerRoundTrip):
	}
	status, kind, body := http.StatusUnauthorized, "application/json",
		`{"error":{"code":"unauthorized","message":"unable to authenticate"}}`
	if r.URL.Hostname() != "api.hetzner.cloud" {
		status, kind = http.StatusForbidden, "application/xml"
		body = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidAccessKeyId</Code>` +
			`<Message>The Access Key Id you provided does not exist in our records.</Message></Error>`
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {kind}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}, nil
}

// The network seam TestMain sets for every test of the package.
const (
	seamOrgCatalog = "orgCatalog" // the Organization catalog every apps or catalog read asks
)

// TestMain keeps every Handler that New() builds in this package off a shared disk,
// and every test off a live network call whose seam defaults to the network.
//
// As a normal user /var/lib/catalyst cannot be created and New() falls back to memory.
// As root (the CI runner runs its jobs in root containers) it can, and then every New()
// of the test process shares one store: a test restores the records the tests before it
// saved and starts their background work. TestLoad_RejectsInvalidInputUnderConcurrency
// then counted the 10 deployments of TestLoad_TenConcurrentDeploymentsAreIsolated, and
// the reconciler tests raced the Phase-1 watch New() resumed for an earlier test's record.
//
// No user can create a folder under /dev/null, so New() falls back to memory for root
// too. A test that needs a store gives New() its own folder with t.Setenv.
//
// The network: every apps or catalog read asks the Organization catalog at its
// in-cluster address. Outside a cluster it does not answer, so each test waited out the
// budget of the call, 1.5 s per read, and the answer was the same failure every time.
// (The pipeline's lookup of console.<Sovereign FQDN>, 5 s per Organization created, left
// the handler with CTL-202: the organization-controller writes an Organization's names.)
// Here the catalog client's every request is refused at once: the same failure, without
// the wait. It answers only a test that asked for that answer (askSeam, in its fixture or
// itself); a call from any other test, or from a goroutine no test runs on, is written
// down with the seam's name and the test's, and the run fails with every such call
// listed after the tests. A test that needs another answer installs its own stub.
//
// The wipe tests of a Hetzner deployment purge with a token that is not a real one: the
// Cloud API and Object Storage reached over the internet refused it, after a round trip
// of seconds per call. hetznerRefusesTheTestToken gives the same refusal inside the process.
//
// The ClusterMesh loops: one that outlives its test reads the package's seams while a
// later test writes them. The race detector sees that only when the two meet, so the run
// fails for every such loop that still stands after the tests.
//
// The Phase-1 watches: one that outlives its test on a cluster that does not answer waits
// 15 minutes for Flux and then starts the ClusterMesh loop of its regions, so only a run
// longer than that saw the loop. The run fails for the watch itself, whatever its length.
func TestMain(m *testing.M) {
	for _, name := range pvcDirEnvs {
		if err := os.Setenv(name, "/dev/null/handler-tests/"+name); err != nil {
			panic(err)
		}
	}
	orgCatalogTestOverride = &orgCatalogClient{
		baseURL: "http://org-catalog.invalid",
		http: &http.Client{Transport: seamRoundTrip(func(r *http.Request) (*http.Response, error) {
			reachSeam(seamOrgCatalog, r.Method+" "+r.URL.Path)
			return nil, errors.New("connection refused")
		})},
	}
	// The variables document: outside a cluster the process reader cannot
	// read it, and every consumer refuses. The tests run on a cluster that
	// does not hold it, so the compiled defaults stand; a test that needs
	// another answer replaces the seam.
	noDocument := sovvars.NewOf(slog.New(slog.NewTextHandler(io.Discard, nil)), func() (kubernetes.Interface, error) {
		return fake.NewSimpleClientset(), nil
	})
	chartBase = noDocument.ChartBase
	imageRegistryOf = noDocument.ImageRegistry
	parentIssuer = func() string { return handoverjwt.ParentIssuerOf(noDocument.Value) }
	hetzner.Transport = seamRoundTrip(hetznerRefusesTheTestToken)
	provisioner.SetModelKeyRevoker(noModelKey)
	provisioner.SetKeyVault(testsVault) // the keys of a create are sealed; main registers OpenBao
	code := m.Run()
	if trips := takeSeamTrips(nil); len(trips) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d calls reached a network seam of TestMain that their test did not ask for (askSeam):\n", len(trips))
		for _, line := range trips {
			fmt.Fprintln(os.Stderr, "  "+line)
		}
		if code == 0 {
			code = 1
		}
	}
	if left := clusterMeshLoopsLeft(5 * time.Second); len(left) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d ClusterMesh loops outlived the test that started them (end them with sov340Release):\n\n%s\n",
			len(left), strings.Join(left, "\n\n"))
		if code == 0 {
			code = 1
		}
	}
	if left := phase1WatchesLeft(5 * time.Second); len(left) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d Phase-1 watches outlived the test that started them (wait for them with phase1WatchWG, or give the record a watch that ended):\n\n%s\n",
			len(left), strings.Join(left, "\n\n"))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// clusterMeshLoopsLeft returns the stack of every goroutine that runs a
// ClusterMesh loop. One that is ending has until grace to be gone.
func clusterMeshLoopsLeft(grace time.Duration) []string {
	return goroutinesLeft(grace, "runAutoEstablishClusterMesh", "retryStartupClusterMeshReconcile")
}

// phase1WatchesLeft does the same for the Phase-1 watches.
func phase1WatchesLeft(grace time.Duration) []string {
	return goroutinesLeft(grace, "runPhase1Watch")
}

// goroutinesLeft returns the stack of every goroutine that runs one of these
// methods of the Handler, once none is left or grace is over.
func goroutinesLeft(grace time.Duration, methods ...string) []string {
	for deadline := time.Now().Add(grace); ; time.Sleep(10 * time.Millisecond) {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		for n == len(buf) {
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		var left []string
		for _, stack := range strings.Split(string(buf[:n]), "\n\n") {
			if slices.ContainsFunc(methods, func(m string) bool { return strings.Contains(stack, ".(*Handler)."+m+"(") }) {
				left = append(left, stack)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
	}
}

type seamRoundTrip func(*http.Request) (*http.Response, error)

func (f seamRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var (
	seamAsks  sync.Map // "<seam> <top-level test>" of every test that asked
	seamMu    sync.Mutex
	seamTrips []string // one line per call no test asked for
)

// askSeam lets t's test, its subtests included, take the answer TestMain gives
// for seam: a refused connection for orgCatalog.
func askSeam(t testing.TB, seam string) {
	t.Helper()
	top, _, _ := strings.Cut(t.Name(), "/")
	seamAsks.Store(seam+" "+top, true)
}

// reachSeam writes down a call of seam that its test did not ask for.
func reachSeam(seam, arg string) {
	test := callingTest()
	if _, asked := seamAsks.Load(seam + " " + test); asked && test != "" {
		return
	}
	who := test
	if who == "" {
		who = "a goroutine no test runs on:\n" + string(debug.Stack())
	}
	seamMu.Lock()
	seamTrips = append(seamTrips, fmt.Sprintf("%s(%s) reached by %s", seam, arg, who))
	seamMu.Unlock()
}

// takeSeamTrips removes and returns the trips keep does not keep (nil: all).
func takeSeamTrips(keep func(string) bool) (taken []string) {
	seamMu.Lock()
	defer seamMu.Unlock()
	var left []string
	for _, line := range seamTrips {
		if keep != nil && keep(line) {
			left = append(left, line)
		} else {
			taken = append(taken, line)
		}
	}
	seamTrips = left
	return taken
}

// callingTest is the top-level test on whose goroutine the call runs, read from
// the stack; "" when no test function of this package is on it.
func callingTest() string {
	pcs := make([]uintptr, 1024)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		f, more := frames.Next()
		for _, pkg := range []string{"/internal/handler.Test", "/internal/handler_test.Test"} {
			if i := strings.Index(f.Function, pkg); i >= 0 {
				// The seams themselves are closures of TestMain.
				if name, _, _ := strings.Cut("Test"+f.Function[i+len(pkg):], "."); name != "TestMain" {
					return name
				}
			}
		}
		if !more {
			return ""
		}
	}
}

// The seam of TestMain answers a test that did not ask, and writes the call down
// with the seam's name and the test's; once the test asks it answers quietly.
func TestSeamsOfTestMainNameATestThatDidNotAsk(t *testing.T) {
	mine := func(line string) bool { return strings.HasSuffix(line, " reached by "+t.Name()) }
	if pub, _ := orgCatalog().PublishedBySlug(context.Background()); pub != nil {
		t.Fatalf("orgCatalog answered %v; TestMain's seam refuses", pub)
	}
	got := takeSeamTrips(func(line string) bool { return !mine(line) })
	want := []string{
		"orgCatalog(GET /catalog/apps) reached by " + t.Name(),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("trips written down:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The ask ends with the test: a second run in this process (-count=2) begins unasked.
	t.Cleanup(func() { seamAsks.Delete(seamOrgCatalog + " " + t.Name()) })
	askSeam(t, seamOrgCatalog)
	_, _ = orgCatalog().PublishedBySlug(context.Background())
	if got := takeSeamTrips(func(line string) bool { return !mine(line) }); len(got) != 0 {
		t.Fatalf("a test that asked was written down:\n%s", strings.Join(got, "\n"))
	}
}

// noModelKey is the registry of the model keys in the tests, as main registers
// one: it holds no key, so every end of a deployment has its answer (AIP-623).
func noModelKey(context.Context, string, string) error { return nil }
