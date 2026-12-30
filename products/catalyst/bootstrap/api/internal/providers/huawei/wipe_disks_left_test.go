package huawei

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// A disk of the storage driver that the wipe could not look for, could not
// delete or that never finishes detaching is a disk left, named in the errors,
// and the wipe is not verified. One that is only slow is deleted by a later
// pass, and one attached to a server never holds the wipe.
func TestWipe_NamesTheDisksItLeaves(t *testing.T) {
	disk := func(status string, attachments ...any) []any {
		return []any{map[string]any{"id": "v1", "name": "pvc-1", "status": status, "attachments": append([]any{}, attachments...), "metadata": map[string]string{}}}
	}
	server := map[string]any{"server_id": "s1"}
	for name, tc := range map[string]struct {
		listStatus, deleteStatus int
		reads                    [][]any // the answers of the list; the last one stays
		left                     string  // a part of the error; empty: no disk is left
		deletes                  int
	}{
		"the list answers 503":                      {503, 204, [][]any{nil}, "status 503", 0},
		"the delete answers 500":                    {200, 500, [][]any{disk("available")}, "pvc-1 (delete: status 500)", 6},
		"the disk stays detaching":                  {200, 204, [][]any{disk("detaching")}, "pvc-1 (status detaching)", 0},
		"it stays detaching, still with its server": {200, 204, [][]any{disk("detaching", server)}, "pvc-1 (status detaching)", 0},
		"the disk is detached in a later pass":      {200, 204, [][]any{disk("detaching", server), disk("detaching"), disk("available")}, "", 1},
		"the disk is attached to a server":          {200, 204, [][]any{disk("in-use", server)}, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			neutralizeEVSThrottle(t)
			reads, deletes := 0, 0
			gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case !strings.Contains(r.URL.Path, "/cloudvolumes"):
					return false
				case r.Method == http.MethodDelete:
					deletes++
					bdAnswer(w, tc.deleteStatus, nil)
				default:
					bdAnswer(w, tc.listStatus, map[string]any{"volumes": tc.reads[min(reads, len(tc.reads)-1)]})
					reads++
				}
				return true
			})
			out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			left := tc.left != ""
			if !out.TofuDestroyed || out.DisksLeft != left || out.VerifiedZeroOrphans == left || deletes != tc.deletes {
				t.Errorf("TofuDestroyed %v, DisksLeft %v, VerifiedZeroOrphans %v, %d deletes; want true, %v, %v, %d", out.TofuDestroyed, out.DisksLeft, out.VerifiedZeroOrphans, deletes, left, !left, tc.deletes)
			}
			if named := slices.ContainsFunc(out.Errors, func(e string) bool { return left && strings.Contains(e, tc.left) }); named != left || len(out.Errors) > 1 {
				t.Errorf("errors %q, want one with %q", out.Errors, tc.left)
			}
		})
	}
}
