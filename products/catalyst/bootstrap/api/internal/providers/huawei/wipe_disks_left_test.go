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
			if named := slices.ContainsFunc(out.Errors, func(e string) bool { return left && strings.Contains(e, tc.left) }); named != left || (!left && len(out.Errors) > 0) {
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

// A server of the deployment that still stands after the last pass keeps its
// disks, and servers that could not be listed may: the disk is attached, so the
// disk sweep cannot see it. The wipe names it and is not verified. A list of
// another kind that failed is not a verified wipe either, but holds no disk. A
// fault that ends gets the later passes; a cloud that answers nothing gets one.
func TestWipe_AnOwnServerLeftOrNotListedIsADiskLeft(t *testing.T) {
	always := func(int) bool { return true }
	first := func(pass int) bool { return pass == 1 }
	allRead := []string{"scaling groups", "scaling configurations", "servers", "addresses", "NAT gateways", "networks", "security groups", "load balancers", "key pairs", sweptKind,
		"peerings", "users", otherVolumes, "images", "managed clusters", "databases", "web application firewalls", "address groups", "buckets"}
	for name, tc := range map[string]struct {
		path        string // the calls that fail; empty: all of them
		fails       func(pass int) bool
		passes      int
		disk, clean bool
		named       string
		read        []string // the kinds read; nil: not asked here
	}{
		"the list of servers answers 503":             {"/cloudservers/detail", always, 6, true, false, "servers could not be listed", nil},
		"the list of servers answers 503 in one pass": {"/cloudservers/detail", first, 2, false, true, "", allRead},
		"the server's delete fails in every pass":     {"/cloudservers/delete", always, 6, true, false, "servers still stand, with their disks: ", allRead},
		"the server's delete fails in one pass":       {"/cloudservers/delete", first, 2, false, true, "", allRead},
		"the list of key pairs answers 503":           {"/os-keypairs", always, 6, false, false, "key pairs could not be listed", slices.DeleteFunc(slices.Clone(allRead), func(k string) bool { return k == "key pairs" })},
		"the cloud answers nothing":                   {"", always, 1, true, false, "servers could not be listed", []string{"buckets"}},
	} {
		t.Run(name, func(t *testing.T) {
			neutralizeEVSThrottle(t)
			pass, deletes := 1, 0
			gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case strings.Contains(r.URL.Path, tc.path) && tc.fails(pass):
					bdAnswer(w, 503, nil)
				case !strings.Contains(r.URL.Path, "/cloudvolumes"):
					return false
				case r.Method == http.MethodDelete:
					deletes++
					bdAnswer(w, 204, nil)
				default:
					bdAnswer(w, 200, map[string]any{"volumes": []any{map[string]any{"id": "v1", "name": "pvc-1", "status": "in-use", "attachments": []any{map[string]any{"server_id": "A-cp"}}}}})
				}
				return true
			})
			out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, func(msg string) {
				if strings.Contains(msg, "re-purging pass ") {
					pass++
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if out.NotEmpty == tc.clean {
				t.Errorf("NotEmpty %v; a server left and a list that failed keep the record open", out.NotEmpty)
			}
			if tc.read != nil && !slices.Equal(out.KindsRead, tc.read) {
				t.Errorf("read %q, want %q; not read %q", out.KindsRead, tc.read, out.KindsNotRead)
			}
			if servers := out.ResidualOrphans["servers"]; (len(servers) > 0) != strings.HasPrefix(tc.named, "servers still stand") {
				t.Errorf("servers left %v", servers)
			}
			if pass != tc.passes || deletes != 0 || out.DisksLeft != tc.disk || out.VerifiedZeroOrphans != tc.clean {
				t.Errorf("%d passes, %d disk deletes, DisksLeft %v, VerifiedZeroOrphans %v, errors %q; want %d, 0, %v, %v", pass, deletes, out.DisksLeft, out.VerifiedZeroOrphans, out.Errors, tc.passes, tc.disk, tc.clean)
			}
			if !slices.ContainsFunc(out.Errors, func(e string) bool { return strings.Contains(e, tc.named) }) && tc.named != "" {
				t.Errorf("errors %q, want one with %q", out.Errors, tc.named)
			}
		})
	}
}
