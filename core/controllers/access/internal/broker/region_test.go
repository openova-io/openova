package broker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

const ownHost, otherHost = "guacamole-region-a.t1.omani.works", "guacamole-region-b.t1.omani.works"

func regional(g *rig) {
	g.b.Regions = kinds.Regions{Self: "region-a", Hosts: map[string]string{"region-a": ownHost, "region-b": otherHost}}
}

// TestOpen_TheTargetsRegion: a target another region's cluster runs is opened
// by that region's broker. Here the open is refused with that broker's connect
// page, and nothing is sent or created (ACC-250).
func TestOpen_TheTargetsRegion(t *testing.T) {
	in := func(region string) *accessv1.AccessTarget { tg := target(true); tg.Spec.Region = region; return tg }
	withGrant, glass := `{"namespace":"acme","grant":"g"}`, `{"namespace":"acme","target":"shell","breakGlassReason":"the database is down"}`
	rows := []struct {
		name, region, body, groups, origin string
		status                             int
		code, location                     string
	}{
		{"every region's target", "", withGrant, "", origin, 201, "", ""},
		{"this region's target", "region-a", withGrant, "", origin, 201, "", ""},
		{"this region's target, from this region's host", "region-a", withGrant, "", "https://" + ownHost, 201, "", ""},
		{"from another region's host", "region-a", withGrant, "", "https://" + otherHost, 403, "origin-not-allowed", ""},
		{"another region's target", "region-b", withGrant, "", origin, 421, "other-region", "https://" + otherHost + "/connect?grant=g&namespace=acme"},
		{"another region's target, break-glass", "region-b", glass, admins, origin, 421, "other-region", "https://" + otherHost + "/connect?breakGlass=1&namespace=acme&target=shell"},
		{"a region whose broker is unknown", "region-c", withGrant, "", origin, 421, "other-region", ""},
	}
	for _, row := range rows {
		g := newRig(t, in(row.region), grant("g", jane, accessv1.PhaseActive))
		regional(g)
		hr, _ := http.NewRequest(http.MethodPost, g.srv.URL+"/api/v1/sessions", strings.NewReader(row.body))
		hr.Header = http.Header{"Authorization": {"Bearer " + g.mint(jane, row.groups, "")}, "Origin": {row.origin}, HeaderNotice: {"true"}}
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		var e struct{ Error, Message, Location string }
		_ = json.NewDecoder(resp.Body).Decode(&e)
		_ = resp.Body.Close()
		if resp.StatusCode != row.status || e.Error != row.code || e.Location != row.location || resp.Header.Get("Location") != row.location {
			t.Errorf("%s: %d %q %q %q, want %d %q %q", row.name, resp.StatusCode, e.Error, e.Location, resp.Header.Get("Location"), row.status, row.code, row.location)
		}
		if row.status == 421 && !strings.Contains(e.Message, "is in the region "+row.region) {
			t.Errorf("%s: the sentence %q names not the region %s", row.name, e.Message, row.region)
		}
		// Without an address to send the person to, the sentence says so.
		if unknown := strings.HasSuffix(e.Message, "; no address of that broker is known here"); row.status == 421 && unknown != (row.location == "") {
			t.Errorf("%s: the sentence %q says that no address is known: %v, want %v", row.name, e.Message, unknown, row.location == "")
		}
		if created := slices.Contains(g.log, "create"); created != (row.status == 201) || row.status != 201 && len(g.log) != 0 {
			t.Errorf("%s: a session was created: %v; sent and created: %v", row.name, created, g.log)
		}
	}
}

