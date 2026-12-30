package closure

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// dialling counts the dials of each address and lets fail those that down says.
func dialling(t *testing.T, down func(address string) bool) func(address string) int {
	t.Helper()
	var mu sync.Mutex
	n, was := map[string]int{}, dialHost
	dialHost = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		n[address]++
		mu.Unlock()
		if down(address) {
			return nil, errors.New("no route to host")
		}
		return was(ctx, network, address)
	}
	t.Cleanup(func() { dialHost = was })
	return func(address string) int {
		mu.Lock()
		defer mu.Unlock()
		return n[address]
	}
}

// Both places of a registry throttle an image, again and again, for as long as
// they like within the bound of the copy: the image arrives.
func TestGoesOnWhileARegistryThrottles(t *testing.T) {
	r := newRegion(t)
	d := r.amd64Layer()
	for _, f := range []*fake{r.first, r.second} {
		n := 0
		f.locked(func() {
			f.refuse = func(_, ref string) (int, string, string) {
				if ref != d {
					return 0, "", ""
				}
				if n++; n <= 15 {
					return http.StatusTooManyRequests, "", ""
				}
				return 0, "", ""
			}
		})
	}
	r.mustRun(t, version, r.dest)
	if at := r.pulls(t, r.dest, "linux/amd64"); at != r.index {
		t.Errorf("the tag holds %s", at)
	}
}

// An artifact that waits for its registry holds up no other: with one worker the
// pack is copied while the chart is refused, whichever of them began.
func TestAPauseHoldsUpNoOtherArtifact(t *testing.T) {
	x := newFixture(t)
	o := x.opts(t)
	o.Workers = 1
	x.origin.locked(func() {
		chart := false
		x.origin.refuse = func(repo, _ string) (int, string, string) {
			switch {
			case repo == packRep && !chart:
				return http.StatusServiceUnavailable, "", ""
			case repo == chartRep && !has(x.dest.state(), "manifest "+packRep+"@"):
				chart = true
				return http.StatusServiceUnavailable, "", ""
			}
			return 0, "", ""
		}
	})
	if ev, err := Run(context.Background(), o); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
}

// A registry that names a time beyond the bound of the copy is not waited for.
func TestDoesNotWaitBeyondTheBound(t *testing.T) {
	r := newRegion(t)
	for _, f := range []*fake{r.first, r.second} {
		f.locked(func() {
			f.refuse = func(string, string) (int, string, string) { return http.StatusTooManyRequests, "21600", "" }
		})
	}
	began := time.Now()
	if _, err := r.run(t, version, r.dest); !errors.Is(err, ops.ErrTransient) || time.Since(began) > retryBound/2 {
		t.Errorf("%v after %s", err, time.Since(began))
	}
	if n := r.first.tries("GET ") + r.second.tries("GET "); n != 2 {
		t.Errorf("the throttling places were asked %d times", n)
	}
}

// Every request of the copy that is answered HTTP 429 gives the registry its
// rest, a write to the Sovereign's registry too, for the whole time it names.
func TestEveryThrottledRequestGivesARest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, d := context.Background(), digest([]byte("x"))
	for name, ask := range map[string]func(*registry) error{
		"has":         func(r *registry) error { _, err := r.has(ctx, "manifests", "a/b", d); return err },
		"tags":        func(r *registry) error { _, err := r.tags(ctx, "a/b"); return err },
		"putManifest": func(r *registry) error { return r.putManifest(ctx, "a/b", d, ociIndexType, []byte("{}")) },
		"pushBlob":    func(r *registry) error { return r.pushBlob(ctx, "a/b", d, "") },
		"manifest":    func(r *registry) error { _, _, _, err := r.manifest(ctx, "a/b", d); return err },
	} {
		r, err := newRegistry(strings.TrimPrefix(srv.URL, "http://"), "http", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := ask(r); !errors.Is(err, ops.ErrTransient) || r.restsFor() < 19*time.Minute {
			t.Errorf("%s: %v, rests for %s", name, err, r.restsFor())
		}
	}
}

// The first place of a registry sends its files to a host nobody reaches. It is
// dialled in a few rounds and not for every file, the copy goes on at the next
// place, and its last lines name the host.
func TestDialsAnUnreachableHostAFewTimes(t *testing.T) {
	const dead = "files.example.invalid:443"
	n := dialling(t, func(a string) bool { return a == dead })
	r := newRegion(t)
	r.first.locked(func() { r.first.redirect = "https://files.example.invalid" })
	ev := r.mustRun(t, version, r.dest)
	if d := r.pulls(t, r.dest, "linux/arm64"); d != r.index {
		t.Errorf("the tag holds %s", d)
	}
	if n(dead) == 0 || n(dead) > dialRounds {
		t.Errorf("the host was dialled %d times", n(dead))
	}
	if !has(ev, "not reached: "+dead+" (no route to host)") {
		t.Errorf("evidence %q", ev)
	}
}

