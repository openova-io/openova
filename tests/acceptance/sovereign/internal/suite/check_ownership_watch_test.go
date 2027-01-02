package suite

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const ownGetWatch = "-n catalyst get configmap cloud-watch -o json"

// ownWatched is the entry of a cloud whose last plan, an hour ago, had no
// change; override changes its fields.
func ownWatched(cloud, provider string, override ...any) string {
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	r := obj{"cloud": cloud, "provider": provider, "result": watchNoChange, "checkedAt": at, "watchedSince": at}
	for i := 0; i+1 < len(override); i += 2 {
		r[override[i].(string)] = override[i+1]
	}
	return canaryJSON(r)
}

// ownWatch is the record of the clouds: a name, then its entry.
func ownWatch(entries ...string) string {
	data := obj{}
	for i := 0; i+1 < len(entries); i += 2 {
		data[entries[i]] = entries[i+1]
	}
	return canaryJSON(obj{"kind": "ConfigMap", "data": data})
}

func TestOwnershipWatchStep(t *testing.T) {
	first := ownWatched("first", "cloud-one")
	differs := []any{"result", watchDifference, "changes", []any{obj{"address": "module.region.aws_vpc.this", "action": "update"}}}
	second := func(override ...any) string {
		return ownWatch("first", first, "r2", ownWatched("r2", "cloud-two", override...))
	}
	for _, tc := range []struct {
		name, record string
		want         string // a part of the step's error; "" must pass
	}{
		{"both clouds are watched", second(), ""},
		{"no run has recorded anything", ownWatch(), "the first cloud: no plan of it is recorded; cloud group r2 (cloud-two): no plan"},
		{"the second cloud is not in the record", ownWatch("first", first), "cloud group r2 (cloud-two): no plan of it is recorded"},
		{"a tag changed by hand on the second cloud", second(differs...), "cloud group r2 (cloud-two): it differs from what the Sovereign declares: module.region.aws_vpc.this (update)"},
		{"a tag changed by hand on the first cloud", ownWatch("first", ownWatched("first", "cloud-one", differs...), "r2", ownWatched("r2", "cloud-two")),
			"the first cloud: it differs"},
		{"the plan of the second cloud failed", second("result", watchNotKnown, "reason", "the key was refused"), "is not known: the key was refused"},
		{"a result nobody knows", second("result", "fine"), `the result "fine"`},
		{"a watch that has not begun", second("watchedSince", ""), "no watch has begun"},
		{"a plan of yesterday", second("checkedAt", time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339)), "too long ago"},
		{"no time", second("checkedAt", ""), "does not say when"},
		{"another provider", second("provider", "cloud-one"), `a cloud at "cloud-one"`},
		{"the entry of another cloud", second("cloud", "r1"), "no record of this cloud"},
		{"an entry that is no JSON", ownWatch("first", first, "r2", "no"), "no record of this cloud"},
		{"no record at all", `ERROR configmaps "cloud-watch" not found`, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ownershipCheck{kubectl: ownTwoClouds().with(ownGetWatch, tc.record).kubectl}
			err := c.watch(context.Background(), kube.Region{ID: "region-a"}, Evidence{})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
	t.Run("a Sovereign on one cloud", func(t *testing.T) {
		c := ownershipCheck{kubectl: healthyOwnership().kubectl}
		if err := c.watch(context.Background(), kube.Region{ID: "region-a"}, Evidence{}); err != nil {
			t.Fatal(err)
		}
	})
	// Only a cloud without a record is waited for: the fake refuses a wait.
	t.Run("a difference is not waited for", func(t *testing.T) {
		c := ownershipCheck{kubectl: ownTwoClouds().with(ownGetWatch, second(differs...)).kubectl, watchWithin: watchWithin}
		err := c.watch(context.Background(), kube.Region{ID: "region-a"}, Evidence{})
		if err == nil || !strings.Contains(err.Error(), "it differs") || strings.Contains(err.Error(), "unexpected kubectl") {
			t.Fatalf("got %v", err)
		}
	})
	// The first read has no entry of the second cloud, the wait ends, and the
	// second read decides: a difference that came while the step waited is named.
	for _, tc := range []struct{ name, then, waitErr, want string }{
		{"a cloud without a record is waited for", second(), "", ""},
		{"what was waited for differs", second(differs...), "", "cloud group r2 (cloud-two): it differs"},
		{"the wait ends without a record", second(), "timed out waiting for the condition", "cloud group r2 (cloud-two): no plan of it is recorded: timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var waited []string
			fake := ownTwoClouds().with(ownGetWatch, ownWatch("first", first))
			c := ownershipCheck{watchWithin: watchWithin, kubectl: func(r kube.Region, ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
				if len(args) > 2 && args[2] == "wait" {
					waited = append(waited, strings.Join(args, " "))
					if tc.waitErr != "" {
						return nil, errors.New(tc.waitErr)
					}
					fake = fake.with(ownGetWatch, tc.then)
					return nil, nil
				}
				return fake.kubectl(r, ctx, in, args...)
			}}
			err := c.watch(context.Background(), kube.Region{ID: "region-a"}, Evidence{})
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if want := "-n catalyst wait configmap/cloud-watch --for=jsonpath={.data.r2} --timeout=1h20m0s"; len(waited) != 1 || waited[0] != want {
				t.Fatalf("waited %q, want %q", waited, want)
			}
		})
	}
}