// TestPage_OtherRegion: the page in a headless browser, on a target of another
// region. The broker's 421 sends the page to the connect page of that region's
// broker, in its place in the history (ACC-250); a 421 whose address is not
// such a page, or an answer that is not other-region, is shown as a refusal
// and followed nowhere.
func TestPage_OtherRegion(t *testing.T) {
	asked := make(chan string, 8)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case asked <- r.URL.RequestURI():
		default:
		}
		_, _ = w.Write([]byte(`<p id="state">the other region</p>`))
	}))
	t.Cleanup(other.Close)
	tg := target(true)
	tg.Spec.Region = "region-b"
	g := newRig(t, tg, grant("g", jane, accessv1.PhaseActive))
	g.b.Regions = kinds.Regions{Self: "region-a", Hosts: map[string]string{"region-b": strings.TrimPrefix(other.URL, "https://")}}
	var answer atomic.Value // a 421 the stand-in gate gives in place of the broker's
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a, _ := answer.Load().(string); a != "" && r.URL.Path == "/api/v1/sessions" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = w.Write([]byte(a))
			return
		}
		r.Header.Set("Authorization", "Bearer "+g.mint(jane, "", ""))
		g.b.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	g.b.Origin = gate.URL
	p := browser(t, gate.URL+"/connect?namespace=acme&grant=g")
	p.call(t, "Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}) // the other region's broker is a test server of TLS
	p.state(t, "not connected")
	entries := p.eval(t, `history.length`)
	p.eval(t, `document.getElementById('accept').click()`)
	p.state(t, "the other region")
	select {
	case got := <-asked:
		if got != "/connect?grant=g&namespace=acme" {
			t.Fatalf("the other region's broker was asked %q, want /connect?grant=g&namespace=acme", got)
		}
	case <-time.After(time.Second):
		t.Fatal("the other region's broker was not asked")
	}
	if got := p.eval(t, `[location.href, history.length]`); got != other.URL+"/connect?grant=g&namespace=acme,"+entries {
		t.Fatalf("the page and the length of its history: %q, want %s/connect?grant=g&namespace=acme,%s", got, other.URL, entries)
	}
	g.mu.Lock()
	sent := g.log
	g.mu.Unlock()
	if len(sent) != 0 {
		t.Fatalf("this region sent or created: %v", sent)
	}
	for _, a := range []string{
		`{"error":"other-region","message":"m1","location":"http://h.invalid/connect?grant=g"}`,
		`{"error":"other-region","message":"m2","location":"https://h.invalid/elsewhere/connect?grant=g"}`,
		`{"error":"other-region","message":"m3","location":"x https://h.invalid/connect?grant=g"}`,
		`{"error":"other-region","message":"m4","location":"https://h.invalid/connect"}`,
		`{"error":"not-other-region","message":"m5","location":"https://h.invalid/connect?grant=g"}`,
	} {
		answer.Store(a)
		p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/connect?namespace=acme&grant=g"})
		p.state(t, "not connected")
		entries := p.eval(t, `history.length`)
		p.eval(t, `document.getElementById('accept').click()`)
		var m struct{ Message string }
		_ = json.Unmarshal([]byte(a), &m)
		p.state(t, "refused: "+m.Message)
		if got := p.eval(t, `[location.href, history.length]`); got != gate.URL+"/connect?namespace=acme&grant=g,"+entries {
			t.Fatalf("%s: the page moved: %q", a, got)
		}
	}
}

// TestTokens_RegionAudience: a token of this region's own gate verifies only
// when the broker is told that gate's client.
func TestTokens_RegionAudience(t *testing.T) {
	for _, aud := range []string{"", gateAud + "-region-b", gateAud + "-region-a"} {
		g := newRig(t, target(true), grant("g", jane, accessv1.PhaseActive))
		g.b.Tokens.RegionAudience = aud
		want := map[bool]int{true: 200, false: 401}[aud == gateAud+"-region-a"]
		if status, _, _ := g.do(t, req{method: http.MethodGet, path: "/connect", who: jane, bad: "the region's audience"}); status != want {
			t.Errorf("the region's audience %q: %d, want %d", aud, status, want)
		}
		if status, _, _ := g.do(t, req{method: http.MethodGet, path: "/connect", who: jane}); status != 200 {
			t.Errorf("the gate's audience beside %q: %d, want 200", aud, status)
		}
	}
}