// An artifact whose only place is on such a host fails after the rounds, long
// before the bound of the copy, and is named with the host.
func TestGivesUpAHostThatIsNeverReached(t *testing.T) {
	r := newRegion(t)
	gone := map[string]bool{r.first.host(): true, r.second.host(): true}
	n := dialling(t, func(a string) bool { return gone[a] })
	began := time.Now()
	ev, err := r.run(t, version, r.dest)
	if err == nil || !strings.Contains(err.Error(), "it is not dialled again in this run after 6 rounds of dials: no route to host") || time.Since(began) > retryBound/2 {
		t.Errorf("%v after %s", err, time.Since(began))
	}
	for h := range gone {
		if n(h) != dialRounds || !has(ev, h+" (no route to host)") {
			t.Errorf("%s was dialled %d times; evidence %q", h, n(h), ev)
		}
	}
}

func TestDialsOfOneRegistry(t *testing.T) {
	down := map[string]bool{"a:443": true}
	n := dialling(t, func(a string) bool { return down[a] })
	was := dialHost
	dialHost = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "slow:443" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if !down[address] {
			c, _ := net.Pipe()
			return c, nil
		}
		return was(ctx, network, address)
	}
	ctx := context.Background()
	untilRested := func(d *dials, address string) error {
		time.Sleep(max(d.rest(address), 0) + time.Millisecond)
		_, err := d.connect(ctx, "tcp", address)
		return err
	}

	// Side by side: one round, and the next dial waits for the rest.
	d := newDials()
	for range 20 {
		if _, err := d.connect(ctx, "tcp", "a:443"); err == nil || errors.Is(err, errGone) {
			t.Fatal(err)
		}
	}
	if n("a:443") > 3 {
		t.Errorf("a resting host was dialled %d times", n("a:443"))
	}
	// Reached again: the count begins anew.
	down["a:443"] = false
	if err := untilRested(d, "a:443"); err != nil || len(d.hold) != 0 {
		t.Errorf("%v, holds %v", err, d.hold)
	}
	down["a:443"] = true
	for i := range dialRounds {
		if err := untilRested(d, "a:443"); err == nil || errors.Is(err, errGone) {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	if err := untilRested(d, "a:443"); !errors.Is(err, errGone) || again(ops.Transient(err)) {
		t.Errorf("after the rounds: %v", err)
	}
	if _, err := d.connect(ctx, "tcp", "b:443"); err != nil {
		t.Errorf("another host: %v", err)
	}
	// The Sovereign's own registry is dialled as long as the run lasts.
	own := newDials()
	own.keep = true
	for range dialRounds + 2 {
		if err := untilRested(own, "a:443"); errors.Is(err, errGone) {
			t.Fatal(err)
		}
	}
	// A dial ends by itself; the end of the run says nothing of the host.
	bound := dialBound
	dialBound = 20 * time.Millisecond
	defer func() { dialBound = bound }()
	if _, err := d.connect(ctx, "tcp", "slow:443"); !errors.Is(err, context.DeadlineExceeded) || d.rest("slow:443") <= -time.Second || d.hold["slow:443"] == nil {
		t.Errorf("a dial without an answer: %v", err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := newDials().connect(ended, "tcp", "slow:443"); err == nil {
		t.Error("a dial of an ended run")
	}
}

// The address of a redirect is signed: whoever has it reads the file. A failure
// there is told by host and path.
func TestTellsNoSignedAddress(t *testing.T) {
	trap := httptest.NewServer(http.NotFoundHandler())
	defer trap.Close()
	for name, to := range map[string]string{"not reached": "https://files.example.invalid", "without TLS": trap.URL} {
		t.Run(name, func(t *testing.T) {
			dialling(t, func(a string) bool { return strings.HasPrefix(a, "files.") })
			r := newRegion(t)
			r.first.locked(func() { r.first.redirect = to + "/signed?X-Amz-Signature=s3cr3t&for=" })
			ev := r.mustRun(t, version, r.dest)
			said := fmt.Sprint(ev) + r.log.String()
			if strings.Contains(said, "s3cr3t") || strings.Contains(said, "X-Amz") || !strings.Contains(r.log.String(), to+"/signed") {
				t.Errorf("the run says\n%s", said)
			}
		})
	}
	for in, want := range map[string]string{
		`Get "https://h/p?a=b&c=d": dial tcp: refused`:  `Get "https://h/p": dial tcp: refused`,
		`GET https://h/p?a=b:c: no answer`:              `GET https://h/p: no answer`,
		`header "https://h/p?a=\"b c": invalid`:         `header "https://h/p": invalid`,
		`GET https://h/p: the registry answered HTTP 5`: `GET https://h/p: the registry answered HTTP 5`,
	} {
		if got := (unsigned{errors.New(in)}).Error(); got != want {
			t.Errorf("%s\n%s, want\n%s", in, got, want)
		}
	}
	u, err := url.Parse("http://h/p?X-Amz-Signature=s3cr3t")
	if err != nil {
		t.Fatal(err)
	}
	if err := (&registry{scheme: "https", host: "r"}).keepTLS(u); err == nil || !strings.HasPrefix(err.Error(), "r names http://h/p: ") {
		t.Errorf("an address without TLS: %v", err)
	}
}

// Whether an artifact is there is asked by its manifest at every registry the
// copy reads: a registry that is a proxy fetches the whole layer it is asked
// about. A layer is asked for there only to copy it, and a second run asks for none.
func TestAsksASourceForNoLayerToLearnWhetherItIsThere(t *testing.T) {
	w := newWorld(t)
	run := append(w.flags(t), w.args(t, w.origin)...)
	sources := []*fake{w.origin, w.parent, w.public, w.xpkg, w.vendor}
	layers := func(method string) (out []string) {
		for _, f := range sources {
			f.locked(func() {
				for _, q := range f.reqs {
					if strings.HasPrefix(q, method) && strings.Contains(q, "/blobs/") {
						out = append(out, q)
					}
				}
			})
		}
		return out
	}
	for i := range 2 {
		for _, f := range sources {
			f.clearLog()
		}
		if ev, err := Main(context.Background(), run, &strings.Builder{}); err != nil {
			t.Fatalf("%q, %v", ev, err)
		}
		if asked := layers("HEAD "); len(asked) != 0 {
			t.Errorf("run %d asked whether a layer is there: %q", i+1, asked)
		}
	}
	// The bill, its signature and the kit's are what a run must read again.
	if got := slices.DeleteFunc(layers("GET "), func(q string) bool { return strings.Contains(q, bomRepo) || strings.Contains(q, kitRepo) }); len(got) != 0 {
		t.Errorf("the second run read %q", got)
	}
}

// A cut that lacks the platform of a node here is named and fails the check. A
// copy that is told of the node brings the whole image, also without --platforms.
func TestNamesThePlatformANodeLacks(t *testing.T) {
	r := newRegion(t)
	r.mustRun(t, version, r.dest, "--platforms", "linux/amd64")
	ev, err := r.check(version, r.dest)
	if err != nil || !has(ev, "; 1 images are held for linux/amd64 alone") {
		t.Errorf("the check that knows no node: %q, %v", ev, err)
	}
	if err := r.verify(t, version, r.dest, "--node-platforms", "linux/amd64,windows/amd64"); err != nil {
		t.Errorf("a platform the release has not: %v", err)
	}
	want := toolPath + "@" + r.index + " is held without linux/arm64, which nodes here have"
	if err := r.verify(t, version, r.dest, "--node-platforms", "linux/amd64,linux/arm64"); err == nil || !strings.Contains(err.Error(), want) || errors.Is(err, ops.ErrTransient) {
		t.Errorf("error %v, want %q", err, want)
	}
	r.mustRun(t, version, r.dest, "--node-platforms", "linux/amd64,linux/arm64")
	if d := r.pulls(t, r.dest, "linux/arm64"); d != r.index {
		t.Errorf("the tag holds %s", d)
	}
	if err := r.verify(t, version, r.dest, "--node-platforms", "linux/arm64"); err != nil {
		t.Error(err)
	}
}

// An image that lost a manifest on the Sovereign's registry fails the check, and
// the next copy brings it again, in the form it had.
func TestCopiesALostManifestAgain(t *testing.T) {
	for name, more := range map[string][]string{"whole": nil, "a cut": {"--platforms", "linux/amd64"}} {
		t.Run(name, func(t *testing.T) {
			r := newRegion(t)
			r.mustRun(t, version, r.dest, more...)
			was, lost := r.holds(r.dest), r.of["linux/amd64"][0]
			r.dest.locked(func() { delete(r.dest.manifests[toolPath], lost) })
			if err := r.verify(t, version, r.dest); err == nil || !strings.Contains(err.Error(), toolPath+"@"+lost+" is absent") {
				t.Errorf("the check: %v", err)
			}
			r.mustRun(t, version, r.dest, more...)
			r.pulls(t, r.dest, "linux/amd64")
			if got := r.holds(r.dest); !slices.Equal(got, was) {
				t.Errorf("the registry holds %q, want %q", got, was)
			}
		})
	}
}

// A login that a public registry refuses is left out there; at any other
// registry its refusal stands.
func TestReadsWhatIsPublicWithoutARefusedLogin(t *testing.T) {
	f := newFake(t)
	d := f.image("a/b", "x")
	login := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	f.locked(func() { f.login, f.bearer, f.public = login("u:new"), true, true })
	for _, open := range []bool{true, false} {
		r := f.client(login("u:old"))
		r.open = open
		if _, _, _, err := r.manifest(context.Background(), "a/b", d); (err == nil) != open {
			t.Errorf("public %t: %v", open, err)
		}
	}
	f.locked(func() { f.public = false })
	r := f.client(login("u:old"))
	r.open = true
	var s *statusError
	if _, _, _, err := r.manifest(context.Background(), "a/b", d); !errors.As(err, &s) || s.code != http.StatusUnauthorized {
		t.Errorf("a closed registry: %v", err)
	}
}
