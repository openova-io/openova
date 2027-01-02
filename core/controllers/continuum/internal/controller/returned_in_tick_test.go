package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// returningGit lets region a answer again while the lease file that announces the
// promotion of b is on its way to Git.
type returningGit struct {
	*fakeStore
	s    *sim
	back bool
}

func (r *returningGit) Write(ctx context.Context, repo Repo, path string, data []byte, sha, msg string) error {
	if !r.back && !strings.Contains(path, "/wp") && strings.Contains(string(data), "promote in the new primary") {
		r.back, r.s.down[regionA] = true, false
	}
	return r.fakeStore.Write(ctx, repo, path, data, sha, msg)
}

// A was lost, and answers again inside the tick that promotes b without a token:
// after the look at the regions, before the commit. Nothing is committed then.
// Where a person ordered the move to b, a is demoted and b is promoted with the
// token of that demotion; where only the loss of a had started it, a stays the
// writer. Where a does not answer, b is promoted without a token.
func TestARegionThatAnswersInsideTheTickIsDemotedFirst(t *testing.T) {
	for name, tc := range map[string]struct{ lease, returns, ordered bool }{
		"ordered, without a writer lease":   {false, true, true},
		"ordered, with a writer lease":      {true, true, true},
		"automatic, without a writer lease": {false, true, false},
		"automatic, with a writer lease":    {true, true, false},
		"a silent, without a writer lease":  {false, false, false},
		"a silent, with a writer lease":     {true, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := pairOf(t, regionA, regionA)
			s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
			git := &returningGit{fakeStore: s.store, s: s, back: !tc.returns}
			clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			cr := continuumCR(regionA)
			for _, at := range [][]string{{"spec", "autoPromoteOnRegionLoss"}, {"spec", "transition", "autoPromoteOnRegionLoss"}} {
				if err := unstructured.SetNestedField(cr.Object, true, at...); err != nil {
					t.Fatal(err)
				}
			}
			dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				ContinuumGVR: "ContinuumList", observe.ApplicationGVR: "ApplicationList"}, cr)
			c := &Controller{Dyn: dyn, Store: git, Local: simLocal{s, regionB}, Peers: simPeers{s}, Region: regionB, GitRegion: regionB,
				Now: func() time.Time { return clock }}
			if tc.lease {
				w := newWitness(func() time.Time { return clock })
				w.held["acme/wp"] = Right{Regions: regionA + "+" + regionB, Generation: 1}
				c.Rights = w
				c.GitWriter = func() WriterHold { return WriterHold{Region: regionB, Term: 1} }
			}
			tick := func() {
				if err := c.Reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
				if f := s.fields(regionB); tc.returns && f.Primary == regionB && f.PromotionToken == "" {
					t.Fatalf("%s is named the primary without a token, and %s answers: %v", regionB, regionA, s.store.commits)
				}
				s.step(t) // fails where b is promoted beside a
				clock = clock.Add(10 * time.Second)
			}
			tick()
			s.down[regionA] = true
			if tc.ordered {
				for _, r := range []string{regionA, regionB} {
					s.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, regionA, regionB)
				}
			}
			for range 200 {
				if tick(); s.dbs[regionB].primary {
					break
				}
			}
			a, b := s.dbs[regionA], s.dbs[regionB]
			switch {
			case !git.back:
				t.Fatalf("the promotion of %s was never announced: %v", regionB, s.store.commits)
			case tc.returns && !tc.ordered:
				if b.primary || !a.primary {
					t.Errorf("%s answered in time and runs a primary: %t, %s: %t", regionA, a.primary, regionB, b.primary)
				}
			case !b.primary:
				t.Fatalf("%s was never promoted: %v", regionB, s.store.commits)
			case !tc.returns && b.lastProm != "":
				t.Errorf("%s was promoted with %q, and nobody gave a token", regionB, b.lastProm)
			case tc.returns && (a.primary || s.newest == "" || b.lastProm != s.newest):
				t.Errorf("%s answered and runs a primary: %t; %s was promoted with %q, want the token of the demotion %q", regionA, a.primary, regionB, b.lastProm, s.newest)
			}
		})
	}
}
