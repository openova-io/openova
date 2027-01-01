package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

const optional = "chargeback=chargeback.chargeback.svc.cluster.local, notification=notification.notification.svc.cluster.local."

// names answers as a cluster's DNS that knows exactly these names.
func names(known ...string) func(context.Context, string) ([]string, error) {
	return func(_ context.Context, host string) ([]string, error) {
		if slices.Contains(known, host) {
			return []string{"192.0.2.1"}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
}

func TestOptionalServices_OnlyACertainNoTakesAServiceOffTheList(t *testing.T) {
	const cluster, charge, notify = clusterHost + ".", "chargeback.chargeback.svc.cluster.local.", "notification.notification.svc.cluster.local."
	broken := func(_ context.Context, host string) ([]string, error) {
		if host == cluster {
			return []string{"192.0.2.1"}, nil
		}
		return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
	}
	for name, tc := range map[string]struct {
		lookup func(context.Context, string) ([]string, error)
		want   []string
	}{
		"both installed":          {names(cluster, charge, notify), nil},
		"none installed":          {names(cluster), []string{"chargeback", "notification"}},
		"one installed":           {names(cluster, charge), []string{"notification"}},
		"the DNS fails":           {broken, nil},
		"not the cluster's DNS":   {names(), nil},
		"any other kind of error": {func(context.Context, string) ([]string, error) { return nil, errors.New("away") }, nil},
	} {
		o, err := ParseOptionalServices(optional)
		if err != nil {
			t.Fatal(err)
		}
		o.lookup = tc.lookup
		if got := o.NotInstalled(context.Background()); !slices.Equal(got, tc.want) {
			t.Errorf("%s: not installed = %v, want %v", name, got, tc.want)
		}
	}
	if got := (OptionalServices{}).NotInstalled(context.Background()); got != nil {
		t.Errorf("without the setting %v would not be awaited", got)
	}
}

func TestParseOptionalServices_RefusesWhatItCannotMean(t *testing.T) {
	for _, bad := range []string{"chargeback", "chargeback=", "chargeback=.", "billing=billing.org-services", "chargebak=x"} {
		if _, err := ParseOptionalServices(bad); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

func TestErasure_TheRequestNamesNumbersNamesAndWhatIsInstalled(t *testing.T) {
	h, db, _ := pgWallet(t, 0)
	h.TenantURL = organizationService(t, 200, `{"organizations":[]}`)
	var err error
	if h.ErasureOptional, err = ParseOptionalServices(optional); err != nil {
		t.Fatal(err)
	}
	h.ErasureOptional.lookup = names(clusterHost+".", "notification.notification.svc.cluster.local.")
	var userID string
	if err := db.QueryRow(`SELECT user_id FROM customers`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.SetPurchaseRecordsKeepMonths(context.Background(), 12); err != nil {
		t.Fatal(err)
	}
	w := erasureCall(h, "sovereign-admin", http.MethodPost, "/billing/admin/erasures",
		`{"user_id":"`+userID+`","phones":["+15550100200"],"names":["Ann Smith"]}`)
	var rep store.ErasureReport
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("erase = %d %s (%v)", w.Code, w.Body, err)
	}
	var owing []string
	for _, line := range rep.Services {
		owing = append(owing, line.Service)
	}
	if !slices.Equal(owing, []string{"auth", "billing", "notification", "organization"}) {
		t.Errorf("awaited: %v; chargeback is not installed", owing)
	}
	var asked string
	if err := db.QueryRow(`SELECT payload::text FROM event_outbox WHERE subject = $1`, store.ErasureRequestedSubject).Scan(&asked); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked, store.ErasurePhoneDigest(rep.ID, "+15550100200")) || !strings.Contains(asked, store.ErasureNameDigest(rep.ID, "Ann Smith")) {
		t.Errorf("the request does not name the number and the name: %s", asked)
	}
	for _, body := range []string{`"phones":["0555"]`, `"names":["A"]`, `"names":"Ann Smith"`} {
		w := erasureCall(h, "sovereign-admin", http.MethodPost, "/billing/admin/erasures", `{"user_id":"`+userID+`",`+body+`}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", body, w.Code)
		}
	}
}
