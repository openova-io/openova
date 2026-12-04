package handler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// pvcDirEnvs are the folders New() reads from the environment and, unset, puts under
// /var/lib/catalyst: the deployment store, the kubeconfigs and the jobs store.
var pvcDirEnvs = []string{"CATALYST_DEPLOYMENTS_DIR", "CATALYST_KUBECONFIGS_DIR", jobs.EnvDir}

// The two network seams TestMain sets for every test of the package.
const (
	seamConsoleLookup = "lookupHostFn" // the Sovereign console record each created Organization resolves
	seamOrgCatalog    = "orgCatalog"   // the Organization catalog every apps or catalog read asks
)

// TestMain keeps every Handler that New() builds in this package off a shared disk,
// and every test off two live network calls whose seams default to the network.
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
// The network: every Organization the pipeline creates resolves console.<Sovereign FQDN>
// through lookupHostFn, and every apps or catalog read asks the Organization catalog at
// its in-cluster address. Outside a cluster neither answers, so each test waited out the
// budget of the call, 5 s per Organization created and 1.5 s per read: about 200 s of
// the package's 670 s (measured with -race on 4 December 2026), and the answer was the
// same failure every time. Here lookupHostFn answers "no such host" at once and the
// catalog client's every request is refused at once: the same failures, without the
// wait. They answer only a test that asked for that answer (askSeam, in its fixture or
// itself); a call from any other test, or from a goroutine no test runs on, is written
// down with the seam's name and the test's, and the run fails with every such call
// listed after the tests. A test that needs another answer installs its own stub.
func TestMain(m *testing.M) {
	for _, name := range pvcDirEnvs {
		if err := os.Setenv(name, "/dev/null/handler-tests/"+name); err != nil {
			panic(err)
		}
	}
	lookupHostFn = func(_ context.Context, host string) ([]string, error) {
		reachSeam(seamConsoleLookup, host)
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	orgCatalogTestOverride = &orgCatalogClient{
		baseURL: "http://org-catalog.invalid",
		http: &http.Client{Transport: seamRoundTrip(func(r *http.Request) (*http.Response, error) {
			reachSeam(seamOrgCatalog, r.Method+" "+r.URL.Path)
			return nil, errors.New("connection refused")
		})},
	}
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
	os.Exit(code)
}

type seamRoundTrip func(*http.Request) (*http.Response, error)

func (f seamRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var (
	seamAsks  sync.Map // "<seam> <top-level test>" of every test that asked
	seamMu    sync.Mutex
	seamTrips []string // one line per call no test asked for
)

// askSeam lets t's test, its subtests included, take the answer TestMain gives
// for seam: "no such host" for lookupHostFn, a refused connection for orgCatalog.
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

// The seams of TestMain answer a test that did not ask, and write the call down
// with the seam's name and the test's; once the test asks they answer quietly.
func TestSeamsOfTestMainNameATestThatDidNotAsk(t *testing.T) {
	mine := func(line string) bool { return strings.HasSuffix(line, " reached by "+t.Name()) }
	if _, err := lookupHostFn(context.Background(), "console.t99.omani.works"); err == nil {
		t.Fatal("lookupHostFn answered an address; TestMain's seam answers no such host")
	}
	if pub, _ := orgCatalog().PublishedBySlug(context.Background()); pub != nil {
		t.Fatalf("orgCatalog answered %v; TestMain's seam refuses", pub)
	}
	got := takeSeamTrips(func(line string) bool { return !mine(line) })
	want := []string{
		"lookupHostFn(console.t99.omani.works) reached by " + t.Name(),
		"orgCatalog(GET /catalog/apps) reached by " + t.Name(),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("trips written down:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	askSeam(t, seamConsoleLookup)
	askSeam(t, seamOrgCatalog)
	_, _ = lookupHostFn(context.Background(), "console.t99.omani.works")
	_, _ = orgCatalog().PublishedBySlug(context.Background())
	if got := takeSeamTrips(func(line string) bool { return !mine(line) }); len(got) != 0 {
		t.Fatalf("a test that asked was written down:\n%s", strings.Join(got, "\n"))
	}
}
