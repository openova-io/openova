package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// endedElsewhere is this service's listener and its producer over one store,
// with two Organizations of similar names.
type endedElsewhere struct {
	*testing.T
	*MembersCleanupConsumer
	sent          *recordingProducer
	acme, similar string
}

// documentsInUse is the document store as the store in use.
type documentsInUse struct {
	records
	events store.Events
}

func (d documentsInUse) Events() store.Events { return d.events }

// onEachStore runs test with the listener as the service builds it (WorkOn), on
// the document store and on the tables (which need their database).
func onEachStore(t *testing.T, test func(e *endedElsewhere)) {
	for name, open := range map[string]func(t *testing.T, broker store.Events) storeInUse{
		"documents": func(t *testing.T, broker store.Events) storeInUse {
			s, _ := newStore(t)
			return documentsInUse{s, broker}
		},
		"tables": func(t *testing.T, _ store.Events) storeInUse {
			tables := store.NewTables(storetest.Pool(t, storetest.Database(t)))
			if err := tables.CreateSchema(t.Context()); err != nil {
				t.Fatal(err)
			}
			return tables
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := &endedElsewhere{T: t, sent: &recordingProducer{}}
			_, e.MembersCleanupConsumer = (&Handler{Producer: e.sent}).WorkOn(open(t, e.sent))
			e.acme, e.similar = e.create("acme", statusActive), e.create("acme-2", statusActive)
			test(e)
		})
	}
}

func (e *endedElsewhere) create(slug, status string) string {
	e.Helper()
	o := &store.Tenant{Slug: slug, Subdomain: slug, Name: slug, OwnerID: "owner-of-" + slug, PlanID: "s", Status: status}
	if err := e.organizations().(store.Organizations).CreateOwned(e.Context(), o); err != nil {
		e.Fatal(err)
	}
	return o.ID
}

func (e *endedElsewhere) set(id, status string) {
	e.Helper()
	if _, err := e.organizations().Change(e.Context(), id, store.Change{Edit: func(o *store.Tenant) error {
		o.Status = status
		return nil
	}}); err != nil {
		e.Fatal(err)
	}
}

// reported is the controller's report of an Organization deleted at that time.
func reported(part, slug, tenantID string, at time.Time) *events.Event {
	e := mkMembersTenantDeletedEvent(tenantID, slug)
	if tenantID == "" {
		e.Data, _ = json.Marshal(map[string]string{"id": slug, "slug": slug})
	}
	e.ID, e.Timestamp = "uid-1-"+part, at
	return e
}

func (e *endedElsewhere) hear(list ...*events.Event) {
	e.Helper()
	if err := e.Start(e.Context(), feed(list)); err != nil {
		e.Fatal(err)
	}
}

// stands checks that the record is there with this status and its owner; gone
// that neither is there, and that no record holds the name.
func (e *endedElsewhere) stands(id, status string) {
	e.Helper()
	o, err := e.organizations().GetTenant(e.Context(), id)
	if err != nil || o == nil {
		e.Fatalf("the record %s: %v, %v; want it to stand", id, o, err)
	}
	if o.Status != status {
		e.Errorf("the record of %s is %q, want %q", o.Slug, o.Status, status)
	}
	if n := e.members(id); n != 1 {
		e.Errorf("%s has %d members, want its owner", o.Slug, n)
	}
}

func (e *endedElsewhere) gone(id, slug string) {
	e.Helper()
	o, err := e.organizations().GetTenant(e.Context(), id)
	if err != nil || o != nil {
		e.Errorf("the record of %s: %+v, %v; want none", slug, o, err)
	}
	if n := e.members(id); n != 0 {
		e.Errorf("%s still has %d members", slug, n)
	}
	if named, err := e.organizations().TenantsBySlug(e.Context(), slug); err != nil || len(named) != 0 {
		e.Errorf("%d records hold the name %s (%v), want it free", len(named), slug, err)
	}
}

func (e *endedElsewhere) members(id string) int {
	e.Helper()
	list, err := e.organizations().(store.Organizations).ListMembers(e.Context(), id)
	if err != nil {
		e.Fatal(err)
	}
	return len(list)
}

func soon() time.Time { return time.Now().Add(time.Hour) }

