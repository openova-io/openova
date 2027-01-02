package recordoverlap

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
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

// signIn is what the service does when the person signs in with the address: the
// first open invitation of each Organization becomes the person's. It answers
// the role in the Organization org-1.
func signIn(t *testing.T, o store.Organizations, email, person string) string {
	t.Helper()
	invitations, err := o.InvitationsOf(t.Context(), email)
	must(t, err)
	for _, i := range invitations {
		role, err := o.GetMemberRole(t.Context(), i.TenantID, person)
		must(t, err)
		if role == "" {
			must(t, o.BindInvitation(t.Context(), i.TenantID, i.ID, person))
		}
	}
	role, err := o.GetMemberRole(t.Context(), "org-1", person)
	must(t, err)
	return role
}

// An earlier release wrote a row for each invitation, so an address can have two
// open ones with different roles. The person gets the role of the newer one,
// before the move and after it, also where that row took the space of a deleted
// one.
func TestAnInvitedPersonGetsTheSameRoleAfterTheMove(t *testing.T) {
	for i := range 8 {
		reused, moved, older, newer := i&1 > 0, i&2 > 0, "viewer", "admin"
		if i&4 > 0 {
			older, newer = newer, older
		}
		t.Run(fmt.Sprintf("%s then %s, space reused %v, moved %v", older, newer, reused, moved), func(t *testing.T) {
			s := newStage(t)
			s.organization("org-1", 0)
			add := func(email, role string, at int64) string {
				m := &store.Member{TenantID: "org-1", Email: email, Role: role, JoinedAt: time.UnixMilli(at).UTC()}
				must(t, s.store.AddMember(t.Context(), m))
				return m.ID
			}
			left := add("left@example.com", "member", 1000)
			add("invited@example.com", older, 2000)
			if reused { // a member left, and the database cleaned up, as it does by itself
				must(t, s.store.RemoveMemberByID(t.Context(), "org-1", left))
				s.run(`VACUUM ` + s.oldTable("members"))
			}
			add("invited@example.com", newer, 3000)
			from := s.store
			if moved {
				must(t, s.move().Run(t.Context()))
				from = s.inTables()
			}
			if role := signIn(t, from, "invited@example.com", "user-9"); role != newer {
				t.Errorf("the invited person signs in as %q, want the role of the newer invitation, %s", role, newer)
			}
		})
	}
}

// Of several open invitations that came with the move, one more changes the one
// that counts at the sign-in.
func TestAnInvitationAfterTheMoveCountsAtTheSignIn(t *testing.T) {
	s := newStage(t)
	s.organization("org-1", 0)
	for i, role := range []string{"viewer", "admin"} {
		must(t, s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", Email: "invited@example.com", Role: role,
			JoinedAt: time.UnixMilli(int64(1000 + i)).UTC()}))
	}
	must(t, s.move().Run(t.Context()))
	now := s.inTables()
	must(t, now.AddMember(t.Context(), &store.Member{TenantID: "org-1", Email: "invited@example.com", Role: "member"}))
	if role := signIn(t, now, "invited@example.com", "user-9"); role != "member" {
		t.Errorf("the invited person signs in as %q, want the role of the last invitation, member", role)
	}
}

// The last act of an administrator counts, before the move and after it. The
// calls are those of an earlier release: each addition of a person wrote a row,
// and a removal ("-") took one of them away. An owner stays the owner.
func TestTheLastWordOfAnAdministratorCounts(t *testing.T) {
	for _, c := range []struct{ name, calls, want string }{
		{"added as viewer, then as admin", "viewer admin", "admin"},
		{"added as admin, then as viewer", "admin viewer", "viewer"},
		{"added twice as admin, removed, added again as viewer", "admin admin - viewer", "viewer"},
		{"the owner, added as viewer", "owner viewer", "owner"},
	} {
		for _, moved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, moved %v", c.name, moved), func(t *testing.T) {
				s := newStage(t)
				s.organization("org-1", 0)
				for i, role := range strings.Fields(c.calls) {
					if role == "-" {
						_, err := s.docs.Collection("members").DeleteOne(t.Context(),
							bson.D{{Key: "tenant_id", Value: "org-1"}, {Key: "user_id", Value: "user-9"}})
						must(t, err)
						continue
					}
					must(t, s.store.AddMember(t.Context(), &store.Member{TenantID: "org-1", UserID: "user-9", Email: "person@example.com",
						Role: role, JoinedAt: time.UnixMilli(int64(1000 + i)).UTC()}))
				}
				from := s.store
				if moved {
					must(t, s.move().Run(t.Context()))
					from = s.inTables()
				}
				role, err := from.GetMemberRole(t.Context(), "org-1", "user-9")
				must(t, err)
				if role != c.want {
					t.Errorf("the person is %q, want %q", role, c.want)
				}
			})
		}
	}
}

// An older record can hold two rows of one person. The person has the same role
// before the move and after it, in whatever order the rows were written: the
// owner's, otherwise the one of the newer row.
func TestAPersonWithTwoRowsHasTheSameRoleAfterTheMove(t *testing.T) {
	for _, c := range []struct{ older, newer, want string }{
		{"viewer", "admin", "admin"},
		{"admin", "viewer", "viewer"},
		{"admin", "owner", "owner"},
		{"owner", "viewer", "owner"},
		{"member", "viewer", "viewer"},
		{"viewer", "member", "member"},
	} {
		for _, newerFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s then %s, newer written first %v", c.older, c.newer, newerFirst), func(t *testing.T) {
				s := newStage(t)
				s.organization("org-1", 0)
				rows := []*store.Member{
					{TenantID: "org-1", UserID: "user-9", Role: c.older, JoinedAt: time.UnixMilli(1000).UTC()},
					{TenantID: "org-1", UserID: "user-9", Role: c.newer, JoinedAt: time.UnixMilli(2000).UTC()},
				}
				if newerFirst {
					rows[0], rows[1] = rows[1], rows[0]
				}
				for _, m := range rows {
					must(t, s.store.AddMember(t.Context(), m))
				}
				before, err := s.store.GetMemberRole(t.Context(), "org-1", "user-9")
				must(t, err)
				must(t, s.move().Run(t.Context()))
				after, err := s.inTables().GetMemberRole(t.Context(), "org-1", "user-9")
				must(t, err)
				if before != c.want || after != c.want {
					t.Errorf("the role is %q before the move and %q after it, want %q", before, after, c.want)
				}
			})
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
