package sovvars

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream/switched"
)

// schemaPath is the published schema of contract C5, from this directory.
const schemaPath = "../../../../../../../docs/contracts/c5-upstream-variables.schema.json"

// schemaDefault returns the default the published schema gives key.
func schemaDefault(t *testing.T, key string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(schemaPath))
	if err != nil {
		t.Fatalf("read the schema: %v", err)
	}
	var doc struct {
		Properties map[string]struct {
			Default *string `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the schema: %v", err)
	}
	p, ok := doc.Properties[key]
	if !ok || p.Default == nil {
		t.Fatalf("%s: the schema holds no default", key)
	}
	return *p.Default
}

// TestRelayPortDefaultIsTheContracts: the port this package gives an absent
// or empty MAIL_RELAY_PORT is the default of the published schema.
func TestRelayPortDefaultIsTheContracts(t *testing.T) {
	if d := schemaDefault(t, "MAIL_RELAY_PORT"); d != relayPortDefault {
		t.Fatalf("this package's default is %q, the schema's is %q", relayPortDefault, d)
	}
}

func document(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables"},
		Data:       data,
	}
}

// absent, as a value given to valid, removes the key.
const absent = "\x00absent"

// valid is a document that holds every key the contract requires, local
// mail, with the keys of with set over it; a key set to absent is removed.
func valid(with map[string]string) map[string]string {
	data := map[string]string{
		"ORIGIN_PARENT_FQDN":   "alpha.example.org",
		"REGISTRY_HOST":        "registry.alpha.example.org",
		"REGISTRY_PATH_CHARTS": "openova-io",
		"MAIL_MODE":            "local",
	}
	for k, v := range with {
		if v == absent {
			delete(data, k)
		} else {
			data[k] = v
		}
	}
	return data
}

// invalid is every form of a present document the contract refuses: a
// required key missing, blank, with a value outside its set or in the wrong
// case, and a relay mode without a usable host or port.
var invalid = map[string]map[string]string{
	"ORIGIN_PARENT_FQDN missing":         valid(map[string]string{"ORIGIN_PARENT_FQDN": absent}),
	"ORIGIN_PARENT_FQDN not a host":      valid(map[string]string{"ORIGIN_PARENT_FQDN": "a_b.example.org"}),
	"REGISTRY_HOST missing":              valid(map[string]string{"REGISTRY_HOST": absent}),
	"REGISTRY_HOST blank":                valid(map[string]string{"REGISTRY_HOST": "  "}),
	"REGISTRY_HOST with a scheme":        valid(map[string]string{"REGISTRY_HOST": "https://registry.alpha.example.org"}),
	"REGISTRY_PATH_CHARTS missing":       valid(map[string]string{"REGISTRY_PATH_CHARTS": absent}),
	"REGISTRY_PATH_CHARTS blank":         valid(map[string]string{"REGISTRY_PATH_CHARTS": ""}),
	"REGISTRY_PATH_CHARTS empty part":    valid(map[string]string{"REGISTRY_PATH_CHARTS": "mirror//charts"}),
	"REGISTRY_PATH_CHARTS in capitals":   valid(map[string]string{"REGISTRY_PATH_CHARTS": "OpenOva-IO"}),
	"MAIL_MODE missing":                  valid(map[string]string{"MAIL_MODE": absent}),
	"MAIL_MODE blank":                    valid(map[string]string{"MAIL_MODE": ""}),
	"MAIL_MODE not a mode":               valid(map[string]string{"MAIL_MODE": "smtp"}),
	"MAIL_MODE RELAY in capitals":        valid(map[string]string{"MAIL_MODE": "RELAY", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}),
	"relay with MAIL_RELAY_HOST missing": valid(map[string]string{"MAIL_MODE": "relay"}),
	"relay with MAIL_RELAY_HOST blank":   valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": " "}),
	"relay with MAIL_RELAY_HOST bad":     valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org\n  evil: true"}),
	"relay with MAIL_RELAY_PORT bad":     valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org", "MAIL_RELAY_PORT": "65536"}),
}

// TestAnInvalidDocumentIsUnknown: each invalid form, with no earlier
// answer, makes every reading ErrUnknown and logs the key it refuses; a
// valid document and the kit keys alone (not found) are answers.
func TestAnInvalidDocumentIsUnknown(t *testing.T) {
	for name, data := range invalid {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			cs := fake.NewSimpleClientset(document(data))
			r := newReader(slog.New(slog.NewTextHandler(&logged, nil)), func() (kubernetes.Interface, error) { return cs, nil }, newClock().now, RefreshTimeout)
			if v, ok, err := r.Value("ORIGIN_PARENT_FQDN"); !errors.Is(err, ErrUnknown) || v != "" || ok {
				t.Errorf("Value = %q, %v, %v; want ErrUnknown", v, ok, err)
			}
			if v, ok, err := r.ChartBase(); !errors.Is(err, ErrUnknown) || v != "" || ok {
				t.Errorf("ChartBase = %q, %v, %v; want ErrUnknown", v, ok, err)
			}
			if relay, ok, err := r.MailRelay(); !errors.Is(err, ErrUnknown) || relay != (Relay{}) || ok {
				t.Errorf("MailRelay = %+v, %v, %v; want ErrUnknown", relay, ok, err)
			}
			key := strings.Fields(strings.TrimPrefix(name, "relay with "))[0]
			if !strings.Contains(logged.String(), "the document is invalid") || !strings.Contains(logged.String(), key) {
				t.Errorf("the warning does not name %s: %q", key, logged.String())
			}
		})
	}
	for name, data := range map[string]map[string]string{
		"valid, local":                  valid(nil),
		"valid, none":                   valid(map[string]string{"MAIL_MODE": "none"}),
		"valid, parent":                 valid(map[string]string{"MAIL_MODE": "parent"}),
		"valid, a root (no parent)":     valid(map[string]string{"ORIGIN_PARENT_FQDN": ""}),
		"valid, relay without a port":   valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}),
		"the kit keys alone: not found": {"CATALOG_URL": "https://catalog.alpha.example.org", "CILIUM_K8S_SERVICE_HOST": "10.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := over(fake.NewSimpleClientset(document(data)), newClock()).ChartBase(); err != nil {
				t.Fatalf("ChartBase: %v; want an answer", err)
			}
		})
	}
}

// clock is a settable time, safe for concurrent use.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Unix(0, 0)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

// over returns a reader of cs.
func over(cs kubernetes.Interface, c *clock) *Reader {
	return newReader(discard(), func() (kubernetes.Interface, error) { return cs, nil }, c.now, RefreshTimeout)
}

// refusing makes every read of a ConfigMap on cs fail with err while fail
// holds (always when fail is nil).
func refusing(cs *fake.Clientset, err error, fail *atomic.Bool) *fake.Clientset {
	cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail == nil || fail.Load() {
			return true, nil, err
		}
		return false, nil, nil
	})
	return cs
}

var gvr = schema.GroupResource{Resource: "configmaps"}

// The answers of an API server that could not read the document.
var (
	forbidden   = apierrors.NewForbidden(gvr, "sovereign-variables", errors.New("no access"))
	serverError = apierrors.NewInternalError(errors.New("etcd is down"))
	timedOut    = apierrors.NewTimeoutError("the read took too long", 1)
)

// noClient is a reader whose cluster client cannot be made.
func noClient(c *clock) *Reader {
	return newReader(discard(), func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }, c.now, RefreshTimeout)
}

// settle waits for the refresh in flight, if any.
func settle(r *Reader) {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

// within fails the test when f does not return within d.
func within(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	ended := make(chan struct{})
	go func() { defer close(ended); f() }()
	select {
	case <-ended:
	case <-time.After(d):
		t.Fatalf("the call did not return within %v", d)
	}
}

// apiServer is an API server reached by a real client. Its first free reads
// are answered at once; every later read waits until the test ends or the
// client gives up.
type apiServer struct {
	srv     *httptest.Server
	gets    atomic.Int32
	entered chan struct{} // one send per read that arrives
	release chan struct{}
	once    sync.Once
}

func newAPIServer(t *testing.T, free int32, answer func(http.ResponseWriter)) *apiServer {
	s := &apiServer{entered: make(chan struct{}, 64), release: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := s.gets.Add(1)
		select {
		case s.entered <- struct{}{}:
		default:
		}
		if n > free {
			select {
			case <-s.release:
			case <-req.Context().Done():
				return
			}
		}
		answer(w)
	}))
	t.Cleanup(func() { s.letGo(); s.srv.Close() })
	return s
}

// letGo answers every read that waits, and every later one.
func (s *apiServer) letGo() { s.once.Do(func() { close(s.release) }) }

func (s *apiServer) reader(c *clock, timeout time.Duration) *Reader {
	return newReader(discard(), func() (kubernetes.Interface, error) {
		return kubernetes.NewForConfig(&rest.Config{Host: s.srv.URL})
	}, c.now, timeout)
}

// arrival waits for the next read to reach s.
func (s *apiServer) arrival(t *testing.T, d time.Duration) bool {
	t.Helper()
	select {
	case <-s.entered:
		return true
	case <-time.After(d):
		return false
	}
}

func answerDocument(data map[string]string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(document(data))
	}
}

// TestValue: the value of a key is answered as the document holds it,
// without the surrounding spaces, and ok tells whether the document holds
// the key at all. A document the API server says does not exist is absent.
func TestValue(t *testing.T) {
	held := valid(map[string]string{"ORIGIN_PARENT_FQDN": "  alpha.example.org \n", "MAIL_FROM": ""})
	for _, tc := range []struct {
		name   string
		cs     func() *fake.Clientset
		key    string
		want   string
		wantOK bool
	}{
		{"a held key, spaces removed", func() *fake.Clientset { return fake.NewSimpleClientset(document(held)) }, "ORIGIN_PARENT_FQDN", "alpha.example.org", true},
		{"a key held with an empty value", func() *fake.Clientset { return fake.NewSimpleClientset(document(held)) }, "MAIL_FROM", "", true},
		{"an optional key the document does not hold", func() *fake.Clientset { return fake.NewSimpleClientset(document(held)) }, "MAIL_RELAY_SECRET", "", false},
		{"no document", func() *fake.Clientset { return fake.NewSimpleClientset() }, "ORIGIN_PARENT_FQDN", "", false},
		{"the kit keys alone: no document", func() *fake.Clientset {
			return fake.NewSimpleClientset(document(map[string]string{"CATALOG_URL": "https://catalog.alpha.example.org"}))
		}, "CATALOG_URL", "", false},
		{"the name in another namespace only", func() *fake.Clientset {
			cm := document(held)
			cm.Namespace = "catalyst"
			return fake.NewSimpleClientset(cm)
		}, "ORIGIN_PARENT_FQDN", "", false},
		{"another name in the namespace only", func() *fake.Clientset {
			cm := document(held)
			cm.Name = "sovereign-variables-old"
			return fake.NewSimpleClientset(cm)
		}, "ORIGIN_PARENT_FQDN", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := over(tc.cs(), newClock()).Value(tc.key)
			if got != tc.want || ok != tc.wantOK || err != nil {
				t.Fatalf("Value(%s) = %q, %v, %v; want %q, %v, nil", tc.key, got, ok, err, tc.want, tc.wantOK)
			}
		})
	}
}

// unreadable is every kind of document that could not be read, each as a
// reader whose document holds a relay and a registry, and a document that
// is invalid.
func unreadable(t *testing.T) map[string]*Reader {
	held := document(valid(map[string]string{"REGISTRY_HOST": "harbor.alpha.example.org", "MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}))
	hung := newAPIServer(t, 0, answerDocument(held.Data))
	malformed := newAPIServer(t, 1<<30, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind": "ConfigMap", "data": [`))
	})
	return map[string]*Reader{
		"a refusal (403)":           over(refusing(fake.NewSimpleClientset(held), forbidden, nil), newClock()),
		"a server error (500)":      over(refusing(fake.NewSimpleClientset(held), serverError, nil), newClock()),
		"a timeout answer (504)":    over(refusing(fake.NewSimpleClientset(held), timedOut, nil), newClock()),
		"no cluster client":         noClient(newClock()),
		"a malformed document":      malformed.reader(newClock(), RefreshTimeout),
		"an API that never answers": hung.reader(newClock(), 50*time.Millisecond),
		"an invalid document":       over(fake.NewSimpleClientset(document(invalid["MAIL_MODE RELAY in capitals"])), newClock()),
	}
}

