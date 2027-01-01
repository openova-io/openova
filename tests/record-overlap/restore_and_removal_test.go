package recordoverlap

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// removals are the two ways in which the events of a deletion take the members
// of an Organization away.
var removals = map[string]struct {
	remove      func(context.Context, *store.Store, string) (bool, error)
	keepsRecord bool
}{
	"members": {func(ctx context.Context, s *store.Store, id string) (bool, error) {
		_, applied, err := s.DeleteMembersByTenant(ctx, id)
		return applied, err
	}, true},
	"record and members": {func(ctx context.Context, s *store.Store, id string) (bool, error) {
		return s.DeleteTenant(ctx, id)
	}, false},
}

// restore is an administrator taking a deletion back.
var restore = request{`{"status":"active"}`, superadmin,
	func(h *handlers.Handler) http.HandlerFunc { return h.AdminUpdateStatus }}

// deletedWithMembers is a deleted Organization whose members are still there.
func deletedWithMembers(t *testing.T, s *store.Store) *store.Tenant {
	t.Helper()
	o := newOrganization(t, s, "deleted")
	for user, role := range map[string]string{"owner": "owner", "colleague": "admin"} {
		must(t, s.AddMember(context.Background(), &store.Member{TenantID: o.ID, UserID: user, Role: role}))
	}
	return o
}

func countMembers(t *testing.T, s *store.Store, id string) int {
	t.Helper()
	members, err := s.ListMembers(context.Background(), id)
	must(t, err)
	return len(members)
}

// One process has read that the Organization is deleted and is about to claim
// its version, when an administrator restores it through another process. That
// change has ended and its claim is tidied away, so the number is free again:
// only the version in the record says that somebody was here.
func TestARestoreBeforeTheClaimOfARemovalKeepsEveryMember(t *testing.T) {
	for name, c := range removals {
		t.Run(name, func(t *testing.T) {
			one, other := twoProcesses(t)
			h := &handlers.Handler{Store: other, Producer: &broker{created: map[string]int{}}}
			o := deletedWithMembers(t, other)
			var once sync.Once
			code := 0
			ctx := context.WithValue(context.Background(), onInsert{}, func() {
				once.Do(func() { code = restore.send(context.Background(), h, o.ID).Code })
			})
			applied, err := c.remove(ctx, one, o.ID)
			must(t, err)
			if code != http.StatusOK {
				t.Fatalf("the restore was answered %d, want %d", code, http.StatusOK)
			}
			if applied {
				t.Error("the removal says that it was carried out, after the Organization was restored")
			}
			if status, n := read(t, other, o.ID).Status, countMembers(t, other, o.ID); status != active || n != 2 {
				t.Errorf("the restored Organization is %q with %d members, want %q with 2", status, n, active)
			}
		})
	}
}

// Nobody restores: the removal is carried out, and once more when its event
// comes again.
func TestARemovalNobodyTakesBackIsCarriedOut(t *testing.T) {
	for name, c := range removals {
		t.Run(name, func(t *testing.T) {
			s := store.New(client, newDatabase(t))
			o := deletedWithMembers(t, s)
			for _, delivery := range []string{"first", "second"} {
				applied, err := c.remove(context.Background(), s, o.ID)
				must(t, err)
				got, err := s.GetTenant(context.Background(), o.ID)
				must(t, err)
				if n := countMembers(t, s, o.ID); !applied || n != 0 || (got != nil) != c.keepsRecord {
					t.Errorf("%s delivery: carried out %v, %d members left, record there %v, want true, 0, %v",
						delivery, applied, n, got != nil, c.keepsRecord)
				}
			}
		})
	}
}

// The restore and the removal meet in two processes at any moment. A restored
// Organization has its owner as a member, and without a record there is no
// member either.
func TestARestoreAndARemovalInTwoProcessesLeaveNoHalf(t *testing.T) {
	for name, c := range removals {
		t.Run(name, func(t *testing.T) {
			one, other := twoProcesses(t)
			h := &handlers.Handler{Store: other, Producer: &broker{created: map[string]int{}}}
			ctx := context.Background()
			restored, closed, rowsAlone, wrongAnswer := 0, 0, 0, 0
			for range rounds {
				o := deletedWithMembers(t, one)
				code := 0
				atOnce(func() { code = restore.send(ctx, h, o.ID).Code }, func() {
					if _, err := c.remove(ctx, one, o.ID); err != nil {
						t.Error(err)
					}
				})
				got, err := one.GetTenant(ctx, o.ID)
				must(t, err)
				role, err := one.GetMemberRole(ctx, o.ID, "owner")
				must(t, err)
				want := http.StatusOK
				if got == nil {
					want = http.StatusNotFound
				}
				if code != want {
					wrongAnswer++
				}
				switch {
				case got == nil && countMembers(t, one, o.ID) > 0:
					rowsAlone++
				case got != nil && role != "owner":
					closed++
				case got != nil:
					restored++
				}
			}
			t.Logf("%d rounds: restored with its owner in %d, without in %d, members without a record in %d, answered wrongly in %d",
				rounds, restored, closed, rowsAlone, wrongAnswer)
			if closed+rowsAlone+wrongAnswer > 0 {
				t.Errorf("of %d rounds, a restored Organization had no owner in %d, members had no record in %d and the restore was answered wrongly in %d",
					rounds, closed, rowsAlone, wrongAnswer)
			}
		})
	}
}

// A process ended with its claim of the next version of a deleted Organization.
// The removal of the members passes over that claim, closes its version and
// writes nothing to the record. A restore after it is not refused by the closed
// version: the claim still says that it is closed.
func TestARestoreAfterARemovalThatPassedOverAClaim(t *testing.T) {
	ctx := context.Background()
	db := newDatabase(t)
	one, other := store.New(client, db), store.New(client, db)
	must(t, one.EnsureIndexes(ctx))
	clocksApart(other, one)
	o := deletedWithMembers(t, one)
	_, err := client.Database(db).Collection("tenant_changes").InsertOne(ctx, bson.D{
		{Key: "_id", Value: o.ID + "|1"}, {Key: "tenant_id", Value: o.ID},
		{Key: "n", Value: int64(1)}, {Key: "at", Value: time.Now().UTC()}})
	must(t, err)
	if n, applied, err := one.DeleteMembersByTenant(ctx, o.ID); err != nil || !applied || n != 2 {
		t.Fatalf("the removal took %d members, carried out %v, %v, want 2", n, applied, err)
	}
	h := &handlers.Handler{Store: one, Producer: &broker{created: map[string]int{}}}
	if a := restore.send(ctx, h, o.ID); a.Code != http.StatusOK {
		t.Errorf("the restore was answered %d %s", a.Code, a.Body)
	}
	if status := read(t, one, o.ID).Status; status != active {
		t.Errorf("the restored Organization is %q", status)
	}
}
