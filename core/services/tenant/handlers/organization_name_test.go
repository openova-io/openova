package handlers

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// answerAsEmptyDatabase answers the driver's commands on conn until it closes:
// a count finds nothing, everything else is acknowledged. Messages are OP_MSG
// (a 16-byte header, 4 bytes of flags, a zero byte, then the command), the only
// form a load-balanced client sends.
func answerAsEmptyDatabase(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for {
		var header [16]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return
		}
		message := make([]byte, binary.LittleEndian.Uint32(header[0:4])-16)
		if _, err := io.ReadFull(conn, message); err != nil {
			return
		}
		raw, err := bson.Marshal(bson.D{
			{Key: "ok", Value: 1}, {Key: "n", Value: 1},
			{Key: "cursor", Value: bson.D{
				{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.tenants"}, {Key: "firstBatch", Value: bson.A{}},
			}},
			{Key: "isWritablePrimary", Value: true}, {Key: "maxWireVersion", Value: 21},
			{Key: "maxBsonObjectSize", Value: 16777216}, {Key: "maxMessageSizeBytes", Value: 48000000},
			{Key: "maxWriteBatchSize", Value: 100000}, {Key: "logicalSessionTimeoutMinutes", Value: 30},
			{Key: "serviceId", Value: bson.NewObjectID()},
		})
		if err != nil {
			return
		}
		reply := make([]byte, 21, 21+len(raw))
		binary.LittleEndian.PutUint32(reply[0:4], 21+binary.LittleEndian.Uint32(raw)) // a document begins with its length
		copy(reply[8:12], header[4:8])                                                // responseTo = the request's id
		binary.LittleEndian.PutUint32(reply[12:16], 2013)
		if _, err := conn.Write(append(reply, raw...)); err != nil {
			return
		}
	}
}

// emptyStore is the real store over a database that holds nothing; inserts
// counts the insert commands it was sent.
func emptyStore(t *testing.T) (s *store.Store, inserts *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answerAsEmptyDatabase(conn)
		}
	}()
	inserts = &atomic.Int32{}
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + listener.Addr().String() + "/?loadBalanced=true").
		SetTimeout(10 * time.Second).
		SetMonitor(&event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
			if e.CommandName == "insert" {
				inserts.Add(1)
			}
		}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return store.New(client, "tenants"), inserts
}

// TestCreateOrg_ANameAnotherOrganizationHoldsIsRefused — the tenant service's
// own table knows no Organization of this name in any case here. An
// Organization that holds it 409 with the words the storefront reads; a
// question without a clear answer 503; both write nothing. A free name is
// created. The question carries the caller's Authorization.
func TestCreateOrg_ANameAnotherOrganizationHoldsIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		status       int
		answer       string
		want         int
		message      string
		wantInserted bool
	}{
		"held":                        {200, `{"slug":"acme","taken":true}`, http.StatusConflict, "slug is already taken", false},
		"free":                        {200, `{"slug":"acme","taken":false}`, http.StatusCreated, "", true},
		"provisioning cannot tell":    {503, `{"error":"the Organizations cannot be read"}`, http.StatusServiceUnavailable, "cannot be checked", false},
		"provisioning is older":       {404, `404 page not found`, http.StatusServiceUnavailable, "cannot be checked", false},
		"an answer without the field": {200, `{}`, http.StatusServiceUnavailable, "cannot be checked", false},
	} {
		t.Run(name, func(t *testing.T) {
			var asked, authorization string
			provisioning := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked, authorization = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.answer)
			}))
			defer provisioning.Close()
			rec, inserts := createAcme(t, provisioning.URL)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.message) {
				t.Errorf("answer %d %s; want %d with %q", rec.Code, rec.Body, c.want, c.message)
			}
			if inserted := inserts > 0; inserted != c.wantInserted {
				t.Errorf("%d inserts; want any: %v", inserts, c.wantInserted)
			}
			if asked != "GET /provisioning/organization-names/acme" || authorization != "Bearer the-caller" {
				t.Errorf("asked %q as %q", asked, authorization)
			}
		})
	}
	for name, url := range map[string]string{"unreachable": "http://127.0.0.1:1", "not configured": ""} {
		t.Run(name, func(t *testing.T) {
			if rec, inserts := createAcme(t, url); rec.Code != http.StatusServiceUnavailable || inserts != 0 {
				t.Errorf("answer %d %s, %d inserts; want 503 and none", rec.Code, rec.Body, inserts)
			}
		})
	}
}