// TestAnUnreadableDocumentIsUnknownNeverAbsent: a document that could not be
// read, with no earlier answer, makes every reading an error, never the
// answer of an absent document; within CacheTTL the next reading is the same
// error at once.
func TestAnUnreadableDocumentIsUnknownNeverAbsent(t *testing.T) {
	for name, r := range unreadable(t) {
		t.Run(name, func(t *testing.T) {
			within(t, 3*time.Second, func() {
				for i := 0; i < 2; i++ {
					if v, ok, err := r.Value("ORIGIN_PARENT_FQDN"); !errors.Is(err, ErrUnknown) || v != "" || ok {
						t.Errorf("reading %d: Value = %q, %v, %v; want ErrUnknown", i, v, ok, err)
					}
					if v, ok, err := r.ChartBase(); !errors.Is(err, ErrUnknown) || v != "" || ok {
						t.Errorf("reading %d: ChartBase = %q, %v, %v; want ErrUnknown", i, v, ok, err)
					}
					if relay, ok, err := r.MailRelay(); !errors.Is(err, ErrUnknown) || relay != (Relay{}) || ok {
						t.Errorf("reading %d: MailRelay = %+v, %v, %v; want ErrUnknown", i, relay, ok, err)
					}
				}
			})
		})
	}
}

