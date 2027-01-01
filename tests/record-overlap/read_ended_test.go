package recordoverlap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// A request whose time runs out while one of its reads is on the way has not
// been answered by the database. The Organization is there, so whichever read
// it is, the caller is told to try again: never that there is no Organization,
// no member or no list, and never that a name is free.
func TestAReadWhoseTimeRunsOutIsNeverToldAsNotFound(t *testing.T) {
	apps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]catalog.App{{ID: unpaidApp, Slug: "blog", Deployable: true}})
	}))
	t.Cleanup(apps.Close)
	offer := soldOffer(t)
	for name, c := range map[string]struct {
		request
		reads int // how many of its reads the request waits for, at least
	}{
		"look at it": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.GetOrg }}, 3},
		"list one's own": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.ListOrgs }}, 2},
		"edit": {edit, 4},
		"delete": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.DeleteOrg }}, 3},
		"list the members": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.ListMembers }}, 3},
		"remove a member": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.RemoveMember }}, 3},
		"install": {request{`{"slug":"blog"}`, owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.InstallApp }}, 3},
		"uninstall": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.UninstallApp }}, 5},
		"look at an uninstall": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.UninstallPreview }}, 3},
		"list the backing services": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.ListBackingServices }}, 3},
		"list the application states": {request{"", owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.ListAppStatuses }}, 3},
		"ask for the name": {request{"", nil,
			func(h *handlers.Handler) http.HandlerFunc { return h.CheckSlug }}, 1},
		"order under the name": {request{`{"slug":"example","name":"Example","plan_id":"s"}`, owner,
			func(h *handlers.Handler) http.HandlerFunc { return h.CreateOrg }}, 1},
		"admin look": {request{"", superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminGetTenant }}, 1},
		"admin list": {request{"", superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminListTenants }}, 2},
		"admin status": {request{`{"status":"suspended"}`, superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminUpdateStatus }}, 3},
		"admin delete": {request{"", superadmin,
			func(h *handlers.Handler) http.HandlerFunc { return h.AdminDeleteTenant }}, 2},
		"billing asks whose they are": {request{"", nil,
			func(h *handlers.Handler) http.HandlerFunc { return h.InternalListOwnedOrganizations }}, 1},
		"billing asks for the address": {request{"", nil,
			func(h *handlers.Handler) http.HandlerFunc { return h.InternalGetSubdomain }}, 1},
		"billing asks for the values": {request{"", nil,
			func(h *handlers.Handler) http.HandlerFunc { return h.InternalGetAppConfigs }}, 1},
	} {
		db := newDatabase(t)
		t.Run(name, func(t *testing.T) {
			s := store.New(client, db)
			h := &handlers.Handler{Store: s, Producer: &heard{}, Catalog: catalog.New(apps.URL), Pool: orgpool.New("homes.example"), Offer: offer}
			o := newOrganization(t, s, active)
			for user, role := range map[string]string{"owner": "owner", "its-member": "member"} {
				must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: user, Role: role}))
			}
			t.Parallel() // not before: a write has 5 seconds, and the cases would make their records at once
			nth := 1
			for ; ; nth++ {
				answer, ended := c.whoseReadEnds(t, h, o.ID, nth)
				if !ended {
					break
				}
				if answer.Code != http.StatusServiceUnavailable || !strings.Contains(answer.Body.String(), "again") {
					t.Errorf("the time ran out during read %d: answered %d %s, want 503 and to try again",
						nth, answer.Code, strings.TrimSpace(answer.Body.String()))
				}
			}
			if nth-1 < c.reads {
				t.Errorf("the time ran out during %d reads, want at least %d", nth-1, c.reads)
			}
		})
	}
}

// The order of a free name reads twice at least: before its record is written and
// after it. Whichever read does not end, the customer is told to try again and no
// record of his holds the name.
func TestAnOrderWhoseReadDoesNotEndHoldsNoName(t *testing.T) {
	db := newDatabase(t)
	h := shop(t, store.New(client, db))
	order := request{`{"slug":"acme","name":"Acme","plan_id":"s"}`, owner,
		func(h *handlers.Handler) http.HandlerFunc { return h.CreateOrg }}
	nth := 1
	for ; ; nth++ {
		answer, ended := order.whoseReadEnds(t, h, "", nth)
		if !ended {
			break
		}
		if answer.Code != http.StatusServiceUnavailable || !strings.Contains(answer.Body.String(), "again") {
			t.Errorf("the time ran out during read %d: answered %d %s, want 503 and to try again",
				nth, answer.Code, strings.TrimSpace(answer.Body.String()))
		}
		if n, m := count(t, db, "tenants", bson.D{}), count(t, db, "members", bson.D{}); n != 0 || m != 0 {
			t.Errorf("the time ran out during read %d: %d records and %d member rows are left, want none", nth, n, m)
		}
	}
	if nth-1 < 2 {
		t.Errorf("the time ran out during %d reads, want at least 2", nth-1)
	}
}

