package huawei

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const endedA, runningB = "aaaaaaaa11223344", "bbbbbbbb22334455"

// sweptCloud is owCloud with the disks of the project, and with one deletion
// the cloud refuses. A disk's vpc field holds the mark in its metadata.
type sweptCloud struct {
	*owCloud
	refuse, words string
	changes       []string
}

func (c *sweptCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	deletion := r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/cloudservers/delete")
	c.mu.Lock()
	if deletion {
		c.changes = append(c.changes, r.Method+" "+r.URL.Path)
	}
	switch {
	case deletion && c.refuse != "" && id == c.refuse:
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(c.words))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/cloudvolumes/detail"):
		list := []map[string]any{}
		for _, x := range c.alive("disk") {
			status, at := "available", []any{}
			if x.bound {
				status, at = "in-use", []any{map[string]string{"server_id": "s"}}
			}
			list = append(list, map[string]any{"id": x.id, "name": x.name, "status": status, "attachments": at,
				"metadata": map[string]string{"cluster": x.vpc}})
		}
		bdAnswer(w, 200, map[string]any{"volumes": list})
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/cloudvolumes/"):
		c.touch(w, "disk", id, "DELETE "+r.URL.Path)
	default:
		c.mu.Unlock()
		c.owCloud.ServeHTTP(w, r)
		return
	}
	c.mu.Unlock()
}

// foreignRows are the items a careless search would take. Each has its own
// owner, so that a failure names the row.
func foreignRows() []*owRes {
	return []*owRes{
		{owner: "a network without an installation id", kind: "vpc", id: "f1", name: strings.TrimSuffix(owPA, "-aaaaaaaa") + "-region-1-vpc"},
		{owner: "a network whose name only begins like ours", kind: "vpc", id: "f2", name: owPA + "bb-region-1-vpc"},
		{owner: "a key pair whose name only begins like ours", kind: "keypair", id: "f3", name: owPA + "bb-key"},
		{owner: "an address without an installation id", kind: "eip", id: "f4", name: "catalyst-nat-bw"},
		{owner: "the user of a registry's store", kind: "user", id: "f5", name: "registry-store"},
		{owner: "the engine's own user", kind: "user", id: "f6", name: "provisioning-engine"},
		{owner: "a free disk without a mark", kind: "disk", id: "f7", name: "pvc-of-nobody"},
		{owner: "a free disk of a running installation", kind: "disk", id: "f8", name: "pvc-b", vpc: owPB},
		{owner: "a disk marked with the start of our id", kind: "disk", id: "f9", name: "pvc-short", vpc: "aaaaaaaa"},
	}
}

func sweptProject(t *testing.T) *sweptCloud {
	t.Helper()
	neutralizeEVSThrottle(t)
	res := append(owInventory(), foreignRows()...)
	res = append(res, &owRes{owner: "A", kind: "disk", id: "A-disk", name: "pvc-a", vpc: owPA})
	cloud := &sweptCloud{owCloud: &owCloud{t: t, res: res, may: "A"}}
	owServeBucket(t, cloud.owCloud, &obsFakeS3{bucket: owPA, exists: true, listed: true})
	bucketStore := obsEndpointFor
	serveFakeCloud(t, cloud)
	obsEndpointFor = bucketStore
	return cloud
}

func (c *sweptCloud) sweep(t *testing.T, destructive bool, ended ...providers.EndedInstallation) (providers.SweepResult, string, error) {
	t.Helper()
	var lines []string
	res, err := New().SweepOrphans(context.Background(), providers.SweepInput{Creds: sweepCreds, Ended: ended, Destructive: destructive,
		ProtectedIDs: map[string]struct{}{runningB[:8]: {}}, Progress: func(m string) { lines = append(lines, m) }})
	return res, strings.Join(lines, "\n"), err
}

// foreignGone names what is gone of anybody but the ended installation.
func (c *sweptCloud) foreignGone() []string {
	var gone []string
	for _, x := range c.res {
		if x.owner != "A" && x.deleted {
			gone = append(gone, x.owner+": "+x.name)
		}
	}
	return gone
}

