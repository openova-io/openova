package handlers

// erasure_test.go — an erasure takes a person out of every team: the rows, the
// invitations that wait for the address, and the Organizations' records
// (ACC-666).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func (m *memoryTeam) MembershipsAndInvitations(_ context.Context, userID string) ([]store.Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := []store.Member{}
	for _, r := range m.rows {
		if r.UserID == userID || r.UserID == "" {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

type answersOnTheBus struct {
	fails   error
	ids     []string
	answers []erasureAnswer
}

func (b *answersOnTheBus) PublishRaw(_ context.Context, subject, id string, body []byte) error {
	if b.fails != nil {
		return b.fails
	}
	var e struct {
		ID, Source, Type string
		Data             erasureAnswer
	}
	if err := json.Unmarshal(body, &e); err != nil || subject != store.ErasureAnsweredSubject || e.Type != "io.openova."+subject || e.ID != id || e.Source != "tenant" {
		return errors.New("not the envelope of an answer: " + string(body))
	}
	b.ids, b.answers = append(b.ids, id), append(b.answers, e.Data)
	return nil
}

const anErasure = "0b0e7c1e-7f7e-4a39-9a8a-0123456789ab"

func (f *teamFixture) erasures() (*ErasureRequestConsumer, *answersOnTheBus) {
	bus := &answersOnTheBus{}
	return &ErasureRequestConsumer{Store: f.team, Record: TeamRecord{URL: f.url, TokenFile: f.token}, Publisher: bus, Source: "tenant"}, bus
}

func erasureOf(userID, address string) *events.Event {
	data, _ := json.Marshal(map[string]string{"erasureId": anErasure, "userId": userID, "addressDigest": addressDigest(anErasure, address)})
	return &events.Event{ID: "e-1", Type: ErasureRequestedSubject, Data: data}
}

func (f *teamFixture) ids() string {
	var ids []string
	for _, r := range f.team.rows {
		ids = append(ids, r.ID)
	}
	return strings.Join(ids, " ")
}

func TestErasure_ThePersonLeavesEveryTeam(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows,
		store.Member{ID: "r-waits", TenantID: "org-b", Email: "Viewer@example.test", Role: "admin"},
		store.Member{ID: "r-other", TenantID: "org-b", Email: "other@example.test", Role: "member"},
		// Another account with the same address: it is not the person's.
		store.Member{ID: "r-namesake", TenantID: "org-b", UserID: "u-namesake", Email: "viewer@example.test", Role: "member"})
	f.people = []orgmembers.RecordPerson{{Email: "owner@example.test"}, {Email: "viewer@example.test", InvitedUntil: "2026-01-01"}, {Email: "other@example.test"}}
	c, bus := f.erasures()
	if err := c.handle(t.Context(), erasureOf("u-viewer", " VIEWER@example.test")); err != nil {
		t.Fatal(err)
	}
	if got := f.ids(); got != "r-owner r-admin r-other r-namesake" {
		t.Errorf("the rows %s are left", got)
	}
	f.wantSteps("record viewer@example.test", "delete r-viewer", "record viewer@example.test", "delete r-waits")
	if len(f.changes) != 2 || f.changes[0].Path != orgmembers.RecordRemove("acme") || f.changes[1].Path != orgmembers.RecordRemove("beta") {
		t.Errorf("the records were asked %+v", f.changes)
	}
	if len(bus.answers) != 1 || bus.answers[0].ErasureID != anErasure || bus.answers[0].Service != "organization" ||
		len(bus.answers[0].Removed) != 2 || bus.answers[0].Removed[0].Count != 2 || bus.answers[0].Removed[1].Count != 2 ||
		len(bus.answers[0].Kept) != 1 || bus.answers[0].Kept[0].What != keptHistory {
		t.Errorf("answers %+v", bus.answers)
	}
	// Again: nothing is left to do, and the bus knows the answer by its id.
	if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err != nil || len(bus.ids) != 2 || bus.ids[0] != bus.ids[1] {
		t.Errorf("again: %v, ids %v", err, bus.ids)
	}
	if last := bus.answers[1]; last.Removed == nil || len(last.Removed) != 0 || last.Kept == nil || len(last.Kept) != 0 {
		t.Errorf("the second answer is %+v, want two empty lists", last)
	}
}

func TestErasure_AnOwnerIsKeptAndSaid(t *testing.T) {
	f := newTeamFixture(t)
	c, bus := f.erasures()
	if err := c.handle(t.Context(), erasureOf("u-owner", "owner@example.test")); err != nil {
		t.Fatal(err)
	}
	f.wantSteps()
	if kept := bus.answers[0].Kept; len(kept) != 1 || kept[0].What != keptOwner || kept[0].Count != 1 || kept[0].Reason == "" {
		t.Errorf("kept %+v", kept)
	}
	// The record says that a person is an owner whom the rows call a viewer.
	f.people, f.answer, f.body = []orgmembers.RecordPerson{{Email: "viewer@example.test"}}, http.StatusConflict, `{"error":"is-owner"}`
	if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err != nil {
		t.Fatal(err)
	}
	if kept := bus.answers[1].Kept; len(kept) != 1 || kept[0].What != keptOwner || !f.has("viewer@example.test") {
		t.Errorf("kept %+v, rows %s", kept, f.ids())
	}
}

// What did not go is not answered: the request comes again and does the rest.
func TestErasure_AHalfDoneOneIsNotAnswered(t *testing.T) {
	for name, fail := range map[string]func(*teamFixture, *answersOnTheBus){
		"the record cannot be read":   func(f *teamFixture, _ *answersOnTheBus) { f.listing = http.StatusServiceUnavailable },
		"the record takes no removal": func(f *teamFixture, _ *answersOnTheBus) { f.answer = http.StatusServiceUnavailable },
		"the bus is away":             func(_ *teamFixture, b *answersOnTheBus) { b.fails = errors.New("away") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTeamFixture(t)
			f.people = []orgmembers.RecordPerson{{Email: "viewer@example.test"}}
			c, bus := f.erasures()
			fail(f, bus)
			if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err == nil || len(bus.answers) != 0 {
				t.Fatalf("err %v, answers %+v", err, bus.answers)
			}
			if name != "the bus is away" && !f.has("viewer@example.test") {
				t.Error("the row went before the entry of the record: the repeated request would not find it")
			}
			f.listing, f.answer, bus.fails = http.StatusOK, http.StatusAccepted, nil
			if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err != nil || len(bus.answers) != 1 || f.has("viewer@example.test") {
				t.Errorf("again: %v, answers %+v, rows %s", err, bus.answers, f.ids())
			}
		})
	}
}