// createAcme orders the Organization acme and returns the answer and the
// number of inserts.
func createAcme(t *testing.T, provisioningURL string) (*httptest.ResponseRecorder, int32) {
	t.Helper()
	s, inserts := emptyStore(t)
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(`{"slug":"acme","name":"Acme","defer_launch":true}`))
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1"}))
	req.Header.Set("Authorization", "Bearer the-caller")
	rec := httptest.NewRecorder()
	(&Handler{Pool: testPool, Store: s, ProvisioningURL: provisioningURL}).CreateOrg(rec, req)
	return rec, inserts.Load()
}

// POST /organizations answers a name the platform cannot store with 400 and the
// sentence of the shared check, before the store is asked.
func TestCreateOrg_RefusesANameItCannotStore(t *testing.T) {
	for body, want := range map[string]string{
		`{"slug":"acme-co","name":"Acme $(x)"}`: orgname.Refusal("$("),
		`{"slug":"acme-co","name":"Acme ${x}"}`: orgname.Refusal("${"),
		`{"slug":"acme-co","name":"Acme\nBau"}`: orgname.OneLine,
	} {
		rec := createOrgAs(t, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", body, rec.Code)
		}
		if got := decode(t, rec); got["error"] != want {
			t.Fatalf("%s: body = %v, want the sentence %q", body, got, want)
		}
	}
}

// The owner's address of the sign-in is checked the same way, before the store.
func TestCreateOrg_RefusesAnOwnerAddressThatIsNone(t *testing.T) {
	for _, email := range []string{"o@@acme.example", "owner", "o@acme.example\nx"} {
		req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(`{"slug":"acme-co","name":"Acme"}`))
		req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1", "email": email}))
		rec := httptest.NewRecorder()
		(&Handler{}).CreateOrg(rec, req)
		if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != orgname.NotAnAddress {
			t.Fatalf("%q: answer = %d %s, want 400 with the sentence", email, rec.Code, rec.Body.String())
		}
	}
}

// PUT /organizations/{id} answers such a new name the same way and applies no
// field of the body.
func TestUpdateOrganization_RefusesANewNameItCannotStore(t *testing.T) {
	s := &oneTenantStore{t: store.Tenant{ID: "t-1", Slug: "acme", Name: "Old", Industry: "retail"}}
	before := s.t
	rec := httptest.NewRecorder()
	updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: ptr("New $(x)"), Industry: ptr("health")}, nil)
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != orgname.Refusal("$(") {
		t.Fatalf("answer = %d %s, want 400 with the sentence", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(s.t, before) {
		t.Fatalf("the record changed on a refusal: %+v", s.t)
	}
}

// An Organization keeps the name it already has: a form that sends it back
// unchanged saves its other fields.
func TestUpdateOrganization_AnUnchangedNameIsNotJudged(t *testing.T) {
	s := &oneTenantStore{t: store.Tenant{ID: "t-1", Slug: "acme", Name: "Old $(x)", Industry: "retail"}}
	rec := httptest.NewRecorder()
	updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: ptr("Old $(x)"), Industry: ptr("health")}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body.String())
	}
	if s.t.Name != "Old $(x)" || s.t.Industry != "health" {
		t.Fatalf("record = %+v, want the old name and the new industry", s.t)
	}
}
