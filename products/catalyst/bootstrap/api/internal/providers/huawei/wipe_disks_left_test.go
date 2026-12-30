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
// and the wipe is not verified. A disk attached to a server that is not the
// deployment's never holds the wipe.
func TestWipe_NamesTheDisksItLeaves(t *testing.T) {
	disk := func(status string, attachments ...any) []any {
		return []any{map[string]any{"id": "v1", "name": "pvc-1", "status": status, "attachments": append([]any{}, attachments...), "metadata": map[string]string{}}}
	}
	server := map[string]any{"server_id": "s1"}
	for name, tc := range map[string]struct {
		listStatus, deleteStatus int
		disks                    []any
		left                     string // a part of the error; empty: no disk is left
		deletes                  int
	}{
		"the list answers 503":                      {503, 204, nil, "status 503", 0},
		"the delete answers 500":                    {200, 500, disk("available"), "pvc-1 (delete: status 500)", 1},
		"the disk stays detaching":                  {200, 204, disk("detaching"), "pvc-1 (status detaching)", 0},
		"it stays detaching, still with its server": {200, 204, disk("detaching", server), "pvc-1 (status detaching)", 0},
		"the disk is free":                          {200, 204, disk("available"), "", 1},
		"the disk is attached to a server":          {200, 204, disk("in-use", server), "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			neutralizeEVSThrottle(t)
			deletes := 0
			gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case !strings.Contains(r.URL.Path, "/cloudvolumes"):
					return false
				case r.Method == http.MethodDelete:
					deletes++
					bdAnswer(w, tc.deleteStatus, nil)
				default:
					bdAnswer(w, tc.listStatus, map[string]any{"volumes": tc.disks})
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

// Another installation's disk is free for the seconds in which its Pod moves to
// another node, while the purge of this wipe still repeats. It carries what our
// storage driver writes (platform/huawei-evs-csi, parseMetadata), and that names
// no deployment: the wipe must not delete it.
func TestWipe_LeavesAForeignDiskThatIsFreeWhileThePurgeRepeats(t *testing.T) {
	neutralizeEVSThrottle(t)
	lists, deletes := 0, 0 // a pass lists the servers twice: before and after its deletes
	cloud := gateAccount(t)
	gateServe(t, cloud, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/cloudservers/detail"):
			lists++
			return false
		case strings.HasSuffix(r.URL.Path, "/cloudservers/delete") && lists < 5: // passes 1 and 2
			bdAnswer(w, 500, nil)
		case !strings.Contains(r.URL.Path, "/cloudvolumes"):
			return false
		case r.Method == http.MethodDelete:
			deletes++
			bdAnswer(w, 204, nil)
		default:
			v := map[string]any{"id": "v-b", "name": "pvc-b", "status": "in-use", "attachments": []any{map[string]any{"server_id": "B-cp"}},
				"metadata": map[string]string{"evs.csi.huaweicloud.com/nodeId": "", "create_for_volume_id": "true", "csi.storage.k8s.io/pvc/name": "data-0",
					"csi.storage.k8s.io/pvc/namespace": "shop", "csi.storage.k8s.io/pv/name": "pvc-b"}}
			if lists < 5 {
				v["status"], v["attachments"] = "available", []any{}
			}
			bdAnswer(w, 200, map[string]any{"volumes": []any{v}})
		}
		return true
	})
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}, owB[:8]: {}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if lists != 6 || deletes != 0 || out.DisksLeft || !out.VerifiedZeroOrphans {
		t.Errorf("%d lists of servers, %d disk deletes, DisksLeft %v, VerifiedZeroOrphans %v, errors %q; want 6 (three passes), 0, false, true", lists, deletes, out.DisksLeft, out.VerifiedZeroOrphans, out.Errors)
	}
}