// whoseReadEnds sends the request and lets its time run out while its nth read
// is on the way. false: the request does not wait for that many reads.
func (q request) whoseReadEnds(t *testing.T, h *handlers.Handler, id string, nth int) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	var reads atomic.Int64
	var ended atomic.Bool
	ctx, cancel := context.WithCancel(middleware.WithClaims(t.Context(), q.claims))
	defer cancel()
	timed := &runsOut{Context: ctx}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(q.body))
	r.SetPathValue("id", id)
	r.SetPathValue("userId", "its-member")
	r.SetPathValue("slug", "blog")
	if q.claims == nil { // the name is asked for by a path of its own
		r.SetPathValue("slug", "example")
	}
	answer := httptest.NewRecorder()
	q.handle(h)(answer, r.WithContext(context.WithValue(timed, onRead{}, func(of context.Context, _ bson.Raw) {
		if reads.Add(1) != int64(nth) {
			return
		}
		cancel()
		select {
		case <-of.Done():
			ended.Store(true)
		case <-time.After(2 * time.Second):
			// What follows a written change has its own time and goes on.
		}
	})))
	return answer, ended.Load()
}

// runsOut is a context whose end is the end of its time, at the moment the test
// chooses.
type runsOut struct{ context.Context }

func (c *runsOut) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func (*runsOut) Deadline() (time.Time, bool) { return time.Now().Add(time.Hour), true }

// A database that does not answer keeps nobody longer than his time: the record
// is there, behind a lock, and the caller is told to try again.
func TestADatabaseThatDoesNotAnswerIsToldAsSuch(t *testing.T) {
	db := newDatabase(t)
	s := store.New(client, db)
	h := &handlers.Handler{Store: s, Producer: &heard{}}
	o := newOrganization(t, s, active)
	must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
	pg, err := pgx.Connect(t.Context(), os.Getenv(dsnVariable))
	must(t, err)
	defer func() { must(t, pg.Close(context.Background())) }()
	tx, err := pg.Begin(t.Context())
	must(t, err)
	rows, err := tx.Query(t.Context(), "select format('%I.%I', schemaname, tablename) from pg_tables where schemaname = $1", db)
	must(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(t, err)
	_, err = tx.Exec(t.Context(), "lock table "+strings.Join(tables, ", ")+" in access exclusive mode")
	must(t, err)

	began := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	answer := request{"", superadmin,
		func(h *handlers.Handler) http.HandlerFunc { return h.AdminGetTenant }}.send(ctx, h, o.ID)
	if answer.Code != http.StatusServiceUnavailable {
		t.Errorf("answered %d %s, want 503", answer.Code, answer.Body)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the caller had 300ms and was answered after %s", took)
	}
	must(t, tx.Rollback(t.Context()))
	if got := read(t, s, o.ID); got.Slug != "example" {
		t.Errorf("the Organization is %q after the lock, want example", got.Slug)
	}
}

// The document database answers a find whose maxTimeMS is over with what it has
// found so far, at times with nothing and no error. So no read names a time,
// and a read of a record that is there finds it or fails, however short its
// time is.
func TestAReadCutShortFindsTheRecordOrFails(t *testing.T) {
	s := store.New(client, newDatabase(t))
	o := newOrganization(t, s, active)
	must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
	var timed, found, ended, missing, other atomic.Int64
	noTime := func(_ context.Context, command bson.Raw) {
		if _, err := command.LookupErr("maxTimeMS"); err == nil {
			timed.Add(1)
		}
	}
	for name, look := range map[string]func(context.Context) (bool, error){
		"by its id": func(ctx context.Context) (bool, error) {
			got, err := s.GetTenant(ctx, o.ID)
			return got != nil, err
		},
		"by its name": func(ctx context.Context) (bool, error) {
			got, err := s.TenantsBySlug(ctx, "example")
			return len(got) > 0, err
		},
		"its owner": func(ctx context.Context) (bool, error) {
			role, err := s.GetMemberRole(ctx, o.ID, "owner")
			return role != "", err
		},
		"its members": func(ctx context.Context) (bool, error) {
			got, err := s.ListMembers(ctx, o.ID)
			return len(got) > 0, err
		},
		"its owner's": func(ctx context.Context) (bool, error) {
			got, err := s.ListOwnedOrganizations(ctx, "owner")
			return len(got) > 0, err
		},
	} {
		timed.Store(0)
		found.Store(0)
		ended.Store(0)
		missing.Store(0)
		other.Store(0)
		var readers []func()
		for reader := range 8 {
			readers = append(readers, func() {
				var whole time.Duration // how long a read takes that has all the time
				for i := range 500 {
					if i%10 == 0 {
						began := time.Now()
						if there, err := look(t.Context()); !there || err != nil {
							t.Errorf("%s: found %v with all the time, %v", name, there, err)
						}
						whole = time.Since(began)
					}
					// The 4000 limits lie evenly between nothing and twice that time.
					limit := 2 * whole * time.Duration(i%10*400+i/10*8+reader) / 4000
					ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), onRead{}, noTime), limit)
					there, err := look(ctx)
					cancel()
					switch {
					case there && err == nil:
						found.Add(1)
					case err == nil:
						missing.Add(1)
					case errors.Is(err, store.ErrReadEnded) && errors.Is(err, context.DeadlineExceeded):
						ended.Add(1)
					default:
						other.Add(1)
						t.Logf("%s: %v", name, err)
					}
				}
			})
		}
		atOnce(readers...)
		t.Logf("%s: found %d, ended %d", name, found.Load(), ended.Load())
		if found.Load() == 0 || ended.Load() == 0 {
			t.Errorf("%s: this shows nothing: the times were all too short or all long enough", name)
		}
		if n := missing.Load(); n > 0 {
			t.Errorf("%s: %d reads of a record that is there found none", name, n)
		}
		if n := other.Load(); n > 0 {
			t.Errorf("%s: %d reads whose time was over did not say so", name, n)
		}
		if n := timed.Load(); n > 0 {
			t.Errorf("%s: %d reads named the time they have to the database", name, n)
		}
	}
}