var installationA = providers.EndedInstallation{ID: endedA, FQDN: owFQDN}

// Everything of the ended installation goes, of every kind; every other item
// stays, each row of foreignRows included, and is named. A second sweep finds
// nothing to do.
func TestSweepOrphans_RemovesOnlyWhatTheEndedInstallationOwns(t *testing.T) {
	cloud := sweptProject(t)
	res, said, err := cloud.sweep(t, true, installationA)
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if alive, _ := cloud.owLeft("A"); len(alive) != 0 || len(res.Remaining) != 0 {
		t.Errorf("left of the ended installation: %v, reported %v", alive, res.Remaining)
	}
	if gone := cloud.foreignGone(); len(gone) != 0 {
		t.Errorf("removed although not the ended installation's: %v", gone)
	}
	if res.Deleted["OBSBuckets"] != 1 || res.Deleted["EVS"] != 1 {
		t.Errorf("Deleted = %v, want the bucket and the disk", res.Deleted)
	}
	for _, want := range []string{
		"networks " + providers.OfAnother + ", not touched: " + owPA + "bb-region-1-vpc",
		"iam_users " + providers.WithoutMark + ", not touched: admin, provisioning-engine, registry-store",
		"volumes " + providers.WithoutMark + ", not touched: pvc-of-nobody, pvc-short",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("the sweep does not say %q:\n%s", want, said)
		}
	}
	before := len(cloud.changes)
	again, _, err := cloud.sweep(t, true, installationA)
	if err != nil || len(cloud.changes) != before || len(again.Remaining) != 0 {
		t.Errorf("the second sweep: err %v, changes %v, remaining %v; want none", err, cloud.changes[before:], again.Remaining)
	}
}

// Without the destructive gate the sweep only reads, and it reports what is
// there.
func TestSweepOrphans_ReadsOnlyWithoutTheGate(t *testing.T) {
	cloud := sweptProject(t)
	res, _, err := cloud.sweep(t, false, installationA)
	if err != nil || len(cloud.changes) != 0 {
		t.Fatalf("err %v, changes %v", err, cloud.changes)
	}
	for _, want := range []string{"servers ", "volumes pvc-a", "networks ", "buckets " + owPA, "iam_users ", "keypairs "} {
		if !slices.ContainsFunc(res.Remaining[endedA], func(s string) bool { return strings.HasPrefix(s, want) }) {
			t.Errorf("Remaining lacks %q: %v", want, res.Remaining[endedA])
		}
	}
}

// A refused deletion is reported in the cloud's own words, its item remains,
// and everything else goes on as before.
func TestSweepOrphans_ReportsARefusedDeletion(t *testing.T) {
	for refused, remains := range map[string]string{owPA + "-key": "keypairs " + owPA + "-key", "A-disk": "volumes pvc-a"} {
		t.Run(refused, func(t *testing.T) {
			cloud := sweptProject(t)
			cloud.refuse, cloud.words = refused, `{"message":"it is locked by its owner"}`
			res, said, _ := cloud.sweep(t, true, installationA)
			if !strings.Contains(said, "status 409: "+cloud.words) {
				t.Errorf("the cloud's words are missing:\n%s", said)
			}
			if want := []string{remains}; !slices.Equal(res.Remaining[endedA], want) {
				t.Errorf("Remaining = %v, want %v", res.Remaining[endedA], want)
			}
			if alive, _ := cloud.owLeft("A"); len(alive) != 1 {
				t.Errorf("left %v, want the refused item alone", alive)
			}
			if gone := cloud.foreignGone(); len(gone) != 0 {
				t.Errorf("removed although not the ended installation's: %v", gone)
			}
		})
	}
}

