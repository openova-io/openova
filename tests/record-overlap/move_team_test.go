package recordoverlap

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// teamRow is what a row of a team says: who has it and with which role. An
// invitation that waits has no person.
type teamRow struct{ user, email, role string }

// team is every row of the Organizations by its id.
func team(t *testing.T, from store.Organizations, organizations ...string) map[string]teamRow {
	t.Helper()
	all := map[string]teamRow{}
	for _, id := range organizations {
		members, err := from.ListMembers(context.Background(), id)
		must(t, err)
		for _, m := range members {
			all[m.ID] = teamRow{m.UserID, m.Email, m.Role}
		}
	}
	return all
}

// An invitation and a role that were written before the move are there after
// it, and the person who was invited before it signs in after it.
func TestATeamIsTheSameAfterTheMove(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 2)
	s.organization("org-2", 0)
	invite := func(organization, email, role string) string {
		m := &store.Member{TenantID: organization, Email: email, Role: role}
		must(t, s.store.AddMember(t.Context(), m))
		return m.ID
	}
	waits := invite("org-1", "invited@example.com", "viewer")
	again := invite("org-1", "invited@example.com", "admin") // as an older record may hold it
	other := invite("org-2", "invited@example.com", "member")
	taken := invite("org-2", "taken@example.com", "admin")
	gone := invite("org-2", "gone@example.com", "admin")
	must(t, s.store.BindInvitation(t.Context(), "org-2", taken, "user-9"))
	must(t, s.store.RemoveMemberByID(t.Context(), "org-2", gone))
	must(t, s.store.SetMemberRole(t.Context(), "org-1", s.memberID("org-1", "user-0"), "other@example.com", "admin"))
	before, records := team(t, s.store, "org-1", "org-2"), s.records(s.store, "org-1", "org-2")

	must(t, s.move().Run(t.Context()))
	now := s.inTables()
	if got := s.records(now, "org-1", "org-2"); got != records {
		t.Errorf("the tables hold %s, the documents held %s", got, records)
	}
	if got := team(t, now, "org-1", "org-2"); fmt.Sprint(got) != fmt.Sprint(before) || len(got) != 8 {
		t.Errorf("the teams are %v, were %v", got, before)
	}
	invitations, err := now.InvitationsOf(t.Context(), "invited@example.com")
	must(t, err)
	waiting := map[string]bool{}
	for _, m := range invitations {
		waiting[m.ID] = true
	}
	if len(invitations) != 3 || !waiting[waits] || !waiting[again] || !waiting[other] {
		t.Errorf("the invitations that wait are %+v, want %s, %s and %s", invitations, waits, again, other)
	}

	must(t, now.BindInvitation(t.Context(), "org-1", waits, "user-10"))
	must(t, now.BindInvitation(t.Context(), "org-2", other, "user-10"))
	for organization, want := range map[string]string{"org-1": "viewer", "org-2": "member"} {
		role, err := now.GetMemberRole(t.Context(), organization, "user-10")
		must(t, err)
		if role != want {
			t.Errorf("the invited person has the role %q in %s, want %q", role, organization, want)
		}
	}
}

// Teams change while the move runs: people are invited, take their invitation,
// get another role, and are withdrawn. The tables hold each row as the last
// change that was taken left it; a change that was refused is in no store.
func TestNoChangeOfATeamIsLostByTheMove(t *testing.T) {
	others, err := mongo.Connect(options.Client().ApplyURI(documentsURI).SetMaxPoolSize(200))
	must(t, err)
	defer func() { _ = others.Disconnect(context.Background()) }()
	for round := range 4 {
		s := newStage(t)
		var ids []string
		for i := range 20 {
			ids = append(ids, fmt.Sprintf("org-%d", i))
			s.organization(ids[i], 1)
		}
		before := team(t, s.store, ids...)
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		want := map[string]teamRow{}
		var invited, bound, changed, withdrawn, refused atomic.Int32
		var writers sync.WaitGroup
		for w := range 12 {
			older := store.New(others, s.name).Organizations(&sentTypes{})
			writers.Go(func() {
				type own struct {
					organization, id string
					teamRow
				}
				var rows []own // as the last change that was taken left them
				for i := 0; ctx.Err() == nil; i++ {
					var err error
					count := &invited
					if i%5 == 0 || len(rows) == 0 {
						m := &store.Member{TenantID: ids[(w*7+i)%len(ids)], Email: fmt.Sprintf("late-%d-%d@example.com", w, i), Role: "viewer"}
						if err = older.AddMember(context.Background(), m); err == nil {
							rows = append(rows, own{m.TenantID, m.ID, teamRow{"", m.Email, m.Role}})
						}
					} else {
						at := i * 13 % len(rows)
						row := rows[at]
						switch {
						case i%7 == 0:
							count = &withdrawn
							if err = older.RemoveMemberByID(context.Background(), row.organization, row.id); err == nil {
								rows = append(rows[:at], rows[at+1:]...)
							}
						case row.user == "":
							count, row.user = &bound, "person of "+row.email
							if err = older.BindInvitation(context.Background(), row.organization, row.id, row.user); err == nil {
								rows[at] = row
							}
						default:
							count, row.email = &changed, fmt.Sprintf("late-%d-%d@example.com", w, i)
							row.role = map[string]string{"viewer": "admin", "admin": "viewer"}[row.role]
							if err = older.SetMemberRole(context.Background(), row.organization, row.id, row.email, row.role); err == nil {
								rows[at] = row
							}
						}
					}
					if err == nil {
						count.Add(1)
						continue
					}
					if !store.SaysMoved(err) && !strings.Contains(err.Error(), "are being moved") {
						t.Errorf("a change is answered with %v", err)
					}
					refused.Add(1)
				}
				mu.Lock()
				defer mu.Unlock()
				for _, row := range rows {
					want[row.id] = row.teamRow
				}
			})
		}
		time.Sleep(time.Duration(60+round*60) * time.Millisecond)
		limited, end := context.WithTimeout(t.Context(), time.Minute)
		err := s.move().Run(limited)
		end()
		time.Sleep(50 * time.Millisecond)
		cancel()
		writers.Wait()
		must(t, err)
		if !s.marked() {
			t.Fatal("the move did not come to its end beside the writers")
		}
		got := team(t, s.inTables(), ids...)
		for id, row := range want {
			if got[id] != row {
				t.Errorf("round %d: the row %s is %+v in the tables, the last change that was taken left %+v", round, id, got[id], row)
			}
		}
		for id, row := range got {
			if _, known := want[id]; !known && before[id] != row {
				t.Errorf("round %d: the tables hold %+v, which was withdrawn or never answered as taken", round, row)
			}
		}
		if len(got) != len(before)+len(want) {
			t.Errorf("round %d: %d rows, want %d", round, len(got), len(before)+len(want))
		}
		for name, n := range map[string]*atomic.Int32{"invited": &invited, "bound": &bound, "changed": &changed, "withdrawn": &withdrawn, "refused": &refused} {
			if n.Load() == 0 {
				t.Errorf("round %d: none was %s: the writers did not meet the move", round, name)
			}
		}
	}
}
