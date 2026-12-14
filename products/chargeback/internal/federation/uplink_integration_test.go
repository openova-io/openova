package federation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/commercial/external"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The instance's clock in these tests: yesterday is 2026-09-21.
var upNow = time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)

func upDate(s string) time.Time {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return d
}

// parent is a parent instance's intake: it checks the path and the
// signature, reads the statement with the parent's Parse and answers what
// the test says.
type parent struct {
	mu       sync.Mutex
	secret   []byte
	child    string
	got      []Statement
	answer   func(Statement) (int, string)
	refusals int
}

func (p *parent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/root"+IntakePath(p.child) || !Verify(p.secret, body, r.Header.Get(SignatureHeader)) {
		p.refusals++
		http.Error(w, `{"error":"not signed for this path"}`, http.StatusUnauthorized)
		return
	}
	st, err := Parse(body, p.child, upNow)
	if err != nil {
		p.refusals++
		http.Error(w, `{"error":"bad statement"}`, http.StatusBadRequest)
		return
	}
	p.got = append(p.got, st)
	code, answer := http.StatusOK, `{"accepted":true}`
	if p.answer != nil {
		code, answer = p.answer(st)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, answer)
}

type upRig struct {
	st     *store.Store
	up     *Uplink
	parent *parent
	srv    *httptest.Server
	told   []string
}