// An installation that cannot be told from another one is not searched, and
// nothing changes.
func TestSweepOrphans_PassesOverWhatItCannotTell(t *testing.T) {
	for i, e := range []providers.EndedInstallation{
		{ID: "", FQDN: owFQDN},
		{ID: "aaaaaaaa", FQDN: owFQDN},
		{ID: "aaaaaaaa1122334*", FQDN: owFQDN},
		{ID: endedA},
		{ID: runningB, FQDN: owFQDN},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			cloud := sweptProject(t)
			res, said, err := cloud.sweep(t, true, e)
			if err != nil || len(cloud.changes) != 0 || res.NotSearched[e.ID] == "" {
				t.Errorf("err %v, changes %v, NotSearched %v\n%s", err, cloud.changes, res.NotSearched, said)
			}
		})
	}
}

// A list the cloud does not answer is an error, never an empty project.
func TestSweepOrphans_AnUnreadListIsNotClean(t *testing.T) {
	answers := cleanAnswers()
	answers["/nat_gateways"] = `!500 {"message":"try later"}`
	fakeCloud(t, answers)
	_, err := New().SweepOrphans(context.Background(), providers.SweepInput{Creds: sweepCreds, ProtectedIDs: map[string]struct{}{},
		Ended: []providers.EndedInstallation{installationA}, Destructive: true})
	if err == nil || !strings.Contains(err.Error(), "the nat_gateways are not known: status 500: {\"message\":\"try later\"}") {
		t.Errorf("err = %v", err)
	}
}

// A scaling group of the ended installation is one of its items, also when no
// server runs in it: it goes with its configuration, another installation's
// stays, and one that stays or cannot be listed is said.
func TestSweepOrphans_KnowsTheScalingGroups(t *testing.T) {
	group, configuration, other := owPA+"-gpu-fd1b", owPA+"-gpu-0a1b2c", owPB+"-gpu-fd1b"
	both := []string{"scaling_groups " + group, "scaling_configurations " + configuration}
	for name, c := range map[string]struct {
		readOnly bool
		set      func(*sgCloud)
		left     []string
		unread   string
	}{
		"removed":     {set: func(*sgCloud) {}},
		"read only":   {readOnly: true, set: func(*sgCloud) {}, left: both},
		"refused":     {set: func(c *sgCloud) { c.refuse = true }, left: both},
		"not offered": {set: func(c *sgCloud) { c.absent = true }},
		"not listed":  {set: func(c *sgCloud) { c.badFrom = 1 }, unread: "the scaling_groups are not known"},
	} {
		t.Run(name, func(t *testing.T) {
			swept := sweptProject(t)
			scaling := emptySGCloud(t)
			scaling.own, scaling.behind = owPA, swept
			scaling.add(group, configuration)
			scaling.add(other, owPB+"-gpu-0a1b2c")
			c.set(scaling)
			bucketStore := obsEndpointFor
			serveFakeCloud(t, scaling)
			obsEndpointFor = bucketStore
			// Only a refused removal runs into the limit, so only that case
			// keeps it short. Where the groups go, the first list and the
			// removals alone take longer than 20ms on a busy machine.
			limit := 10 * time.Second
			if scaling.refuse {
				limit = 20 * time.Millisecond
			}
			poll, wait := beforeDestroyPoll, purgeScalingWait
			beforeDestroyPoll, purgeScalingWait = time.Millisecond, limit
			t.Cleanup(func() { beforeDestroyPoll, purgeScalingWait = poll, wait })

			res, said, err := swept.sweep(t, !c.readOnly, installationA)
			var left []string
			for _, item := range res.Remaining[endedA] {
				if strings.HasPrefix(item, "scaling_") {
					left = append(left, item)
				}
			}
			if !slices.Equal(left, c.left) {
				t.Errorf("Remaining = %v, want %v", left, c.left)
			}
			if (err != nil) != (c.unread != "" || scaling.refuse) || err != nil && !strings.Contains(err.Error(), c.unread) {
				t.Errorf("err = %v, want one that says %q", err, c.unread)
			}
			if _, stands := scaling.groups[other]; !stands {
				t.Error("another installation's group is gone")
			}
			if c.unread == "" && !scaling.absent && !strings.Contains(said, "scaling_groups "+providers.OfAnother+", not touched: "+other) {
				t.Errorf("the sweep does not name another installation's group:\n%s", said)
			}
		})
	}
}