// TestChartBase: a valid document gives REGISTRY_HOST, a slash,
// REGISTRY_PATH_CHARTS and a slash, without the surrounding spaces; no
// document, or the kit keys alone, is not found. Each absent, blank or bad
// host or path is refused in TestAnInvalidDocumentIsUnknown: no default.
func TestChartBase(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cs     *fake.Clientset
		want   string
		wantOK bool
	}{
		{"host and path", fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "  registry.alpha.example.org:5000 ", "REGISTRY_PATH_CHARTS": " mirror/charts "}))), "registry.alpha.example.org:5000/mirror/charts/", true},
		{"no document", fake.NewSimpleClientset(), "", false},
		{"the kit keys alone", fake.NewSimpleClientset(document(map[string]string{"CATALOG_URL": "https://catalog.alpha.example.org"})), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := over(tc.cs, newClock()).ChartBase()
			if got != tc.want || ok != tc.wantOK || err != nil {
				t.Fatalf("ChartBase() = %q, %v, %v; want %q, %v, nil", got, ok, err, tc.want, tc.wantOK)
			}
		})
	}
}

func reads(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.Matches("get", "configmaps") {
			n++
		}
	}
	return n
}

// TestOneReadIsKeptForCacheTTL: within CacheTTL the cluster is read once,
// however many values are asked for; at CacheTTL the kept answer is given
// while a refresh reads the change, which the next reading gives.
func TestOneReadIsKeptForCacheTTL(t *testing.T) {
	cs := fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	c := newClock()
	r := over(cs, c)
	for i := 0; i < 3; i++ {
		if v, _, err := r.Value("REGISTRY_HOST"); v != "ghcr.io" || err != nil {
			t.Fatalf("read %d: %q, %v; want ghcr.io", i, v, err)
		}
		_, _, _ = r.ChartBase()
	}
	if n := reads(cs); n != 1 {
		t.Fatalf("%d reads of the cluster within CacheTTL, want 1", n)
	}
	if _, err := cs.CoreV1().ConfigMaps("flux-system").Update(t.Context(), document(valid(map[string]string{"REGISTRY_HOST": "harbor.alpha.example.org"})), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.add(CacheTTL - time.Nanosecond)
	if v, _, _ := r.Value("REGISTRY_HOST"); v != "ghcr.io" {
		t.Fatalf("just before CacheTTL: %q, want the kept ghcr.io", v)
	}
	settle(r)
	if n := reads(cs); n != 1 {
		t.Fatalf("%d reads of the cluster before CacheTTL, want 1", n)
	}
	c.add(time.Nanosecond)
	if v, _, _ := r.Value("REGISTRY_HOST"); v != "ghcr.io" {
		t.Fatalf("at CacheTTL: %q, want the kept ghcr.io while the refresh runs", v)
	}
	settle(r)
	if v, _, _ := r.Value("REGISTRY_HOST"); v != "harbor.alpha.example.org" {
		t.Fatalf("after the refresh: %q, want the changed harbor.alpha.example.org", v)
	}
}

// TestTheFirstValueReadsTheCluster: before any read nothing is kept, so the
// first value waits for the first read and answers what it read.
func TestTheFirstValueReadsTheCluster(t *testing.T) {
	cs := fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	r := over(cs, newClock())
	if v, ok, err := r.Value("REGISTRY_HOST"); v != "ghcr.io" || !ok || err != nil {
		t.Fatalf("Value = %q, %v, %v; want ghcr.io, true, nil", v, ok, err)
	}
	if n := reads(cs); n != 1 {
		t.Fatalf("%d reads, want 1", n)
	}
}

// TestTheLastGoodAnswerIsKeptThroughFailures: a refresh that fails keeps the
// last good answer, never an absent document; a failure window is logged
// once, and a failure after a good read opens a new window.
func TestTheLastGoodAnswerIsKeptThroughFailures(t *testing.T) {
	var fail atomic.Bool
	cs := refusing(fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"}))), serverError, &fail)
	var logged bytes.Buffer
	c := newClock()
	r := newReader(slog.New(slog.NewTextHandler(&logged, nil)), func() (kubernetes.Interface, error) { return cs, nil }, c.now, RefreshTimeout)
	want := func(step, value string, warnings int) {
		t.Helper()
		_, _, _ = r.Value("REGISTRY_HOST")
		settle(r)
		if v, ok, err := r.Value("REGISTRY_HOST"); v != value || !ok || err != nil {
			t.Fatalf("%s: Value = %q, %v, %v; want %q, true, nil", step, v, ok, err, value)
		}
		if n := strings.Count(logged.String(), "level=WARN"); n != warnings {
			t.Fatalf("%s: %d warnings logged, want %d:\n%s", step, n, warnings, logged.String())
		}
	}
	want("a good read", "ghcr.io", 0)
	fail.Store(true)
	c.add(CacheTTL)
	want("the first failure", "ghcr.io", 1)
	if !strings.Contains(logged.String(), "the last answer read is kept until it can") {
		t.Fatalf("the warning does not say the last answer is kept: %q", logged.String())
	}
	c.add(CacheTTL)
	want("the second failure of the window", "ghcr.io", 1)
	fail.Store(false)
	if _, err := cs.CoreV1().ConfigMaps("flux-system").Update(t.Context(), document(valid(map[string]string{"REGISTRY_HOST": "harbor.alpha.example.org"})), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.add(CacheTTL)
	want("a good read again", "harbor.alpha.example.org", 1)
	if n := strings.Count(logged.String(), "level=INFO"); n != 1 || !strings.Contains(logged.String(), "the document is read again") {
		t.Fatalf("the end of the window is logged %d times, want once:\n%s", n, logged.String())
	}
	// The window opened with the read of the first failure and lasted two reads.
	if w := fmt.Sprintf("failed_for=%s", 2*CacheTTL); !strings.Contains(logged.String(), w) {
		t.Fatalf("the end of the window does not say how long it lasted (%s):\n%s", w, logged.String())
	}
	fail.Store(true)
	c.add(CacheTTL)
	want("a failure in a new window", "harbor.alpha.example.org", 2)
	fail.Store(false)
	c.add(CacheTTL)
	want("the end of that window", "harbor.alpha.example.org", 2)
	if w := fmt.Sprintf("failed_for=%s", CacheTTL); strings.Count(logged.String(), w) != 1 {
		t.Fatalf("the end of the second window does not say it lasted one read (%s):\n%s", w, logged.String())
	}
	if _, err := cs.CoreV1().ConfigMaps("flux-system").Update(t.Context(), document(invalid["REGISTRY_HOST missing"]), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.add(CacheTTL)
	want("an invalid document is a failure", "harbor.alpha.example.org", 3)
	if !strings.Contains(logged.String(), "it holds no REGISTRY_HOST") {
		t.Fatalf("the warning does not name the key the document lacks: %q", logged.String())
	}
}

// TestAnAbsentDocumentIsNotAFailure: the API server saying the document does
// not exist logs nothing; a document that cannot be read logs that what
// depends on it is refused.
func TestAnAbsentDocumentIsNotAFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		cs   *fake.Clientset
		want string
	}{
		{"absent", fake.NewSimpleClientset(), ""},
		{"refused", refusing(fake.NewSimpleClientset(), forbidden, nil), "what depends on it is refused until it can"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			r := newReader(slog.New(slog.NewTextHandler(&logged, nil)), func() (kubernetes.Interface, error) { return tc.cs, nil }, newClock().now, RefreshTimeout)
			_, _, _ = r.Value("REGISTRY_HOST")
			if tc.want == "" {
				if logged.Len() != 0 {
					t.Fatalf("logged %q; want nothing", logged.String())
				}
				return
			}
			if !strings.Contains(logged.String(), "level=WARN") || !strings.Contains(logged.String(), tc.want) {
				t.Fatalf("logged %q; want a warning that %s", logged.String(), tc.want)
			}
		})
	}
}

// TestTheClientIsMadeOnceAndRetriedAfterAFailure: a client that cannot be
// made is unknown, made again at the next refresh, and kept once made.
func TestTheClientIsMadeOnceAndRetriedAfterAFailure(t *testing.T) {
	cs := fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	made := 0
	c := newClock()
	r := newReader(discard(), func() (kubernetes.Interface, error) {
		made++
		if made == 1 {
			return nil, errors.New("not in a cluster")
		}
		return cs, nil
	}, c.now, RefreshTimeout)
	if _, _, err := r.Value("REGISTRY_HOST"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("without a client: %v, want ErrUnknown", err)
	}
	c.add(CacheTTL)
	if v, _, err := r.Value("REGISTRY_HOST"); v != "ghcr.io" || err != nil {
		t.Fatalf("after the retry: %q, %v; want ghcr.io", v, err)
	}
	c.add(CacheTTL)
	_, _, _ = r.Value("REGISTRY_HOST")
	settle(r)
	if made != 2 {
		t.Fatalf("the client was made %d times, want 2", made)
	}
}

// TestAHungReadHoldsNoCaller: an API server that never answers ends the
// read at the timeout, and the caller without an earlier answer is refused
// within a bound.
func TestAHungReadHoldsNoCaller(t *testing.T) {
	s := newAPIServer(t, 0, answerDocument(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	r := s.reader(newClock(), 50*time.Millisecond)
	within(t, 3*time.Second, func() {
		if _, _, err := r.Value("REGISTRY_HOST"); !errors.Is(err, ErrUnknown) {
			t.Errorf("Value: %v, want ErrUnknown", err)
		}
	})
}

// TestOneRefreshAtATime: while a refresh hangs, callers that hold a good
// answer get it at once, and no second refresh starts, however late.
func TestOneRefreshAtATime(t *testing.T) {
	s := newAPIServer(t, 1, answerDocument(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	c := newClock()
	r := s.reader(c, time.Minute)
	if v, _, err := r.Value("REGISTRY_HOST"); v != "ghcr.io" || err != nil {
		t.Fatalf("the first read: %q, %v; want ghcr.io", v, err)
	}
	if !s.arrival(t, 2*time.Second) {
		t.Fatal("the first read did not reach the API server")
	}
	for i := 0; i < 3; i++ {
		c.add(CacheTTL)
		within(t, 2*time.Second, func() {
			if v, _, err := r.Value("REGISTRY_HOST"); v != "ghcr.io" || err != nil {
				t.Errorf("reading %d while a refresh hangs: %q, %v; want the kept ghcr.io", i, v, err)
			}
		})
		if i == 0 && !s.arrival(t, 2*time.Second) {
			t.Fatal("no refresh started at CacheTTL")
		}
		if i > 0 && s.arrival(t, 200*time.Millisecond) {
			t.Fatalf("reading %d started a second refresh while one was in flight", i)
		}
	}
	if n := s.gets.Load(); n != 2 {
		t.Fatalf("%d reads reached the API server, want 2", n)
	}
}

// TestConcurrentCallersShareOneRefresh: callers that arrive together, with
// no answer yet, share one refresh and its answer. Run under -race.
func TestConcurrentCallersShareOneRefresh(t *testing.T) {
	s := newAPIServer(t, 0, answerDocument(valid(map[string]string{"REGISTRY_HOST": "ghcr.io"})))
	r := s.reader(newClock(), time.Minute)
	const callers = 16
	got := make([]string, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, _, err := r.Value("REGISTRY_HOST")
			if err != nil {
				v = err.Error()
			}
			got[i] = v
		}()
	}
	if !s.arrival(t, 2*time.Second) {
		t.Fatal("no read reached the API server")
	}
	if s.arrival(t, 200*time.Millisecond) {
		t.Fatal("a second read reached the API server while one was in flight")
	}
	s.letGo()
	wg.Wait()
	for i, v := range got {
		if v != "ghcr.io" {
			t.Errorf("caller %d: %q, want ghcr.io", i, v)
		}
	}
	if n := s.gets.Load(); n != 1 {
		t.Fatalf("%d reads reached the API server, want 1", n)
	}
}

// TestANilLogLogsToTheDefault: a reader made without a log logs to
// slog.Default.
func TestANilLogLogsToTheDefault(t *testing.T) {
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	r := newReader(nil, func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }, newClock().now, RefreshTimeout)
	_, _, _ = r.Value("REGISTRY_HOST")
	if !strings.Contains(logged.String(), "not in a cluster") {
		t.Fatalf("nothing logged to the default: %q", logged.String())
	}
}

// TestTheProcessReader: the package functions answer from the one reader of
// the process.
func TestTheProcessReader(t *testing.T) {
	before := process
	t.Cleanup(func() { process = before })
	process = over(fake.NewSimpleClientset(document(valid(map[string]string{"REGISTRY_HOST": "harbor.alpha.example.org"}))), newClock())
	if v, ok, err := Value("ORIGIN_PARENT_FQDN"); v != "alpha.example.org" || !ok || err != nil {
		t.Fatalf("Value = %q, %v, %v; want alpha.example.org, true, nil", v, ok, err)
	}
	if v, ok, err := ChartBase(); v != "harbor.alpha.example.org/openova-io/" || !ok || err != nil {
		t.Fatalf("ChartBase = %q, %v, %v; want harbor.alpha.example.org/openova-io/, true, nil", v, ok, err)
	}
	process = over(fake.NewSimpleClientset(document(valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}))), newClock())
	if got, ok, err := MailRelay(); got != (Relay{Host: "smtp.alpha.example.org", Port: "587"}) || !ok || err != nil {
		t.Fatalf("MailRelay = %+v, %v, %v; want smtp.alpha.example.org:587, true, nil", got, ok, err)
	}
	process = over(fake.NewSimpleClientset(document(valid(map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": "registry.alpha.example.org"}))), newClock())
	if got, err := ImageRegistry("origin.example.org"); got.Host != "registry.alpha.example.org" || err != nil {
		t.Fatalf("ImageRegistry = %+v, %v; want registry.alpha.example.org, nil", got, err)
	}
	process = noClient(newClock())
	if _, err := ImageRegistry("origin.example.org"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("ImageRegistry without a client: %v, want ErrUnknown", err)
	}
	if _, _, err := Value("ORIGIN_PARENT_FQDN"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Value without a client: %v, want ErrUnknown", err)
	}
}

// TestMailRelay is the table of every MAIL_MODE against every shape of
// MAIL_RELAY_HOST and MAIL_RELAY_PORT. Only the mode relay with a host name
// and a port number, or no port, names a relay; local and none name none,
// whatever the host and the port; a MAIL_MODE that is empty, absent or not
// exactly a mode, and the mode relay with any other host or port, make the
// document invalid: ErrUnknown, never a relay. Never the document's host with
// a port it did not give, or the reverse, and never a company host.
func TestMailRelay(t *testing.T) {
	const relayHost = "smtp.relay.alpha.example.org"
	type shape struct {
		name  string
		value *string
		want  string // the value the relay holds; "" when the shape is refused
	}
	set := func(s string) *string { return &s }
	modes := []shape{
		{"relay", set("relay"), "relay"},
		{"relay with spaces", set("  relay \n"), "relay"},
		{"local", set("local"), "off"},
		{"none", set("none"), "off"},
		{"parent", set("parent"), "off"},
		{"empty", set(""), ""},
		{"RELAY in capitals", set("RELAY"), ""},
		{"Local in capitals", set("Local"), ""},
		{"absent", nil, ""},
	}
	hosts := []shape{
		{"host name", set(relayHost), relayHost},
		{"spaces, capitals and a closing dot", set("  SMTP.Relay.Alpha.Example.ORG. "), relayHost},
		{"ipv4", set("10.20.30.40"), "10.20.30.40"},
		{"one label", set("relay"), "relay"},
		{"label of 63", set(strings.Repeat("a", 63) + ".example.org"), strings.Repeat("a", 63) + ".example.org"},
		{"253 characters", set(strings.Repeat("a.", 125) + "abc"), strings.Repeat("a.", 125) + "abc"},
		{"absent", nil, ""},
		{"empty", set(""), ""},
		{"a dot only", set("."), ""},
		{"with a port", set(relayHost + ":2525"), ""},
		{"a line break and a key", set("relay.example.org\n  user: x"), ""},
		{"a quote", set(`relay.example.org"`), ""},
		{"a space inside", set("relay example.org"), ""},
		{"label begins with a hyphen", set("-relay.example.org"), ""},
		{"label ends with a hyphen", set("relay-.example.org"), ""},
		{"empty label", set("relay..example.org"), ""},
		{"two closing dots", set("relay.example.org.."), ""},
		{"label of 64", set(strings.Repeat("a", 64) + ".example.org"), ""},
		{"254 characters", set(strings.Repeat("a.", 126) + "ab"), ""},
		{"underscore", set("relay_1.example.org"), ""},
		{"a template", set("{{.Subdomain}}.example.org"), ""},
		{"a letter beyond ASCII", set("rélay.example.org"), ""},
	}
	ports := []shape{
		{"absent: the contract default", nil, "587"},
		{"empty: the contract default", set(""), "587"},
		{"spaces only: the contract default", set("  "), "587"},
		{"465", set("465"), "465"},
		{"spaces around", set(" 2525 "), "2525"},
		{"65535", set("65535"), "65535"},
		{"1", set("1"), "1"},
		{"a leading zero", set("0587"), "587"},
		{"0", set("0"), ""},
		{"00000", set("00000"), ""},
		{"65536", set("65536"), ""},
		{"99999", set("99999"), ""},
		{"six digits", set("100587"), ""},
		{"six digits with leading zeros", set("000587"), ""},
		{"signed", set("+587"), ""},
		{"negative", set("-1"), ""},
		{"a word", set("submission"), ""},
		{"a space inside", set("5 87"), ""},
		{"a quote", set(`587"`), ""},
	}
	for _, m := range modes {
		for _, h := range hosts {
			for _, p := range ports {
				data := valid(map[string]string{"MAIL_FROM": "noreply@alpha.example.org"})
				for key, s := range map[string]shape{"MAIL_MODE": m, "MAIL_RELAY_HOST": h, "MAIL_RELAY_PORT": p} {
					if s.value == nil {
						delete(data, key)
					} else {
						data[key] = *s.value
					}
				}
				want, wantOK := Relay{}, true
				switch {
				case m.want == "relay" && h.want != "" && p.want != "":
					want = Relay{Host: h.want, Port: p.want}
				case m.want != "off":
					wantOK = false
				}
				t.Run(m.name+"/"+h.name+"/"+p.name, func(t *testing.T) {
					got, ok, err := over(fake.NewSimpleClientset(document(data)), newClock()).MailRelay()
					if got != want || ok != wantOK || (wantOK && err != nil) || (!wantOK && !errors.Is(err, ErrUnknown)) {
						t.Fatalf("MailRelay() = %+v, %v, %v; want %+v, %v, ErrUnknown: %v", got, ok, err, want, wantOK, !wantOK)
					}
				})
			}
		}
	}
}

// TestMailRelayWithoutADocument: no document, or the kit keys alone, is not
// found: no relay and not ok, never an error; a document that could not be
// read is ErrUnknown, never no relay.
func TestMailRelayWithoutADocument(t *testing.T) {
	for name, cs := range map[string]*fake.Clientset{
		"no document":        fake.NewSimpleClientset(),
		"the kit keys alone": fake.NewSimpleClientset(document(map[string]string{"CATALOG_URL": "https://catalog.alpha.example.org"})),
	} {
		if got, ok, err := over(cs, newClock()).MailRelay(); got != (Relay{}) || ok || err != nil {
			t.Errorf("%s: MailRelay() = %+v, %v, %v; want none, false, nil", name, got, ok, err)
		}
	}
	for name, r := range map[string]*Reader{
		"a read that fails": over(refusing(fake.NewSimpleClientset(document(valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}))), serverError, nil), newClock()),
		"no cluster client": noClient(newClock()),
	} {
		if got, ok, err := r.MailRelay(); got != (Relay{}) || ok || !errors.Is(err, ErrUnknown) {
			t.Errorf("%s: MailRelay() = %+v, %v, %v; want ErrUnknown", name, got, ok, err)
		}
	}
}

// TestMailRelayNamesWhatItRefuses: a host or a port the mode relay cannot use
// makes the document invalid, and the warning names the key and the value;
// a relay that is named, and a mode that is not relay, are no error and log
// nothing.
func TestMailRelayNamesWhatItRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]string
		want []string // what the warning says; nil when there is no error
	}{
		{"a host that is not a host name", valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "relay_1.example.org"}), []string{"MAIL_RELAY_HOST", "relay_1.example.org", "is not an allowed value"}},
		{"an absent host", valid(map[string]string{"MAIL_MODE": "relay"}), []string{"it holds no MAIL_RELAY_HOST"}},
		{"a port that is not a number", valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org", "MAIL_RELAY_PORT": "65536"}), []string{"MAIL_RELAY_PORT", "65536", "is not an allowed value"}},
		{"a relay", valid(map[string]string{"MAIL_MODE": "relay", "MAIL_RELAY_HOST": "smtp.alpha.example.org"}), nil},
		{"the mode local with a bad host", valid(map[string]string{"MAIL_MODE": "local", "MAIL_RELAY_HOST": "relay_1.example.org"}), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			cs := fake.NewSimpleClientset(document(tc.data))
			_, _, err := newReader(slog.New(slog.NewTextHandler(&logged, nil)), func() (kubernetes.Interface, error) { return cs, nil }, newClock().now, RefreshTimeout).MailRelay()
			if tc.want == nil {
				if err != nil || logged.Len() != 0 {
					t.Fatalf("MailRelay: %v, logged %q; want no error and nothing logged", err, logged.String())
				}
				return
			}
			if !errors.Is(err, ErrUnknown) {
				t.Fatalf("MailRelay: %v; want ErrUnknown", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(logged.String(), w) {
					t.Fatalf("the warning %q does not say %s", logged.String(), w)
				}
			}
		})
	}
}