// newRig is a child instance whose uplink pushes to a parent over https.
func newRig(t *testing.T) *upRig {
	t.Helper()
	st := testdb.Open(t)
	ctx := context.Background()
	keys, err := crypto.NewKeyringFromBytes([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := &parent{secret: []byte("the-link-secret"), child: id}
	srv := httptest.NewTLSServer(p)
	t.Cleanup(srv.Close)
	sealed, err := keys.Seal(p.secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetUplink(ctx, store.LinkModePush, srv.URL+"/root/", sealed); err != nil {
		t.Fatal(err)
	}
	rig := &upRig{st: st, parent: p, srv: srv}
	rig.up = &Uplink{Store: st, Keys: keys, Client: srv.Client(), Now: func() time.Time { return upNow },
		Notify: func(_ context.Context, day, detail string) { rig.told = append(rig.told, day+": "+detail) }}
	return rig
}

func (r *upRig) usage(t *testing.T, resource, quantity string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	slug := "up-" + strings.ToLower(resource)
	c, err := r.st.CreateCustomer(ctx, store.CustomerInput{Slug: slug, Name: "Uplink " + resource, AdminEmail: "admin@" + slug + ".example", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := r.st.UpsertSource(ctx, c.ID, "huawei-project", "me-east-215", "p-"+resource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: c.ID, SourceID: src.ID, ResourceID: resource, ResourceKind: "pod", SKU: store.SKUVCPU,
		Quantity: store.Decimal(quantity), Unit: "vcpu-hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-215"}}); err != nil {
		t.Fatal(err)
	}
}

func (r *upRig) days(t *testing.T) map[string]store.UplinkDay {
	t.Helper()
	days, err := r.st.ListUplinkDays(context.Background(), 400)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.UplinkDay{}
	for _, d := range days {
		out[d.Day] = d
	}
	return out
}

// due is the usage statements waiting in the outbox.
func (r *upRig) due(t *testing.T) []store.OutboxEntry {
	t.Helper()
	due, err := r.st.DueUplinkOutbox(context.Background(), time.Now().Add(time.Minute), 200)
	if err != nil {
		t.Fatal(err)
	}
	return due
}

func (r *upRig) deliver(e store.OutboxEntry) (string, error) {
	return r.up.DeliverDocument(context.Background(), external.Envelope{Type: e.DocType, IdempotencyKey: e.IdempotencyKey, Document: e.Document})
}

// While the uplink is off nothing is built, and a statement queued before
// it was turned off waits instead of being refused for good.
func TestIntegrationUplinkOffSendsNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.usage(t, "a", "2", upDate("2026-09-20").Add(time.Hour))
	if _, err := r.up.Queue(ctx, upDate("2026-09-20")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.SetUplink(ctx, store.LinkModeNone, r.srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.up.Queue(ctx, upDate("2026-09-20")); !errors.Is(err, ErrOff) {
		t.Fatalf("queue while off = %v; want ErrOff", err)
	}
	if n, err := r.up.Tick(ctx); err != nil || n != 0 {
		t.Fatalf("tick while off = %d %v; want nothing", n, err)
	}
	due := r.due(t)
	if len(due) != 1 {
		t.Fatalf("outbox holds %d statements; want the one queued before", len(due))
	}
	if _, err := r.deliver(due[0]); !errors.Is(err, ErrOff) || errors.Is(err, external.ErrPermanent) {
		t.Fatalf("deliver while off = %v; want ErrOff, retried later", err)
	}
	if len(r.parent.got) != 0 {
		t.Fatalf("the parent got %d statements while the uplink was off", len(r.parent.got))
	}
}

// The daily build queues each changed day of the lookback before today,
// yesterday even without usage, takes back usage that moved off a day sent
// before, and leaves a closed day alone.
func TestIntegrationUplinkTickBuildsTheChangedDays(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.usage(t, "a", "2", upDate("2026-09-20").Add(time.Hour))
	r.usage(t, "b", "1.5", upDate("2026-09-20").Add(2*time.Hour))
	r.usage(t, "old", "7", upNow.Truncate(24*time.Hour).Add(-Lookback-time.Hour))
	r.usage(t, "now", "3", upNow.Truncate(24*time.Hour).Add(time.Hour))
	r.usage(t, "edge", "1", upNow.Truncate(24*time.Hour).Add(-Lookback))
	if n, err := r.up.Tick(ctx); err != nil || n != 3 {
		t.Fatalf("first tick = %d %v; want 3 (the lookback's first day, 2026-09-20 and yesterday)", n, err)
	}
	days := r.days(t)
	if len(days) != 3 || days["2026-09-20"].Revision != 1 || days["2026-09-21"].Revision != 1 || days["2026-08-18"].Revision != 1 {
		t.Fatalf("days after the first tick = %+v", days)
	}
	byKey := map[string]Statement{}
	for _, e := range r.due(t) {
		var st Statement
		if err := json.Unmarshal(e.Document, &st); err != nil {
			t.Fatal(err)
		}
		byKey[e.IdempotencyKey] = st
	}
	if st := byKey["2026-09-20/1"]; len(st.Lines) != 1 || st.Lines[0] != (Line{SKU: store.SKUVCPU, Unit: "vcpu-hour", Quantity: "3.5"}) || st.Schema != Schema || st.InstanceID != r.parent.child {
		t.Fatalf("the statement of 2026-09-20 = %+v; want one line of 3.5 vcpu-hour", st)
	}
	if st, ok := byKey["2026-09-21/1"]; !ok || st.Lines == nil || len(st.Lines) != 0 {
		t.Fatalf("yesterday's statement = %+v (%v); want one with no lines", st, ok)
	}
	if n, err := r.up.Tick(ctx); err != nil || n != 0 {
		t.Fatalf("a tick with nothing changed = %d %v; want 0", n, err)
	}

	r.usage(t, "c", "0.5", upDate("2026-09-20").Add(3*time.Hour))
	if n, err := r.up.Tick(ctx); err != nil || n != 1 || r.days(t)["2026-09-20"].Revision != 2 {
		t.Fatalf("a tick after usage changed = %d %v, day %+v; want revision 2", n, err, r.days(t)["2026-09-20"])
	}
	if _, err := r.st.DB().ExecContext(ctx, `DELETE FROM usage_records WHERE window_start >= $1 AND window_start < $2`, upDate("2026-09-20"), upDate("2026-09-21")); err != nil {
		t.Fatal(err)
	}
	if n, err := r.up.Tick(ctx); err != nil || n != 1 || r.days(t)["2026-09-20"].Revision != 3 {
		t.Fatalf("a tick after the day's usage went = %d %v; want revision 3 taking it back", n, err)
	}
	if flipped, err := r.st.UplinkClosed(ctx, upDate("2026-09-20")); err != nil || !flipped {
		t.Fatal(flipped, err)
	}
	r.usage(t, "d", "9", upDate("2026-09-20").Add(4*time.Hour))
	if n, err := r.up.Tick(ctx); err != nil || n != 0 || r.days(t)["2026-09-20"].Revision != 3 {
		t.Fatalf("a tick over a closed day = %d %v; want it left alone", n, err)
	}
	if _, err := r.up.Queue(ctx, upDate("2026-09-20")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("queue of a closed day by hand = %v; want ErrConflict", err)
	}

	// A day that cannot be stated (a total below zero) fails only itself:
	// the valid day beside it is still queued.
	r.usage(t, "neg", "-4", upDate("2026-09-19").Add(time.Hour))
	r.usage(t, "e", "2", upDate("2026-09-18").Add(time.Hour))
	n, err := r.up.Tick(ctx)
	if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "day 2026-09-19") || n != 1 {
		t.Fatalf("a tick beside a day below zero = %d %v; want 1 queued and the error of 2026-09-19", n, err)
	}
	days = r.days(t)
	if _, held := days["2026-09-19"]; held || days["2026-09-18"].Revision != 1 {
		t.Fatalf("days after a tick beside a day below zero = %+v; want 2026-09-18 queued and 2026-09-19 not", days)
	}
}

// One row per answer of the parent: what the delivery returns, whether the
// outbox may retry it, and what the day holds after.
func TestIntegrationUplinkDeliveryFollowsTheParentsAnswer(t *testing.T) {
	cases := []struct {
		name       string
		answer     func(Statement) (int, string)
		down       bool
		ref        string
		permanent  bool
		superseded bool
		errHas     string
		accepted   bool
		closed     bool
		revision   int
		requeued   string
		told       int
	}{
		{name: "taken", ref: "2026-09-20/1", accepted: true, revision: 1},
		{name: "period closed", answer: func(Statement) (int, string) {
			return http.StatusConflict, `{"error":"September is invoiced","code":"period-closed","closedMonth":"2026-09"}`
		}, permanent: true, errHas: "September is invoiced", closed: true, revision: 1, told: 1},
		{name: "stale revision", answer: func(Statement) (int, string) {
			return http.StatusConflict, `{"error":"revision 4 is held","code":"stale-revision","current":4}`
		}, superseded: true, errHas: "holds revision 4", revision: 5, requeued: "2026-09-20/5"},
		{name: "another conflict", answer: func(Statement) (int, string) {
			return http.StatusConflict, `{"error":"the source is paused","code":"source-paused"}`
		}, errHas: "answered 409: the source is paused", revision: 1},
		{name: "server error", answer: func(Statement) (int, string) { return http.StatusBadGateway, "upstream gone" },
			errHas: "answered 502: upstream gone", revision: 1},
		{name: "no answer", down: true, errHas: "did not answer", revision: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			ctx := context.Background()
			r.parent.answer = tc.answer
			r.usage(t, "a", "2", upDate("2026-09-20").Add(time.Hour))
			if _, err := r.up.Queue(ctx, upDate("2026-09-20")); err != nil {
				t.Fatal(err)
			}
			due := r.due(t)
			if len(due) != 1 {
				t.Fatalf("queued %d statements; want 1", len(due))
			}
			if tc.down {
				r.srv.Close()
			}
			ref, err := r.deliver(due[0])
			if ref != tc.ref || (err == nil) != (tc.errHas == "") || (err != nil && !strings.Contains(err.Error(), tc.errHas)) {
				t.Fatalf("deliver = %q %v; want %q and an error holding %q", ref, err, tc.ref, tc.errHas)
			}
			if errors.Is(err, external.ErrPermanent) != tc.permanent || errors.Is(err, external.ErrSuperseded) != tc.superseded {
				t.Fatalf("deliver error %v: permanent %v, superseded %v; want %v, %v", err, errors.Is(err, external.ErrPermanent), errors.Is(err, external.ErrSuperseded), tc.permanent, tc.superseded)
			}
			if r.parent.refusals != 0 {
				t.Fatalf("the parent refused %d requests for their path, signature or form", r.parent.refusals)
			}
			d := r.days(t)["2026-09-20"]
			if (d.AcceptedAt != nil) != tc.accepted || d.Closed != tc.closed || d.Revision != tc.revision {
				t.Fatalf("the day after = %+v; want accepted %v, closed %v, revision %d", d, tc.accepted, tc.closed, tc.revision)
			}
			keys := []string{}
			for _, e := range r.due(t) {
				keys = append(keys, e.IdempotencyKey)
			}
			want := []string{"2026-09-20/1"}
			if tc.requeued != "" {
				want = append(want, tc.requeued)
			}
			if strings.Join(keys, ",") != strings.Join(want, ",") {
				t.Fatalf("outbox keys after = %v; want %v (the outbox itself closes or retries the one delivered)", keys, want)
			}
			if len(r.told) != tc.told {
				t.Fatalf("told %v; want %d notices", r.told, tc.told)
			}
			if tc.closed {
				if _, err := r.deliver(due[0]); !errors.Is(err, external.ErrPermanent) || len(r.told) != 1 {
					t.Fatalf("a second period-closed answer = %v, told %v; want permanent and no second notice", err, r.told)
				}
			}
		})
	}
}

// A document the uplink cannot send is refused for good before anything is
// posted; a document of another kind is not the uplink's.
func TestIntegrationUplinkRefusesDocumentsItCannotSend(t *testing.T) {
	r := newRig(t)
	for _, tc := range []struct {
		name, typ, doc string
		permanent      bool
	}{
		{"not json", store.OutboxUsageStatement, `{"day":`, true},
		{"future day", store.OutboxUsageStatement, `{"schema":"` + Schema + `","instanceId":"` + r.parent.child + `","day":"2026-09-23","revision":1,"lines":[]}`, true},
		{"no revision", store.OutboxUsageStatement, `{"schema":"` + Schema + `","instanceId":"` + r.parent.child + `","day":"2026-09-20","revision":0,"lines":[]}`, true},
		{"an invoice", "invoice", `{}`, false},
	} {
		_, err := r.up.DeliverDocument(context.Background(), external.Envelope{Type: tc.typ, Document: json.RawMessage(tc.doc)})
		if err == nil || errors.Is(err, external.ErrPermanent) != tc.permanent {
			t.Errorf("%s: deliver = %v; want an error, permanent %v", tc.name, err, tc.permanent)
		}
	}
	if len(r.parent.got)+r.parent.refusals != 0 {
		t.Fatalf("the parent was called for a document the uplink cannot send")
	}
}

func TestNextTickIsTheNextOneOClock(t *testing.T) {
	for _, tc := range []struct{ now, want string }{
		{"2026-09-22T00:00:00Z", "2026-09-22T01:00:00Z"},
		{"2026-09-22T00:59:59Z", "2026-09-22T01:00:00Z"},
		{"2026-09-22T01:00:00Z", "2026-09-23T01:00:00Z"},
		{"2026-09-22T23:30:00Z", "2026-09-23T01:00:00Z"},
		{"2026-09-22T03:30:00+04:00", "2026-09-22T01:00:00Z"},
	} {
		now, _ := time.Parse(time.RFC3339, tc.now)
		if got := nextTick(now).Format(time.RFC3339); got != tc.want {
			t.Errorf("nextTick(%s) = %s; want %s", tc.now, got, tc.want)
		}
	}
}