// An Organization deleted in the console, which this service did not order: its
// record, its members and its name go, also when the report comes again.
func TestEndedElsewhere_TheRecordGoes(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		start, end := reported("start", "acme", e.acme, soon()), reported("end", "acme", e.acme, soon())
		e.hear(start)
		e.gone(e.acme, "acme")
		e.hear(start, end, end)
		e.stands(e.similar, statusActive)
		if len(e.sent.published) != 0 {
			e.Errorf("%d events sent for a report that names its record", len(e.sent.published))
		}
	})
}

// A suspended Organization, and one whose ordered deletion failed, ran as well.
func TestEndedElsewhere_EveryOrganizationThatRanEnds(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		e.set(e.acme, "suspended")
		e.set(e.similar, statusDeleted)
		if said, err := e.organizations().(store.Organizations).FailDeletion(e.Context(), e.similar, "It still runs."); err != nil || !said {
			e.Fatal(said, err)
		}
		e.hear(reported("start", "acme", e.acme, soon()), reported("start", "acme-2", e.similar, soon()))
		e.gone(e.acme, "acme")
		e.gone(e.similar, "acme-2")
	})
}

// The Organization carried no id of its record. The report goes out again with
// it, as the controller's and of the same time, and that one ends the record. A
// repeat has the same event id, and finds nothing once the record is gone.
func TestEndedElsewhere_ByTheNameAlone(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		at := soon()
		bare := reported("start", "acme", "", at)
		e.hear(bare, bare)
		e.stands(e.acme, statusActive)
		if len(e.sent.published) != 2 || e.sent.published[0].ID != e.sent.published[1].ID {
			e.Fatalf("sent %+v, want the same event at each repeat", e.sent.published)
		}
		full := e.sent.published[0]
		var body map[string]string
		if err := json.Unmarshal(full.Data, &body); err != nil {
			e.Fatal(err)
		}
		if full.Type != "tenant.deleted" || full.Source != organizationController || full.TenantID != "acme" || !full.Timestamp.Equal(at) ||
			full.ID == bare.ID || body["id"] != "acme" || body["slug"] != "acme" || body["tenant_id"] != e.acme {
			e.Fatalf("sent %+v with %v, want the controller's report with the id of the record", full, body)
		}
		e.hear(full)
		e.gone(e.acme, "acme")
		e.stands(e.similar, statusActive)
		e.hear(bare, full)
		if len(e.sent.published) != 2 {
			e.Errorf("%d events sent after the record was gone, want no further one", len(e.sent.published)-2)
		}
	})
}

// The name was free and a new Organization has it when the old one's report
// arrives late: nothing of the new one ends, by either key.
func TestEndedElsewhere_ALateReportLeavesTheNewOrganizationOfTheName(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		before := time.Now().Add(-time.Hour)
		e.hear(reported("end", "acme", "", before), reported("end", "acme", "the-former-record", before), reported("end", "acme", e.acme, before))
		e.stands(e.acme, statusActive)
		if len(e.sent.published) != 0 {
			e.Errorf("the report of the former Organization went out with the new one's record: %+v", e.sent.published[0])
		}
	})
}

// An order before, during or after a failed launch may be paid: the launch or
// the pay-back decides on it, not the deletion of what stands in the cluster.
func TestEndedElsewhere_AnOrderThatNeverRanStays(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		for _, status := range []string{statusPendingPayment, statusProvisioning, statusFailed} {
			e.set(e.acme, status)
			e.hear(reported("start", "acme", "", soon()), reported("start", "acme", e.acme, soon()))
			e.stands(e.acme, status)
		}
		if len(e.sent.published) != 0 {
			e.Errorf("%d reports sent for it, want none", len(e.sent.published))
		}
	})
}

// A label that names the record of another Organization ends neither.
func TestEndedElsewhere_TheRecordOfAnotherNameStays(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		e.hear(reported("start", "acme", e.similar, soon()))
		e.stands(e.acme, statusActive)
		e.stands(e.similar, statusActive)
	})
}

// The deletion this service ordered is on its way: the members go with the
// report, and the record stays for provision.tenant_removed or tenant_failed.
func TestEndedElsewhere_AnOrderedDeletionKeepsItsRecord(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		e.set(e.acme, statusDeleted)
		e.hear(reported("start", "acme", "", soon()), reported("start", "acme", e.acme, soon()))
		o, err := e.organizations().GetTenant(e.Context(), e.acme)
		if err != nil || o == nil || o.Status != statusDeleted {
			t.Fatalf("the record: %+v, %v; want it to wait for the end of the removal", o, err)
		}
		if n := e.members(e.acme); n != 0 {
			e.Errorf("%d members left", n)
		}
	})
}

