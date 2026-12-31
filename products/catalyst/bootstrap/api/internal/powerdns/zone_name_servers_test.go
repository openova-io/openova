package powerdns_test

// zone_name_servers_test.go — SOV-330: the wipe reads the name servers of the
// parent's own zone of an Organization pool domain to give it back.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestZoneNameServersReadsTheEnabledNSSetAtTheApex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-API-Key") != "k" {
			t.Errorf("request %s with key %q", r.Method, r.Header.Get("X-API-Key"))
		}
		switch r.URL.Path {
		case "/api/v1/servers/localhost/zones/omani.homes.":
			_, _ = w.Write([]byte(`{"name":"omani.homes.","rrsets":[
				{"name":"omani.homes.","type":"NS","records":[{"content":"NS1.parent.test.","disabled":false},{"content":"ns9.parent.test.","disabled":true},{"content":"ns2.parent.test.","disabled":false}]},
				{"name":"acme.omani.homes.","type":"NS","records":[{"content":"ns1.child.test.","disabled":false}]},
				{"name":"omani.homes.","type":"A","records":[{"content":"192.0.2.1","disabled":false}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := newClient(srv, "k", "")
	got, err := c.ZoneNameServers(context.Background(), "omani.homes")
	if err != nil {
		t.Fatalf("ZoneNameServers: %v", err)
	}
	if want := []string{"ns1.parent.test", "ns2.parent.test"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("name servers %q, want %q", got, want)
	}
	if _, err := c.ZoneNameServers(context.Background(), "omani.rest."); err == nil {
		t.Fatal("a zone the server does not hold is no error")
	}
}

// TestTXTRecords: the answer holds the set of the asked name alone, also from a
// server that does not filter.
func TestTXTRecords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("rrset_name") != "a.example.org." || q.Get("rrset_type") != "TXT" {
			t.Errorf("query %v", q)
		}
		_, _ = w.Write([]byte(`{"name":"example.org.","rrsets":[
			{"name":"a.example.org.","type":"TXT","records":[{"content":"\"v=spf1 -all\"","disabled":false}]},
			{"name":"a.example.org.","type":"A","records":[{"content":"192.0.2.1","disabled":false}]},
			{"name":"b.example.org.","type":"TXT","records":[{"content":"\"x\"","disabled":false}]}]}`))
	}))
	defer srv.Close()
	got, err := newClient(srv, "k", "").TXTRecords(context.Background(), "example.org", "a.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != `"v=spf1 -all"` {
		t.Errorf("records %v", got)
	}
}
