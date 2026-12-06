package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// The break-glass uses of route R18 (CMP-152) in the API: read only when it
// has a NATS, and pushed as change frames of kind break-glass to the stream
// of the posture routes.

// breakGlassTestHost is a handler whose posture target is a stub, with the
// informer cache f (nil: none).
type breakGlassTestHost struct {
	f      *k8scache.Factory
	target func(*http.Request) (compliance.Target, bool)
}

func (h *breakGlassTestHost) CompliancePosture() compliance.Deps {
	return compliance.Deps{Target: h.target}
}

func (h *breakGlassTestHost) K8sCache() *k8scache.Factory { return h.f }

func TestBreakGlassUsesAreReadOnlyWithANATS(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	stream := compliance.NewStream(8)
	h := &breakGlassTestHost{target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: compliance.NewReadModel(nil, nil), Stream: stream}, true
	}}
	for _, url := range []string{"", "nats://127.0.0.1:1"} {
		ctx, end := context.WithCancel(context.Background())
		d := newBreakGlassPosture(ctx, log, h, func(k string) string {
			if k == "CATALYST_NATS_URL" {
				return url
			}
			return ""
		})
		tg, ok := d.Target(httptest.NewRequest(http.MethodGet, "/", nil))
		if !ok || (url == "") != (tg.BreakGlass == nil) || tg.Stream != stream || tg.Cluster != "c1" {
			t.Fatalf("NATS %q: the target of %q with the uses %#v; want the posture target, with a reader of the uses only with a NATS", url, tg.Cluster, tg.BreakGlass)
		}
		want := compliance.ReasonBreakGlassNotRead
		if url != "" {
			want = "The stream of the audit events is not connected since "
			for deadline := time.Now().Add(5 * time.Second); !strings.HasPrefix(tg.BreakGlass.Unknown(), want); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("NATS %q: the uses are not known because %q; want %q", url, tg.BreakGlass.Unknown(), want)
				}
			}
		}
		r := chi.NewRouter()
		compliance.Register(r, d)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/clusters", nil))
		var body struct {
			BreakGlass struct {
				Since          *time.Time                  `json:"since"`
				RegionNotKnown compliance.BreakGlassAnswer `json:"regionNotKnown"`
			} `json:"breakGlass"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("NATS %q: R18 HTTP %d %s: %v", url, rec.Code, rec.Body.String(), err)
		}
		if got := body.BreakGlass.RegionNotKnown; got.Uses != nil || !strings.HasPrefix(got.Reason, want) || body.BreakGlass.Since != nil {
			t.Errorf("NATS %q: the uses %+v since %v; want not known: %s", url, got, body.BreakGlass.Since, want)
		}
		end()
	}
}

// fixedUses is a reader of the uses that knows them.
type fixedUses struct{ uses map[string]int }

func (u *fixedUses) Uses() (map[string]int, time.Time) { return u.uses, time.Time{} }
func (*fixedUses) Unknown() string                     { return "" }

func TestTheTargetCarriesTheUsesAndKeepsItsStream(t *testing.T) {
	stream := compliance.NewStream(8)
	held := true
	d := compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Stream: stream}, held
	}}
	var kept atomic.Pointer[compliance.Stream]
	src := &fixedUses{uses: map[string]int{"c1": 2}}
	d = withBreakGlass(d, src, &kept)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	held = false
	if tg, ok := d.Target(req); ok || tg.BreakGlass != nil || kept.Load() != nil {
		t.Fatalf("a target the routes do not hold: carries %#v, keeps %p; want neither", tg.BreakGlass, kept.Load())
	}
	held = true
	if tg, ok := d.Target(req); !ok || tg.Cluster != "c1" || tg.BreakGlass != compliance.BreakGlassSource(src) || kept.Load() != stream {
		t.Fatalf("the target of %q carries %#v and keeps %p; want the uses of the reader and the stream %p", tg.Cluster, tg.BreakGlass, kept.Load(), stream)
	}
}

func TestABreakGlassUseIsPushedToItsRegion(t *testing.T) {
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: k8scache.NewRegistry(),
		Clusters: []k8scache.ClusterRef{
			{ID: "c1", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset()},
			{ID: "c2", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: kfake.NewSimpleClientset()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	stream := compliance.NewStream(8)
	frames, stop := stream.Subscribe()
	defer stop()
	read := func() []string {
		var got []string
		for deadline := time.After(3 * compliance.ChangeWindow); ; {
			select {
			case fr := <-frames:
				var d struct {
					Cluster string                `json:"cluster"`
					Scopes  []compliance.ScopeRef `json:"scopes"`
					Kinds   []string              `json:"kinds"`
				}
				_ = json.Unmarshal(fr.Data, &d)
				got = append(got, fmt.Sprint(fr.Event, " ", d.Cluster, " ", d.Scopes, " ", d.Kinds))
			case <-deadline:
				sort.Strings(got)
				return got
			}
		}
	}
	var kept atomic.Pointer[compliance.Stream]
	send := breakGlassFrames(&kept, &breakGlassTestHost{f: f})
	send([]string{"c2"}) // no request read the target yet: no frame has a reader
	kept.Store(stream)
	if got := fmt.Sprint(read()); got != "[]" {
		t.Fatalf("a use before a request read the target: frames %s; want none", got)
	}
	send([]string{"c2"})
	if got := fmt.Sprint(read()); got != "[change c2 [{sovereign }] [break-glass]]" {
		t.Fatalf("a use in c2: frames %s; want one change of kind break-glass naming the Sovereign in c2", got)
	}
	send(nil)
	if got := fmt.Sprint(read()); got != "[change c1 [{sovereign }] [break-glass] change c2 [{sovereign }] [break-glass]]" {
		t.Fatalf("a change of every answer: frames %s; want one in each cluster the API holds", got)
	}
	breakGlassFrames(&kept, &breakGlassTestHost{})(nil) // an API without an informer cache holds no cluster
	if got := fmt.Sprint(read()); got != "[]" {
		t.Fatalf("a change of every answer with no cluster held: frames %s; want none", got)
	}
}
