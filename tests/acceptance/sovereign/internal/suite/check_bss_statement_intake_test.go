package suite

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// intakeNow is the clock of the check under test; its day is 2026-11-20.
var intakeNow = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

var lowerUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// intakeWorld is a chargeback engine that takes the statements of one child
// instance: it issues the link secret once, verifies every statement's
// signature with it, refuses a revision not above the one held unless it is
// the same body, and replaces the day's usage with the lines of a revision.
type intakeWorld struct {
	mu     sync.Mutex
	scopes string

	srcKind      string                          // the kind the source is answered with; "": as asked
	linkMode     string                          // the link mode the source is answered with; "": as asked
	noSecret     bool                            // the source is created without a link secret
	secretAgain  bool                            // asking again answers a new link secret
	otherAgain   bool                            // asking again answers another source
	intakeCode   int                             // the intake answers this status and no JSON; 0: its own
	answer       func(n int, body string) string // rewrites the answer of the n-th statement (from 1)
	anySigned    bool                            // a statement is taken whatever its signature
	anyRevision  bool                            // a revision not above the one held is taken
	staleCurrent int                             // the stale refusal names this revision as held; 0: the one held
	staleWrites  bool                            // a stale revision is refused yet its lines replace the day's
	now          time.Time                       // the clock of the check; zero: intakeNow
	noDuplicate  bool                            // the same body again is taken as a new revision
	merge        bool                            // a revision adds its lines to the day instead of replacing them
	drop         string                          // the intake does not write this SKU
	extra        bool                            // the intake writes a SKU that is no line of the statement
	quantity     map[string]string               // the intake writes these quantities instead
	key          string                          // the intake writes under this resource; "": instance:<id>
	keepsTaking  bool                            // a statement is taken after the customer is deleted
	deleteCode   int                             // DELETE answers this status; 0: 200
	stays        bool                            // the customer is still there after DELETE answered 200
	admins       string                          // OPERATOR_EMAILS of the engine; "": owner@sov.test,other@sov.test
	kubeErr      bool                            // kubectl answers the addresses and an error
	forwardErr   bool                            // the port forward fails
	interrupt    bool                            // the run is cancelled when the first statement arrives
	cancel       func()                          // cancels the run

	customer   string // the customer created; "" none
	instance   string // the child of the source; "" none
	secret     string // the link secret issued
	sources    int    // source requests
	held       int    // the revision held
	heldHash   [32]byte
	ledger     map[string]statementLine // by SKU
	intakes    int                      // statement requests
	emailed    int                      // statements that carried X-Forwarded-Email
	badBodies  []string
	deleted    int
	ended      int
	usageQuery string
}