// An Organization this service never knew ends quietly.
func TestEndedElsewhere_AnUnknownOrganizationEndsQuietly(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		e.hear(reported("start", "other", "", soon()), reported("start", "other", "no-such-record", soon()))
		e.stands(e.acme, statusActive)
		e.stands(e.similar, statusActive)
		if len(e.sent.published) != 0 {
			e.Errorf("%d events sent", len(e.sent.published))
		}
	})
}

// twoOfAName answers every name with two records that ran.
type twoOfAName struct{ endedRecords }

func (twoOfAName) TenantsBySlug(context.Context, string) ([]store.Tenant, error) {
	return []store.Tenant{{ID: "one", Status: statusActive}, {ID: "two", Status: statusActive}}, nil
}

// With two records of a name nobody can say whose end was reported: none is named.
func TestEndedElsewhere_TwoRecordsOfTheNameStay(t *testing.T) {
	sent := &recordingProducer{}
	c := &MembersCleanupConsumer{Producer: sent, ended: twoOfAName{}}
	if err := c.Start(t.Context(), feed{reported("start", "acme", "", soon())}); err != nil || len(sent.published) != 0 {
		t.Errorf("%v, sent %+v; want nothing sent", err, sent.published)
	}
}

var errAway = errors.New("the database is away")

// breaksAt fails once at the named step.
type breaksAt struct {
	endedRecords
	step string
}

func (b *breaksAt) away(step string) error {
	if b.step != step {
		return nil
	}
	b.step = ""
	return errAway
}

func (b *breaksAt) TenantsBySlug(ctx context.Context, slug string) ([]store.Tenant, error) {
	if err := b.away("names"); err != nil {
		return nil, err
	}
	return b.endedRecords.TenantsBySlug(ctx, slug)
}

func (b *breaksAt) Change(ctx context.Context, id string, c store.Change) (*store.Tenant, error) {
	if err := b.away("status"); err != nil {
		return nil, err
	}
	return b.endedRecords.Change(ctx, id, c)
}

func (b *breaksAt) DeleteMembersByTenant(ctx context.Context, id string) (int64, bool, error) {
	if err := b.away("members"); err != nil {
		return 0, false, err
	}
	return b.endedRecords.DeleteMembersByTenant(ctx, id)
}

func (b *breaksAt) Remove(ctx context.Context, id string) (bool, error) {
	if err := b.away("record"); err != nil {
		return false, err
	}
	return b.endedRecords.Remove(ctx, id)
}

// Whatever step fails, the event comes again and the next pass finishes. The
// time of the report is that of the deletion, before this service's own write.
func TestEndedElsewhere_TheNextDeliveryFinishesWhatBrokeOff(t *testing.T) {
	for _, step := range []string{"status", "members", "record"} {
		t.Run(step, func(t *testing.T) {
			onEachStore(t, func(e *endedElsewhere) {
				report := reported("start", "acme", e.acme, time.Now().Add(50*time.Millisecond))
				time.Sleep(100 * time.Millisecond)
				e.ended = &breaksAt{e.Store.Organizations(nil), step}
				if err := e.Start(e.Context(), feed{report}); !errors.Is(err, errAway) {
					e.Fatalf("the failed delivery: %v, want its error, so that it comes again", err)
				}
				e.hear(report)
				e.ended = nil
				e.gone(e.acme, "acme")
				e.stands(e.similar, statusActive)
			})
		})
	}
}

type refusingProducer struct{ recordingProducer }

func (*refusingProducer) Publish(context.Context, string, *events.Event) error { return errAway }

func TestEndedElsewhere_ANameThatIsNotSentComesAgain(t *testing.T) {
	onEachStore(t, func(e *endedElsewhere) {
		bare := reported("start", "acme", "", soon())
		e.Producer = &refusingProducer{}
		if err := e.Start(e.Context(), feed{bare}); !errors.Is(err, errAway) {
			e.Errorf("the bus refused: %v, want the error", err)
		}
		e.Producer, e.ended = e.sent, &breaksAt{e.Store.Organizations(nil), "names"}
		if err := e.Start(e.Context(), feed{bare}); !errors.Is(err, errAway) {
			e.Errorf("the records are not readable: %v, want the error", err)
		}
		if e.hear(bare); len(e.sent.published) != 1 {
			e.Errorf("%d events sent, want 1", len(e.sent.published))
		}
	})
}
