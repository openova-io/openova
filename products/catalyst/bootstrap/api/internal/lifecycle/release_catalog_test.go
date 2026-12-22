package lifecycle

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	gitfake "github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// baseReads is the repository with the base Workspace of the regions in absent
// missing and of the regions in unread not readable.
type baseReads struct {
	*gitfake.Writer
	absent, unread []string
}

func (b baseReads) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	is := func(region string) bool { return path == winPath(region) }
	if slices.ContainsFunc(b.unread, is) {
		return nil, "", fmt.Errorf("%w: the Gitea is down", gitwrite.ErrUnavailable)
	}
	if slices.ContainsFunc(b.absent, is) {
		return nil, "", fmt.Errorf("%w: %s", gitwrite.ErrNotFound, path)
	}
	return b.Writer.Read(ctx, s, r, path)
}

// The hand-over commits a base Workspace in the Sovereign's own region only, so
// a region without one is judged by the window of the regions that hold one.
func TestReleaseMoveWindowOfTheRegionsWithABaseWorkspace(t *testing.T) {
	t.Parallel()
	both := func() map[string]moveRegion { return settled("2.2.0", "2.1.0") }
	// Only beta moves: alpha runs 2.3.0, beta's move to it failed.
	betaOnly := func() map[string]moveRegion {
		return map[string]moveRegion{
			"alpha": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.3.0", flux: appliedAt("2.3.0")},
			"beta": {tag: "2.3.0", version: "2.3.0", previous: "2.2.0", running: "2.2.0",
				flux: fluxStatus{"False", "VerificationError", "2.2.0@sha256:aa", "True", "2.2.0@sha256:aa", nil}},
		}
	}
	cases := []struct {
		name                   string
		regions                map[string]moveRegion
		closed, absent, unread []string
		status                 int
		says                   string
	}{
		{"a moving region without one, the other's window open", both(), nil, []string{"beta"}, nil, 202, ""},
		{"a moving region without one, the other's window closed", both(), []string{"alpha"}, []string{"beta"}, nil, 409, "region alpha has no maintenance window open"},
		{"the only moving region without one, the other's window open", betaOnly(), nil, []string{"beta"}, nil, 202, ""},
		{"the only moving region without one, the other's window closed", betaOnly(), []string{"alpha"}, []string{"beta"}, nil, 409, "region alpha has no maintenance window open"},
		{"no region holds one", both(), nil, []string{"alpha", "beta"}, nil, 409, "no region of " + kkFQDN + " holds"},
		{"no region holds one, one region moves", betaOnly(), nil, []string{"alpha", "beta"}, nil, 409, "no region of " + kkFQDN + " holds"},
		{"the only moving region holds its own, open", betaOnly(), []string{"alpha"}, nil, nil, 202, ""},
		{"the only moving region holds its own, closed", betaOnly(), []string{"beta"}, nil, nil, 409, "region beta has no maintenance window open"},
		{"a moving region's cannot be read", both(), nil, nil, []string{"beta"}, 503, "git-unavailable"},
		{"the only holder's cannot be read", betaOnly(), nil, []string{"beta"}, []string{"alpha"}, 503, "git-unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, region := range tc.closed {
				r := tc.regions[region]
				r.closed = true
				tc.regions[region] = r
			}
			f := newMove(t, tc.regions, false)
			f.rt.Git = baseReads{f.w, tc.absent, tc.unread}
			before := snapshot(t, f.w)
			rec := put(t, f.rt, admin, `{"version":"2.3.0"}`)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Fatalf("status %d, want %d %q: %s", rec.Code, tc.status, tc.says, rec.Body)
			}
			if tc.status == http.StatusConflict && !strings.Contains(rec.Body.String(), `"window-closed"`) {
				t.Fatalf("the refusal is not window-closed: %s", rec.Body)
			}
			if tc.status == http.StatusAccepted {
				if n := len(f.w.Commits()); n != 1 {
					t.Fatalf("%d commits, want one", n)
				}
				if _, tag := catRead(t, f.w, "beta"); tag != "2.3.0" {
					t.Fatalf("beta's catalogue is at %q", tag)
				}
				return
			}
			if n := len(f.w.Commits()); n != 0 || !reflect.DeepEqual(snapshot(t, f.w), before) {
				t.Fatalf("a refusal wrote the repository (%d commits)", n)
			}
		})
	}
}