func (w *intakeWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/api/v1/instances/") {
		w.intake(rw, r)
		return
	}
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/me":
		_, _ = fmt.Fprintf(rw, `{"email":"owner@sov.test","scopes":[%s]}`, w.scopes)
	case "POST /api/v1/customers":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !strings.HasPrefix(in["slug"], "bss-g12-") || in["name"] == "" || in["admin_email"] != in["slug"]+"@acceptance.invalid" {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.customer, w.ledger = "c1", map[string]statementLine{}
		rw.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(rw, `{"id":"c1","slug":%q}`, in["slug"])
	case "POST /api/v1/customers/c1/sources":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["kind"] != "bss-instance" || !lowerUUID.MatchString(in["project_id"]) || in["link_mode"] != "push" || in["region"] != "" {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.sources++
		kind, mode, id, status := in["kind"], in["link_mode"], "s1", http.StatusOK
		if w.srcKind != "" {
			kind = w.srcKind
		}
		if w.linkMode != "" {
			mode = w.linkMode
		}
		secret := ""
		if w.instance == "" {
			w.instance, status = in["project_id"], http.StatusCreated
			if !w.noSecret {
				w.secret = "link-secret-of-the-world"
				secret = w.secret
			}
		} else if w.secretAgain {
			secret = "a-second-secret"
		}
		if w.otherAgain && status == http.StatusOK {
			id = "s2"
		}
		rw.WriteHeader(status)
		_, _ = fmt.Fprintf(rw, `{"id":%q,"customer_id":"c1","kind":%q,"project_id":%q,"link_mode":%q,"link_secret":%q}`, id, kind, w.instance, mode, secret)
	case "GET /api/v1/customers/c1/usage":
		w.usageQuery = r.URL.RawQuery
		key := "instance:" + w.instance
		if w.key != "" {
			key = w.key
		}
		var rows []string
		for _, sku := range slices.Sorted(maps.Keys(w.ledger)) {
			l := w.ledger[sku]
			q, _ := new(big.Rat).SetString(l.Quantity)
			rows = append(rows, fmt.Sprintf(`{"key":%q,"sku":%q,"unit":%q,"quantity":%q,"resource_count":1}`, key, sku, l.Unit, q.FloatString(6)))
		}
		if len(w.usageQuery)%2 == 1 {
			slices.Reverse(rows) // the engine's order is its own; the check sorts
		}
		_, _ = fmt.Fprintf(rw, `{"group_by":"resource","rows":[%s]}`, strings.Join(rows, ","))
	case "DELETE /api/v1/customers/c1":
		w.deleted++
		if w.deleteCode != 0 {
			rw.WriteHeader(w.deleteCode)
			_, _ = io.WriteString(rw, `{"error":"boom"}`)
			return
		}
		if !w.stays {
			w.customer = ""
			if !w.keepsTaking {
				w.instance, w.ledger = "", nil
			}
		}
		_, _ = io.WriteString(rw, `{"deleted":true,"id":"c1","slug":"x"}`)
	case "GET /api/v1/customers/c1":
		if w.customer == "" {
			rw.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rw, `{"error":"not found"}`)
			return
		}
		_, _ = io.WriteString(rw, `{"id":"c1"}`)
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

func refuseStatement(rw http.ResponseWriter, status int, body string) {
	rw.WriteHeader(status)
	_, _ = io.WriteString(rw, body)
}

func (w *intakeWorld) intake(rw http.ResponseWriter, r *http.Request) {
	w.intakes++
	if r.Header.Get("X-Forwarded-Email") != "" {
		w.emailed++
	}
	if w.interrupt {
		w.cancel()
	}
	if w.intakeCode != 0 {
		refuseStatement(rw, w.intakeCode, "no such route")
		return
	}
	n := w.intakes
	body, _ := io.ReadAll(r.Body)
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/instances/"), "/usage-statements")
	if r.Method != http.MethodPost || id == "" || id != w.instance {
		refuseStatement(rw, http.StatusNotFound, `{"error":"no source takes statements from this instance","code":"unknown-instance"}`)
		return
	}
	m := hmac.New(sha256.New, []byte(w.secret))
	m.Write(body)
	if !w.anySigned && (w.secret == "" || !hmac.Equal([]byte(r.Header.Get("X-BSS-Signature")), []byte(fmt.Sprintf("sha256=%x", m.Sum(nil))))) {
		refuseStatement(rw, http.StatusUnauthorized, `{"error":"the signature does not verify","code":"bad-signature"}`)
		return
	}
	var st usageStatement
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil || st.Schema != statementSchema || st.InstanceID != id || st.Day != "2026-11-20" || st.Revision < 1 || r.Header.Get("Content-Type") != "application/json" {
		w.badBodies = append(w.badBodies, string(body))
		refuseStatement(rw, http.StatusUnprocessableEntity, `{"error":"invalid","code":"invalid-statement"}`)
		return
	}
	hash := sha256.Sum256(body)
	answer := func(s string) {
		if w.answer != nil {
			s = w.answer(n, s)
		}
		_, _ = io.WriteString(rw, s)
	}
	switch {
	case st.Revision == w.held && hash == w.heldHash && !w.noDuplicate:
		answer(fmt.Sprintf(`{"accepted":true,"duplicate":true,"lines":0,"replacedRevision":%d}`, w.held))
		return
	case st.Revision <= w.held && !w.anyRevision:
		if w.staleWrites {
			w.ledger = map[string]statementLine{}
			for _, l := range st.Lines {
				w.ledger[l.SKU] = l
			}
		}
		current := w.held
		if w.staleCurrent != 0 {
			current = w.staleCurrent
		}
		refuseStatement(rw, http.StatusConflict, fmt.Sprintf(`{"error":"revision %d is held","code":"stale-revision","current":%d}`, w.held, current))
		return
	}
	if !w.merge {
		w.ledger = map[string]statementLine{}
	}
	for _, l := range st.Lines {
		if l.SKU == w.drop {
			continue
		}
		if q, ok := w.quantity[l.SKU]; ok {
			l.Quantity = q
		}
		w.ledger[l.SKU] = l
	}
	if w.extra {
		w.ledger["bss-g12.other"] = statementLine{SKU: "bss-g12.other", Unit: "Hours", Quantity: "1"}
	}
	replaced := w.held
	w.held, w.heldHash = st.Revision, hash
	answer(fmt.Sprintf(`{"accepted":true,"lines":%d,"replacedRevision":%d}`, len(st.Lines), replaced))
}

func (w *intakeWorld) run(t *testing.T) (CheckResult, []*Step) {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if line := strings.Join(args, " "); strings.Contains(line, "get deploy chargeback") {
			if w.kubeErr {
				return []byte("owner@sov.test"), errors.New("kubectl: forbidden")
			}
			if w.admins != "" {
				return []byte(w.admins), nil
			}
			return []byte("owner@sov.test,other@sov.test"), nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	forward := func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		if ns != "chargeback" || svc != "chargeback" || port != 8080 {
			return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
		}
		if w.forwardErr {
			return "", nil, errors.New("no running pod")
		}
		return strings.TrimPrefix(eng.URL, "http://"), func() { w.ended++ }, nil
	}
	now := intakeNow
	if !w.now.IsZero() {
		now = w.now
	}
	c := statementIntakeCheck{kubectl: kubectl, forward: forward, http: http.DefaultClient, now: func() time.Time { return now }}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
	r.runChecks(ctx, &Manifest{Checks: []ManifestCheck{entry(statementIntakeID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestStatementIntakeCheck(t *testing.T) {
	first := func(f func(string) string) func(int, string) string {
		return func(n int, s string) string {
			if n == 1 {
				return f(s)
			}
			return s
		}
	}
	for _, c := range []struct {
		name    string
		w       *intakeWorld
		want    string // "" is PASS
		deletes int    // the DELETE requests the check must send
		intakes int    // the statements the check must send
	}{
		{"the statements are taken, refused and replaced as the rules say", &intakeWorld{}, "", 1, 6},
		// Half an hour past midnight the statements are still of the day before.
		{"the run starts just after midnight", &intakeWorld{now: time.Date(2026, 11, 21, 0, 30, 0, 0, time.UTC)}, "", 1, 6},
		{"the address is no sovereign-admin", &intakeWorld{scopes: `"customer:c1"`}, "scopes [customer:c1]; want sovereign", 0, 0},
		{"the engine names no sovereign-admin", &intakeWorld{admins: " "}, "OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin", 0, 0},
		{"kubectl fails", &intakeWorld{kubeErr: true}, "names no sovereign-admin (kubectl: forbidden)", 0, 0},
		{"the port forward fails", &intakeWorld{forwardErr: true}, "no running pod", 0, 0},
		{"the source is of another kind", &intakeWorld{srcKind: "file"}, `of kind "file"`, 1, 0},
		{"the source does not push", &intakeWorld{linkMode: "none"}, `with link mode "none"`, 1, 0},
		{"the source is issued no link secret", &intakeWorld{noSecret: true}, "without its link secret", 1, 0},
		// The secret is issued, so the delete also proves the child is no longer taken.
		{"asking again issues another secret", &intakeWorld{secretAgain: true}, "with a link secret true; want the source s1 and no secret", 1, 1},
		{"asking again answers another source", &intakeWorld{otherAgain: true}, `again answered the source "s2"`, 1, 1},
		{"the intake route is missing", &intakeWorld{intakeCode: http.StatusNotFound}, "answered 404: no such route", 1, 2},
		{"the first statement is not accepted", &intakeWorld{answer: first(func(s string) string {
			return strings.Replace(s, `"accepted":true`, `"accepted":false`, 1)
		})}, "accepted false duplicate false with 2 lines", 1, 2},
		{"the first statement answers another count of lines", &intakeWorld{answer: first(func(s string) string {
			return strings.Replace(s, `"lines":2`, `"lines":1`, 1)
		})}, "with 1 lines replacing revision 0", 1, 2},
		{"the first statement answers a replaced revision", &intakeWorld{answer: first(func(s string) string {
			return strings.Replace(s, `"replacedRevision":0`, `"replacedRevision":1`, 1)
		})}, "with 2 lines replacing revision 1", 1, 2},
		{"the intake answers no JSON", &intakeWorld{answer: first(func(string) string { return "taken" })}, "answered 200: taken", 1, 2},
		{"a line is not written", &intakeWorld{drop: "bss-g12.storage-gb-hours"}, "bss-g12.storage-gb-hours is missing", 1, 2},
		{"a SKU that is no line is written", &intakeWorld{extra: true}, "bss-g12.other 1.000000 Hours is no line of the statement", 1, 2},
		{"a quantity is another", &intakeWorld{quantity: map[string]string{"bss-g12.storage-gb-hours": "1234.4"}}, "bss-g12.storage-gb-hours is 1234.400000 GB-Hours; want 1234.5 GB-Hours", 1, 2},
		{"the usage is written under another resource", &intakeWorld{key: "s1"}, "s1|bss-g12.storage-gb-hours 1234.500000 GB-Hours is no line of the statement", 1, 2},
		{"the same statement again is written again", &intakeWorld{noDuplicate: true}, "the same statement again: the intake answered 409", 1, 3},
		{"the same statement again is no duplicate and is taken", &intakeWorld{noDuplicate: true, anyRevision: true}, "accepted true duplicate false with 2 lines", 1, 3},
		{"the same statement again writes nothing yet is no duplicate", &intakeWorld{answer: func(n int, s string) string {
			if n == 2 {
				return strings.Replace(s, `"duplicate":true`, `"duplicate":false`, 1)
			}
			return s
		}}, "accepted true duplicate false with 0 lines", 1, 3},
		{"a statement signed with another secret is taken", &intakeWorld{anySigned: true}, "signed with another secret: the intake answered 200", 1, 4},
		{"another statement under revision 1 is taken", &intakeWorld{anyRevision: true}, "another statement under revision 1: the intake answered 200", 1, 5},
		{"the refusal names another revision as held", &intakeWorld{staleCurrent: 2}, "the refusal names revision 2 as held; want 1", 1, 5},
		{"a refused statement still writes its lines", &intakeWorld{staleWrites: true}, "the refused statements changed the usage from", 1, 5},
		{"revision 2 adds to the day instead of replacing it", &intakeWorld{merge: true}, "bss-g12.storage-gb-hours 1234.500000 GB-Hours is no line of the statement", 1, 6},
		{"revision 2 answers another replaced revision", &intakeWorld{answer: func(n int, s string) string {
			if n == 5 {
				return strings.Replace(s, `"replacedRevision":1`, `"replacedRevision":0`, 1)
			}
			return s
		}}, "with 1 lines replacing revision 0 (", 1, 6},
		{"the delete fails", &intakeWorld{deleteCode: http.StatusConflict}, "DELETE /api/v1/customers/c1 answered 409", 1, 5},
		{"the customer stays after the delete", &intakeWorld{stays: true}, "after the delete: <nil>; want 404", 1, 5},
		{"a statement is taken after the delete", &intakeWorld{keepsTaking: true}, "a statement after the delete: the intake answered 200 accepted true", 1, 6},
		// The customer is deleted also when the run is cancelled, and the
		// statement after the delete still goes out.
		{"the run is interrupted at the first statement", &intakeWorld{interrupt: true}, "context canceled", 1, 2},
	} {
		if c.w.scopes == "" {
			c.w.scopes = `"sovereign"`
		}
		got, steps := c.w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if c.w.deleted != c.deletes || c.w.intakes != c.intakes {
			t.Errorf("%s: %d deletes and %d statements; want %d and %d", c.name, c.w.deleted, c.w.intakes, c.deletes, c.intakes)
		}
		if c.w.emailed != 0 {
			t.Errorf("%s: %d statements carried X-Forwarded-Email; a child instance has no address", c.name, c.w.emailed)
		}
		if len(c.w.badBodies) > 0 {
			t.Errorf("%s: statements the intake cannot read: %v", c.name, c.w.badBodies)
		}
		if c.deletes > 0 && !slices.ContainsFunc(steps, func(s *Step) bool { return s.ID == statementIntakeID+".6" }) {
			t.Errorf("%s: no step %s.6 records the delete", c.name, statementIntakeID)
		}
		if forwarded := c.w.admins == "" && !c.w.kubeErr && !c.w.forwardErr; forwarded && c.w.ended != 1 {
			t.Errorf("%s: the port forward was ended %d times; want once", c.name, c.w.ended)
		}
		if c.want == "" && c.w.usageQuery != "from=2026-11-20T00%3A00%3A00Z&group_by=resource&to=2026-11-21T00%3A00%3A00Z" {
			t.Errorf("%s: the usage was read with %q; want the day by resource", c.name, c.w.usageQuery)
		}
	}
}

// TestStatementSignature holds the signature to HMAC-SHA256, test case 2 of
// RFC 4231, behind sha256= in hex.
func TestStatementSignature(t *testing.T) {
	const want = "sha256=5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
	if got := signStatement([]byte("Jefe"), []byte("what do ya want for nothing?")); got != want {
		t.Fatalf("signStatement = %s; want %s", got, want)
	}
}

// TestStatementIntakeInstanceID holds the child's id to a random UUID of
// version 4 in lower case, the only form a source of kind bss-instance names.
func TestStatementIntakeInstanceID(t *testing.T) {
	a, errA := newInstanceID()
	b, errB := newInstanceID()
	if errA != nil || errB != nil || !lowerUUID.MatchString(a) || !lowerUUID.MatchString(b) || a == b {
		t.Fatalf("newInstanceID = %q (%v), %q (%v); want two different UUIDs of version 4 in lower case", a, errA, b, errB)
	}
}

// TestStatementIntakeDay holds the day of the statements to the child's UTC
// day an hour back: just after midnight it is still the day before.
func TestStatementIntakeDay(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{intakeNow, "2026-11-20"},
		{time.Date(2026, 11, 21, 0, 30, 0, 0, time.UTC), "2026-11-20"},
		{time.Date(2026, 11, 21, 0, 59, 59, 0, time.UTC), "2026-11-20"},
		{time.Date(2026, 11, 21, 1, 0, 0, 0, time.UTC), "2026-11-21"},
		{time.Date(2026, 11, 21, 3, 0, 0, 0, time.FixedZone("UTC+4", 4*3600)), "2026-11-20"},
	} {
		body, err := statementBody("x", statementDay(c.now), 1, nil)
		var st usageStatement
		if err == nil {
			err = json.Unmarshal(body, &st)
		}
		if err != nil || st.Day != c.want {
			t.Errorf("at %s the statement is of %q (%v); want %s", c.now, st.Day, err, c.want)
		}
	}
}

// TestStatementIntakeCheckNeedsARegion holds that a run without a region is an
// error, never a pass.
func TestStatementIntakeCheckNeedsARegion(t *testing.T) {
	err := statementIntakeCheck{}.Run(context.Background(), &CheckContext{}, nil)
	if err == nil || err.Error() != "the run has no region" {
		t.Fatalf("Run without a region answered %v; want the error the run has no region", err)
	}
}