// TestImageRegistryRemembersTheSwitch: once a reader has seen the switch, a
// document that is gone is no answer for the image registry, in the same
// process and in the next one; the other values keep their own rule. Before
// the switch an absent document is the configured host.
func TestImageRegistryRemembersTheSwitch(t *testing.T) {
	const configured = "origin.example.org"
	docs := func(cs *fake.Clientset, data map[string]string) {
		t.Helper()
		_ = cs.CoreV1().ConfigMaps("flux-system").Delete(t.Context(), "sovereign-variables", metav1.DeleteOptions{})
		if data == nil {
			return
		}
		if _, err := cs.CoreV1().ConfigMaps("flux-system").Create(t.Context(), document(data), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	host := func(when string, r *Reader, want string) {
		t.Helper()
		if got, err := r.ImageRegistry(configured); got.Host != want || err != nil {
			t.Fatalf("%s: %+v, %v; want %s", when, got, err, want)
		}
	}
	held := func(when string, r *Reader) {
		t.Helper()
		if got, err := r.ImageRegistry(configured); !errors.Is(err, switched.ErrHeld) || got.Host != "" {
			t.Fatalf("%s: %+v, %v; want no host and ErrHeld", when, got, err)
		}
	}

	cs, c := fake.NewSimpleClientset(), newClock()
	host("absent, never switched", over(cs, c), configured)
	docs(cs, valid(map[string]string{"SOVEREIGN_CONSUME": "origin"}))
	host("origin", over(cs, c), configured)

	docs(cs, valid(map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": "registry.alpha.example.org"}))
	r := over(cs, c)
	host("switched", r, "registry.alpha.example.org")
	docs(cs, nil)
	c.add(CacheTTL)
	_, _ = r.ImageRegistry(configured)
	settle(r)
	held("removed, the same process", r)
	next := over(cs, c)
	held("removed, the next process", next)
	if _, ok, err := next.Value("REGISTRY_HOST"); ok || err != nil {
		t.Fatalf("Value of an absent document: %v, %v; want not found", ok, err)
	}
	docs(cs, valid(nil))
	held("a document without the key", over(cs, c))

	docs(cs, valid(map[string]string{"SOVEREIGN_CONSUME": "origin"}))
	host("the way back", over(cs, c), configured)
	docs(cs, nil)
	host("absent after the way back", over(cs, c), configured)
}

// A record that cannot be read does not make an absent document "never
// switched", and one that cannot be written does not refuse the document.
func TestImageRegistryWithoutTheRecord(t *testing.T) {
	broken := func(objs ...runtime.Object) *Reader {
		cs := fake.NewSimpleClientset(objs...)
		cs.PrependReactor("*", "leases", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, serverError })
		return over(cs, newClock())
	}
	if got, err := broken().ImageRegistry("origin.example.org"); err == nil || got.Host != "" {
		t.Fatalf("absent: %+v, %v; want an error", got, err)
	}
	local := document(valid(map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": "registry.alpha.example.org"}))
	if got, err := broken(local).ImageRegistry("origin.example.org"); err != nil || got.Host != "registry.alpha.example.org" {
		t.Fatalf("switched: %+v, %v; want registry.alpha.example.org", got, err)
	}
}