func TestErasure_AnUnreadableRequestErasesNothing(t *testing.T) {
	f := newTeamFixture(t)
	f.team.rows = append(f.team.rows, open("r-new", "org-a"))
	c, bus := f.erasures()
	digest := addressDigest(anErasure, "new@example.test")
	for _, data := range []string{`{`, `{}`, `{"erasureId":"x","userId":"u-viewer","addressDigest":"` + digest + `"}`,
		`{"erasureId":"` + anErasure + `","userId":"","addressDigest":"` + digest + `"}`,
		`{"erasureId":"` + anErasure + `","userId":"u-viewer","addressDigest":""}`} {
		if err := c.handle(t.Context(), &events.Event{Data: []byte(data)}); err != nil {
			t.Errorf("%s comes again: %v", data, err)
		}
	}
	f.wantSteps()
	if len(bus.answers) != 0 {
		t.Errorf("answers %+v", bus.answers)
	}
}

func TestErasure_TheAddressIsInNoLogLine(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	f := newTeamFixture(t)
	f.people = []orgmembers.RecordPerson{{Email: "viewer@example.test"}}
	c, _ := f.erasures()
	f.answer, f.body = http.StatusBadRequest, `{"error":"bad","detail":"viewer@example.test is refused"}`
	if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err == nil {
		t.Error("a refused removal was answered")
	}
	f.answer = http.StatusAccepted
	if err := c.handle(t.Context(), erasureOf("u-viewer", "viewer@example.test")); err != nil {
		t.Error(err)
	}
	if got := log.String(); !strings.Contains(got, "not done") || strings.Contains(strings.ToLower(got), "example.test") {
		t.Errorf("the log:\n%s", got)
	}
}
