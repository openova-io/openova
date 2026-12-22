// keycloak_realm_profile_test.go — LiveKeycloak.ApplyRealmProfile against an
// in-process Keycloak Admin API of one realm that keeps the state the step
// reads and writes: the realm's client profiles and client policies, its
// authentication flows with their executions, and the flow bound as its
// browser flow. Each test asserts the realm's state and the exact writes.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// simExec is one execution of a flow: an authenticator, or a sub-flow.
type simExec struct {
	id, provider, subFlow, requirement string

	configID, configAlias string
	config                map[string]any
}

type simFlow struct {
	id, alias         string
	topLevel, builtIn bool
	execs             []*simExec
}

// simRealmKC is the Admin API of the realm acme, with the token endpoint of
// the realm sovereign. Like Keycloak it adds a step DISABLED, refuses a
// policy naming a profile the realm does not know, refuses to delete the
// flow the realm is bound to and deletes a flow with its sub-flows.
type simRealmKC struct {
	t *testing.T

	mu       sync.Mutex
	profiles []any
	policies []any
	scopes   []map[string]any
	flows    map[string]*simFlow // by alias
	browser  string
	nextID   int
	requests int
	writes   []string
	refuse   string   // "METHOD rest" answered 403
	drop     string   // an authenticator whose added step is answered 201 and not kept
	ignore   string   // an authenticator whose requirement update is answered 204 and not kept
	failAt   int      // the Admin request of that number (counted in admin) answered 500 and not applied
	admin    int      // Admin requests answered since the count was last set to 0
	seen     []string // those requests, "METHOD rest", the realm itself as "realm"
}

// globalClientProfiles are the client profiles Keycloak ships with.
var globalClientProfiles = []string{"fapi-1-baseline", "fapi-1-advanced", "fapi-ciba", "fapi-2-security-profile"}

func newSimRealmKC(t *testing.T) *simRealmKC {
	// The scope Keycloak gives every realm: the profile leaves it as it is.
	basic := map[string]any{"id": "scope-basic", "name": "basic", "protocol": "openid-connect"}
	s := &simRealmKC{t: t, profiles: []any{}, policies: []any{}, scopes: []map[string]any{basic}, flows: map[string]*simFlow{}, browser: "browser"}
	s.addFlow("browser", true, true)
	s.flows["browser"].execs = []*simExec{{id: "builtin-cookie", provider: "auth-cookie", requirement: "ALTERNATIVE"}}
	return s
}

func (s *simRealmKC) addFlow(alias string, topLevel, builtIn bool) *simFlow {
	s.nextID++
	f := &simFlow{id: fmt.Sprintf("flow-%d", s.nextID), alias: alias, topLevel: topLevel, builtIn: builtIn}
	s.flows[alias] = f
	return f
}

func (s *simRealmKC) start() *LiveKeycloak {
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	s.t.Cleanup(srv.Close)
	return NewLiveKeycloak(srv.URL, "sovereign", "org-controller", "secret")
}

func (s *simRealmKC) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if r.Method == http.MethodPost && r.URL.Path == "/realms/sovereign/protocol/openid-connect/token" {
		_, _ = w.Write([]byte(`{"access_token":"t"}`))
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/admin/realms/acme")
	if !ok || r.Header.Get("Authorization") != "Bearer t" {
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.admin++
	if rest == "" {
		s.seen = append(s.seen, r.Method+" realm")
	} else {
		s.seen = append(s.seen, r.Method+" "+rest)
	}
	if s.failAt == s.admin {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"unknown_error"}`))
		return
	}
	if s.refuse == r.Method+" "+rest {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"HTTP 403 Forbidden"}`))
		return
	}
	var in map[string]any
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &in); err != nil {
			s.t.Errorf("%s %s: the body is no JSON object: %s", r.Method, rest, body)
		}
	}
	code := s.route(r.Method, rest, in, w)
	if r.Method != http.MethodGet && code < 300 {
		s.writes = append(s.writes, s.describe(r.Method, rest, in))
	}
	if code != http.StatusOK {
		w.WriteHeader(code)
	}
}

// describe names a write the way the tests expect it: a realm write by the
// flow it binds, a delete by the alias of the flow it deletes.
func (s *simRealmKC) describe(method, rest string, in map[string]any) string {
	if rest == "" {
		return fmt.Sprintf("PUT realm browserFlow=%v", in["browserFlow"])
	}
	if method == http.MethodDelete {
		return "DELETE " + rest
	}
	return method + " " + rest
}

func (s *simRealmKC) route(method, rest string, in map[string]any, w http.ResponseWriter) int {
	const flowsPrefix = "/authentication/flows/"
	switch {
	case rest == "" && method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"realm": "acme", "enabled": true, "browserFlow": s.browser})
	case rest == "" && method == http.MethodPut:
		alias, _ := in["browserFlow"].(string)
		if f := s.flows[alias]; f == nil || !f.topLevel {
			return http.StatusBadRequest
		}
		s.browser = alias
		return http.StatusNoContent
	case rest == "/client-policies/profiles" && method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"profiles": s.profiles})
	case rest == "/client-policies/profiles" && method == http.MethodPut:
		s.profiles, _ = in["profiles"].([]any)
		return http.StatusNoContent
	case rest == "/client-policies/policies" && method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"policies": s.policies})
	case rest == "/client-policies/policies" && method == http.MethodPut:
		policies, _ := in["policies"].([]any)
		for _, p := range policies {
			for _, name := range p.(map[string]any)["profiles"].([]any) {
				if !slices.Contains(globalClientProfiles, name.(string)) && !s.hasProfile(name.(string)) {
					return http.StatusBadRequest
				}
			}
		}
		s.policies = policies
		return http.StatusNoContent
	case rest == "/client-scopes" && method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(s.scopes)
	case rest == "/client-scopes" && method == http.MethodPost:
		s.nextID++
		in["id"] = fmt.Sprintf("scope-%d", s.nextID)
		s.scopes = append(s.scopes, in)
		return http.StatusCreated
	case strings.HasPrefix(rest, "/client-scopes/") && method == http.MethodPut:
		for i, c := range s.scopes {
			if rest == "/client-scopes/"+c["id"].(string) {
				s.scopes[i] = in
				return http.StatusNoContent
			}
		}
		return http.StatusNotFound
	case rest == "/authentication/flows" && method == http.MethodGet:
		list := []map[string]any{}
		for _, f := range s.flows {
			if f.topLevel {
				list = append(list, map[string]any{"id": f.id, "alias": f.alias, "topLevel": true, "builtIn": f.builtIn})
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case rest == "/authentication/flows" && method == http.MethodPost:
		alias, _ := in["alias"].(string)
		if s.flows[alias] != nil || in["topLevel"] != true || in["providerId"] != "basic-flow" {
			return http.StatusConflict
		}
		s.addFlow(alias, true, false)
		return http.StatusCreated
	case strings.HasPrefix(rest, "/authentication/config/"), strings.HasPrefix(rest, "/authentication/executions/"):
		return s.routeConfig(method, strings.Split(strings.TrimPrefix(rest, "/authentication/"), "/"), in, w)
	case strings.HasPrefix(rest, flowsPrefix):
		return s.routeFlow(method, strings.Split(strings.TrimPrefix(rest, flowsPrefix), "/"), in, w)
	default:
		s.t.Errorf("unexpected request %s %s", method, rest)
		return http.StatusNotFound
	}
	return http.StatusOK
}

// routeConfig serves the configuration of an execution: created on the
// execution, then read and replaced by the id Keycloak gave it.
func (s *simRealmKC) routeConfig(method string, parts []string, in map[string]any, w http.ResponseWriter) int {
	for _, f := range s.flows {
		for _, e := range f.execs {
			config, _ := in["config"].(map[string]any)
			alias, _ := in["alias"].(string)
			switch {
			case parts[0] == "executions" && len(parts) == 3 && parts[2] == "config" && method == http.MethodPost && e.id == parts[1]:
				s.nextID++
				e.configID, e.configAlias, e.config = fmt.Sprintf("config-%d", s.nextID), alias, config
				return http.StatusCreated
			case parts[0] == "config" && e.configID != "" && e.configID == parts[1] && method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": e.configID, "alias": e.configAlias, "config": e.config})
				return http.StatusOK
			case parts[0] == "config" && e.configID != "" && e.configID == parts[1] && method == http.MethodPut:
				e.configAlias, e.config = alias, config
				return http.StatusNoContent
			}
		}
	}
	s.t.Errorf("unexpected configuration request %s %v", method, parts)
	return http.StatusNotFound
}

func (s *simRealmKC) routeFlow(method string, parts []string, in map[string]any, w http.ResponseWriter) int {
	switch {
	case len(parts) == 1 && method == http.MethodDelete:
		for _, f := range s.flows {
			if f.id != parts[0] {
				continue
			}
			if f.builtIn || f.alias == s.browser {
				return http.StatusConflict
			}
			s.deleteFlow(f)
			return http.StatusNoContent
		}
		return http.StatusNotFound
	case len(parts) >= 2 && parts[1] == "executions":
		f := s.flows[parts[0]]
		if f == nil {
			return http.StatusNotFound
		}
		switch {
		case len(parts) == 2 && method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(s.render(f, 0, []map[string]any{}))
			return http.StatusOK
		case len(parts) == 2 && method == http.MethodPut:
			return s.setRequirement(f, in)
		case len(parts) == 3 && parts[2] == "execution" && method == http.MethodPost:
			if in["provider"] == s.drop {
				return http.StatusCreated
			}
			s.nextID++
			f.execs = append(f.execs, &simExec{id: fmt.Sprintf("exec-%d", s.nextID), provider: in["provider"].(string), requirement: "DISABLED"})
			return http.StatusCreated
		case len(parts) == 3 && parts[2] == "flow" && method == http.MethodPost:
			alias, _ := in["alias"].(string)
			if s.flows[alias] != nil || in["type"] != "basic-flow" {
				return http.StatusConflict
			}
			s.addFlow(alias, false, false)
			s.nextID++
			f.execs = append(f.execs, &simExec{id: fmt.Sprintf("exec-%d", s.nextID), subFlow: alias, requirement: "DISABLED"})
			return http.StatusCreated
		}
	}
	s.t.Errorf("unexpected flow request %s %v", method, parts)
	return http.StatusNotFound
}

func (s *simRealmKC) hasProfile(name string) bool {
	for _, p := range s.profiles {
		if p.(map[string]any)["name"] == name {
			return true
		}
	}
	return false
}

func (s *simRealmKC) deleteFlow(f *simFlow) {
	for _, e := range f.execs {
		if e.subFlow != "" {
			s.deleteFlow(s.flows[e.subFlow])
		}
	}
	delete(s.flows, f.alias)
}

// render answers a flow's executions as Keycloak does: depth first, a
// sub-flow by its alias in displayName and with no providerId, an
// authenticator by its providerId and a displayName of its own.
func (s *simRealmKC) render(f *simFlow, level int, out []map[string]any) []map[string]any {
	for i, e := range f.execs {
		m := map[string]any{"id": e.id, "requirement": e.requirement, "level": level, "index": i, "priority": 10 * (i + 1)}
		if e.subFlow != "" {
			m["authenticationFlow"] = true
			m["displayName"] = e.subFlow
			m["flowId"] = s.flows[e.subFlow].id
			out = append(out, m)
			out = s.render(s.flows[e.subFlow], level+1, out)
			continue
		}
		m["providerId"] = e.provider
		if e.configID != "" {
			m["authenticationConfig"] = e.configID
		}
		m["displayName"] = "The authenticator " + e.provider
		out = append(out, m)
	}
	return out
}

func (s *simRealmKC) setRequirement(f *simFlow, in map[string]any) int {
	for _, e := range s.render(f, 0, nil) {
		if e["id"] != in["id"] {
			continue
		}
		if in["priority"] != float64(e["priority"].(int)) {
			s.t.Errorf("the requirement update of %v moved the step: priority %v", in["id"], in["priority"])
		}
		if exec := s.findExec(f, in["id"].(string)); exec.provider != s.ignore || exec.provider == "" {
			exec.requirement = in["requirement"].(string)
		}
		return http.StatusNoContent
	}
	return http.StatusNotFound
}

func (s *simRealmKC) findExec(f *simFlow, id string) *simExec {
	for _, e := range f.execs {
		if e.id == id {
			return e
		}
		if e.subFlow != "" {
			if found := s.findExec(s.flows[e.subFlow], id); found != nil {
				return found
			}
		}
	}
	return nil
}

// flowShape lists a flow as "level name requirement", a sub-flow marked +.
func (s *simRealmKC) flowShape(alias string) []string {
	f := s.flows[alias]
	if f == nil {
		return nil
	}
	var out []string
	for _, e := range s.render(f, 0, nil) {
		name, mark := e["providerId"], ""
		if e["authenticationFlow"] == true {
			name, mark = e["displayName"], "+"
		}
		out = append(out, fmt.Sprintf("%d %s%v %v", e["level"], mark, name, e["requirement"]))
	}
	return out
}

// testRealmProfile is the profile of the Keycloak chart's ConfigMap.
func testRealmProfile(t *testing.T) RealmProfile {
	t.Helper()
	p, err := parseRealmProfile("open-banking", chartRealmProfileData(t))
	if err != nil {
		t.Fatalf("the chart's realm profile: %v", err)
	}
	return p
}

// wantShape is the chart's browser flow as Keycloak lists it, built in the
// slot whose flow aliases end in sfx: "" or " 2".
func wantShape(sfx string) []string {
	return []string{
		"0 +fapi identify" + sfx + " REQUIRED",
		"1 auth-cookie ALTERNATIVE",
		"1 +fapi forms" + sfx + " ALTERNATIVE",
		"2 auth-username-password-form REQUIRED",
		"0 fapi-consent REQUIRED",
	}
}

// scopeWrite adds one of the profile's client scopes to the realm.
const scopeWrite = "POST /client-scopes"

// buildWrites are the writes that build the chart's browser flow in the slot
// whose flow aliases end in sfx: the flow, its steps depth first, then the
// requirement of each step.
func buildWrites(sfx string) []string {
	top, identify, forms := "fapi browser"+sfx, "fapi identify"+sfx, "fapi forms"+sfx
	w := []string{
		"POST /authentication/flows",
		"POST /authentication/flows/" + top + "/executions/flow",
		"POST /authentication/flows/" + identify + "/executions/execution",
		"POST /authentication/flows/" + identify + "/executions/flow",
		"POST /authentication/flows/" + forms + "/executions/execution",
		"POST /authentication/flows/" + top + "/executions/execution",
	}
	for i := 0; i < 5; i++ {
		w = append(w, "PUT /authentication/flows/"+top+"/executions")
	}
	return w
}

// assertRealmHolds checks the realm holds the profile: its client profiles
// and policies as the chart declares them, a complete flow in either slot
// bound as its browser flow, and no other flow beside the built-in one.
func assertRealmHolds(t *testing.T, s *simRealmKC, p RealmProfile) {
	t.Helper()
	for _, part := range []struct {
		name     string
		desired  any
		observed []any
	}{{"client profiles", p.ClientProfiles, s.profiles}, {"client policies", p.ClientPolicies, s.policies}} {
		b, _ := json.Marshal(part.desired)
		var want []any
		_ = json.Unmarshal(b, &want)
		if len(want) == 0 || !reflect.DeepEqual(want, part.observed) {
			t.Errorf("the realm's %s: got %v, want %v", part.name, part.observed, want)
		}
	}
	scopes := map[string]bool{}
	for _, c := range s.scopes {
		scopes[c["name"].(string)] = true
		for _, want := range p.ClientScopes {
			if v, _ := jsonValue(want); c["name"] == want.Name && !covers(v, c) {
				t.Errorf("the client scope %s: got %v, want %v", want.Name, c, want)
			}
		}
	}
	if len(s.scopes) != 4 || !scopes["basic"] || !scopes["accounts"] || !scopes["payments"] || !scopes["fundsconfirmations"] {
		t.Errorf("the realm's client scopes: %v", scopes)
	}
	sfx, ok := map[string]string{"fapi browser": "", "fapi browser 2": " 2"}[s.browser]
	if !ok {
		t.Errorf("the realm's browser flow: got %q, want fapi browser or fapi browser 2", s.browser)
		return
	}
	if got := s.flowShape(s.browser); !slices.Equal(got, wantShape(sfx)) {
		t.Errorf("the flow %s: got %q, want %q", s.browser, got, wantShape(sfx))
	}
	var aliases []string
	for alias := range s.flows {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	want := []string{"browser", s.browser, "fapi forms" + sfx, "fapi identify" + sfx}
	slices.Sort(want)
	if !slices.Equal(aliases, want) {
		t.Errorf("the realm's flows: got %q, want %q", aliases, want)
	}
}

func TestApplyRealmProfile_FreshRealmThenSteadyState(t *testing.T) {
	p := testRealmProfile(t)
	s := newSimRealmKC(t)
	kc := s.start()

	if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil {
		t.Fatalf("apply to a fresh realm: %v", err)
	}
	assertRealmHolds(t, s, p)
	want := append([]string{"PUT /client-policies/profiles", "PUT /client-policies/policies", scopeWrite, scopeWrite, scopeWrite}, buildWrites("")...)
	want = append(want, "PUT realm browserFlow=fapi browser")
	if !slices.Equal(s.writes, want) {
		t.Errorf("writes to a fresh realm:\n got %q\nwant %q", s.writes, want)
	}

	s.writes, s.requests = nil, 0
	if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil {
		t.Fatalf("apply to a realm that holds the profile: %v", err)
	}
	if len(s.writes) != 0 || s.requests != 7 {
		t.Errorf("a realm that holds the profile: %d requests (want 7: token, profiles, policies, client scopes, flows, realm, executions), writes %q",
			s.requests, s.writes)
	}
	assertRealmHolds(t, s, p)
}

func TestApplyRealmProfile_CorrectsDrift(t *testing.T) {
	// The bound flow drifted: its replacement is built in the second slot,
	// bound in one write, and the drifted flow deleted after the switch.
	rebuildBound := append(buildWrites(" 2"), "PUT realm browserFlow=fapi browser 2", "DELETE /authentication/flows/flow-ID")
	cases := []struct {
		name  string
		drift func(s *simRealmKC)
		want  []string
	}{
		{addedKeyCase, func(s *simRealmKC) {
			s.profiles[0].(map[string]any)["added-by-keycloak"] = "x"
		}, nil},
		{"an executor's configuration changed", func(s *simRealmKC) {
			executor := s.profiles[0].(map[string]any)["executors"].([]any)[0].(map[string]any)
			executor["configuration"].(map[string]any)["auto-configure"] = "false"
		}, []string{"PUT /client-policies/profiles"}},
		{"a client profile added by hand", func(s *simRealmKC) {
			s.profiles = append(s.profiles, map[string]any{"name": "by-hand", "executors": []any{}})
		}, []string{"PUT /client-policies/profiles"}},
		{"the policy disabled", func(s *simRealmKC) {
			s.policies[0].(map[string]any)["enabled"] = false
		}, []string{"PUT /client-policies/policies"}},
		{"the policy lost a profile", func(s *simRealmKC) {
			s.policies[0].(map[string]any)["profiles"] = []any{"fapi-1-advanced"}
		}, []string{"PUT /client-policies/policies"}},
		{"a client scope no longer written into the token", func(s *simRealmKC) {
			s.scopes[1]["attributes"].(map[string]any)["include.in.token.scope"] = "false"
		}, []string{"PUT /client-scopes/scope-2"}},
		{"a client scope removed", func(s *simRealmKC) {
			s.scopes = s.scopes[:3]
		}, []string{scopeWrite}},
		{"the realm bound back to the built-in flow", func(s *simRealmKC) {
			s.browser = "browser"
		}, []string{"PUT realm browserFlow=fapi browser"}},
		{"the consent step disabled while the flow is bound", func(s *simRealmKC) {
			f := s.flows["fapi browser"]
			f.execs[len(f.execs)-1].requirement = "DISABLED"
		}, rebuildBound},
		{"a step removed from a sub-flow", func(s *simRealmKC) {
			s.flows["fapi identify"].execs = s.flows["fapi identify"].execs[1:]
		}, rebuildBound},
		// Every step in the same order with the same requirement: only the
		// password form's level differs.
		{"the password form one level up, in fapi identify", func(s *simRealmKC) {
			forms := s.flows["fapi forms"]
			s.flows["fapi identify"].execs = append(s.flows["fapi identify"].execs, forms.execs...)
			forms.execs = nil
		}, rebuildBound},
		// The same level, name and requirement: only the sub-flow mark differs.
		{"the consent step replaced by an empty sub-flow of its name", func(s *simRealmKC) {
			f := s.flows["fapi browser"]
			s.addFlow("fapi-consent", false, false)
			f.execs[len(f.execs)-1] = &simExec{id: "exec-consent-flow", subFlow: "fapi-consent", requirement: "REQUIRED"}
		}, rebuildBound},
		{"the flow deleted and the realm bound to the built-in flow", func(s *simRealmKC) {
			s.browser = "browser"
			s.deleteFlow(s.flows["fapi browser"])
		}, append(buildWrites(""), "PUT realm browserFlow=fapi browser")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := testRealmProfile(t)
			s := newSimRealmKC(t)
			kc := s.start()
			if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil {
				t.Fatalf("first apply: %v", err)
			}
			tc.drift(s)
			flowID := s.flows["fapi browser"]
			s.writes = nil
			if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil {
				t.Fatalf("apply after the drift: %v", err)
			}
			want := slices.Clone(tc.want)
			for i, w := range want {
				if strings.HasPrefix(w, "DELETE ") && flowID != nil {
					want[i] = "DELETE /authentication/flows/" + flowID.id
				}
			}
			if !slices.Equal(s.writes, want) {
				t.Errorf("writes:\n got %q\nwant %q", s.writes, want)
			}
			if tc.name == addedKeyCase {
				added := s.profiles[0].(map[string]any)
				if added["added-by-keycloak"] != "x" {
					t.Errorf("the key Keycloak added was not kept: %v", added)
				}
				delete(added, "added-by-keycloak")
			}
			assertRealmHolds(t, s, p)
			s.writes = nil
			if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil || len(s.writes) != 0 {
				t.Errorf("the apply after the repair: error %v, writes %q, want none", err, s.writes)
			}
		})
	}
}

const addedKeyCase = "a key Keycloak adds to a profile is not compared"

func TestApplyRealmProfile_KeycloakRefuses(t *testing.T) {
	cases := []struct {
		refuse, wantErr string
		wantWrites      []string
	}{
		{"GET /client-policies/profiles", "keycloak: GET acme/client-policies/profiles: HTTP 403", nil},
		{"PUT /client-policies/policies", "keycloak: PUT acme/client-policies/policies: HTTP 403", []string{"PUT /client-policies/profiles"}},
		{"POST /authentication/flows", "keycloak: POST acme/authentication/flows: HTTP 403",
			[]string{"PUT /client-policies/profiles", "PUT /client-policies/policies", scopeWrite, scopeWrite, scopeWrite}},
	}
	for _, tc := range cases {
		t.Run(tc.refuse, func(t *testing.T) {
			s := newSimRealmKC(t)
			s.refuse = tc.refuse
			err := s.start().ApplyRealmProfile(context.Background(), "acme", testRealmProfile(t))
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Fatalf("error: got %v, want the prefix %q", err, tc.wantErr)
			}
			if !slices.Equal(s.writes, tc.wantWrites) {
				t.Errorf("writes: got %q, want %q", s.writes, tc.wantWrites)
			}
			if s.browser != "browser" {
				t.Errorf("the realm's browser flow: got %q, want the built-in flow still bound", s.browser)
			}
		})
	}
}

// A Keycloak that answers an added step 201 and does not keep it leaves the
// flow short: the step stops with an error and binds nothing.
func TestApplyRealmProfile_FlowBuiltShort(t *testing.T) {
	s := newSimRealmKC(t)
	s.drop = "fapi-consent"
	err := s.start().ApplyRealmProfile(context.Background(), "acme", testRealmProfile(t))
	const wantErr = `keycloak: flow "fapi browser" holds 4 steps after it was built, the profile has 5`
	if err == nil || err.Error() != wantErr {
		t.Fatalf("error: got %v, want %q", err, wantErr)
	}
	want := append([]string{"PUT /client-policies/profiles", "PUT /client-policies/policies", scopeWrite, scopeWrite, scopeWrite}, buildWrites("")[:6]...)
	if !slices.Equal(s.writes, want) {
		t.Errorf("writes:\n got %q\nwant %q", s.writes, want)
	}
	if s.browser != "browser" {
		t.Errorf("the realm's browser flow: got %q, want the built-in flow still bound", s.browser)
	}
}

// A Keycloak that answers a requirement update 204 and does not keep it
// leaves the new flow without its consent step: the read-back after the
// build finds it, and the realm is not switched to the flow.
func TestApplyRealmProfile_RequirementNotKept(t *testing.T) {
	s := newSimRealmKC(t)
	s.ignore = "fapi-consent"
	err := s.start().ApplyRealmProfile(context.Background(), "acme", testRealmProfile(t))
	const wantErr = `keycloak: flow "fapi browser" does not hold the profile's steps after it was built`
	if err == nil || err.Error() != wantErr {
		t.Fatalf("error: got %v, want %q", err, wantErr)
	}
	want := append([]string{"PUT /client-policies/profiles", "PUT /client-policies/policies", scopeWrite, scopeWrite, scopeWrite}, buildWrites("")...)
	if !slices.Equal(s.writes, want) {
		t.Errorf("writes:\n got %q\nwant %q", s.writes, want)
	}
	if s.browser != "browser" {
		t.Errorf("the realm's browser flow: got %q, want the built-in flow still bound", s.browser)
	}
}

// TestApplyRealmProfile_NoWindowWithoutTheConsentStep fails each Admin
// request of an apply in turn, one run per request: on a realm that never
// held the profile, on a realm whose bound flow drifted, in each slot, and on
// a realm bound back to the built-in flow while the profile is in the second
// slot.
// After every failure the realm is bound to the flow that was in force,
// unchanged, or to its replacement, complete: never to the built-in flow once
// the profile was in force, never to a flow half built. The next apply
// converges with only the writes that state calls for, the one after it
// writes nothing.
func TestApplyRealmProfile_NoWindowWithoutTheConsentStep(t *testing.T) {
	apply := func(t *testing.T, s *simRealmKC, kc *LiveKeycloak) {
		t.Helper()
		if err := kc.ApplyRealmProfile(context.Background(), "acme", testRealmProfile(t)); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	disableConsent := func(s *simRealmKC, alias string) {
		f := s.flows[alias]
		f.execs[len(f.execs)-1].requirement = "DISABLED"
	}
	addStep := func(s *simRealmKC, alias string) {
		s.nextID++
		s.flows[alias].execs = append(s.flows[alias].execs,
			&simExec{id: fmt.Sprintf("exec-%d", s.nextID), provider: "auth-otp-form", requirement: "REQUIRED"})
	}
	scenarios := []struct {
		name     string
		prepare  func(t *testing.T, s *simRealmKC, kc *LiveKeycloak)
		from, to string // the flow bound before the apply, the flow it binds
	}{
		{"a realm that never held the profile", func(*testing.T, *simRealmKC, *LiveKeycloak) {},
			"browser", "fapi browser"},
		{"the consent step disabled in the flow bound in the first slot", func(t *testing.T, s *simRealmKC, kc *LiveKeycloak) {
			apply(t, s, kc)
			disableConsent(s, "fapi browser")
		}, "fapi browser", "fapi browser 2"},
		{"a step added by hand to the flow bound in the second slot", func(t *testing.T, s *simRealmKC, kc *LiveKeycloak) {
			apply(t, s, kc)
			disableConsent(s, "fapi browser")
			apply(t, s, kc)
			addStep(s, "fapi browser 2")
		}, "fapi browser 2", "fapi browser"},
		{"the realm bound back to the built-in flow while the profile is in the second slot", func(t *testing.T, s *simRealmKC, kc *LiveKeycloak) {
			apply(t, s, kc)
			disableConsent(s, "fapi browser")
			apply(t, s, kc)
			s.browser = "browser"
		}, "browser", "fapi browser 2"},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			p := testRealmProfile(t)
			fresh := func(t *testing.T) (*simRealmKC, *LiveKeycloak) {
				s := newSimRealmKC(t)
				kc := s.start()
				sc.prepare(t, s, kc)
				if s.browser != sc.from {
					t.Fatalf("the realm's browser flow before the apply: got %q, want %q", s.browser, sc.from)
				}
				s.admin, s.seen, s.writes = 0, nil, nil
				return s, kc
			}
			s, kc := fresh(t)
			apply(t, s, kc)
			assertRealmHolds(t, s, p)
			if s.browser != sc.to {
				t.Fatalf("the realm's browser flow after the apply: got %q, want %q", s.browser, sc.to)
			}
			calls := s.seen
			for n := 1; n <= len(calls); n++ {
				t.Run(fmt.Sprintf("%02d %s", n, calls[n-1]), func(t *testing.T) {
					s, kc := fresh(t)
					fromShape := s.flowShape(sc.from)
					s.failAt = n
					if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err == nil {
						t.Fatalf("no error with request %d failing", n)
					}
					s.failAt = 0
					toShape := wantShape(strings.TrimPrefix(sc.to, "fapi browser"))
					switch {
					case s.browser == sc.from && slices.Equal(s.flowShape(sc.from), fromShape):
					case s.browser == sc.to && slices.Equal(s.flowShape(sc.to), toShape):
					default:
						t.Fatalf("bound to %q holding %q: want %q unchanged or %q complete", s.browser, s.flowShape(s.browser), sc.from, sc.to)
					}
					want := convergeWrites(s, sc.from, sc.to)
					s.writes = nil
					apply(t, s, kc)
					if !slices.Equal(s.writes, want) {
						t.Errorf("the next apply's writes:\n got %q\nwant %q", s.writes, want)
					}
					assertRealmHolds(t, s, p)
					if s.browser != sc.to {
						t.Errorf("the realm's browser flow after the next apply: got %q, want %q", s.browser, sc.to)
					}
					s.writes = nil
					apply(t, s, kc)
					if len(s.writes) != 0 {
						t.Errorf("the apply after convergence wrote %q, want nothing", s.writes)
					}
				})
			}
		})
	}
}

// convergeWrites are the writes an apply owes a realm a failed apply left
// between the flow from, bound before it, and the flow to: what the failure
// left unwritten of the client lists, the flow to rebuilt (its stale half
// deleted first) unless complete, the switch unless done, then the delete of
// the flow from.
func convergeWrites(s *simRealmKC, from, to string) []string {
	var w []string
	if len(s.profiles) == 0 {
		w = append(w, "PUT /client-policies/profiles")
	}
	if len(s.policies) == 0 {
		w = append(w, "PUT /client-policies/policies")
	}
	for i := len(s.scopes); i < 4; i++ {
		w = append(w, scopeWrite)
	}
	sfx := strings.TrimPrefix(to, "fapi browser")
	if s.browser != to {
		switch f := s.flows[to]; {
		case f == nil:
			w = append(w, buildWrites(sfx)...)
		case !slices.Equal(s.flowShape(to), wantShape(sfx)):
			w = append(append(w, "DELETE /authentication/flows/"+f.id), buildWrites(sfx)...)
		}
		w = append(w, "PUT realm browserFlow="+to)
	}
	if f := s.flows[from]; f != nil && !f.builtIn {
		w = append(w, "DELETE /authentication/flows/"+f.id)
	}
	return w
}

// TestApplyRealmProfile_ConfiguresTheConsentStep: the consent step of the
// realm's flow holds the configuration of the Organization. It is written
// before the realm is bound to a new flow, corrected in place on the bound
// one, and a realm that holds it takes no write.
func TestApplyRealmProfile_ConfiguresTheConsentStep(t *testing.T) {
	configured := func(address string) RealmProfile {
		p := testRealmProfile(t)
		p.BrowserFlow.Steps = configureStep(p.BrowserFlow.Steps, "fapi-consent", map[string]string{"authz-url": address, "identity-scheme": "bank"})
		return p
	}
	const one, two = "https://fingate-rtz-a.acme.svc:8081", "https://other.acme.svc:8081"
	s := newSimRealmKC(t)
	kc := s.start()
	step := func() *simExec {
		f := s.flows[s.browser]
		return f.execs[len(f.execs)-1]
	}
	apply := func(what, address string, want ...string) {
		t.Helper()
		s.writes = nil
		p := configured(address)
		if err := kc.ApplyRealmProfile(context.Background(), "acme", p); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !slices.Equal(s.writes, want) {
			t.Errorf("%s: writes\n got %q\nwant %q", what, s.writes, want)
		}
		assertRealmHolds(t, s, p)
		e := step()
		if e.provider != "fapi-consent" || !reflect.DeepEqual(e.config, map[string]any{"authz-url": address, "identity-scheme": "bank"}) ||
			e.configAlias != s.browser+" fapi-consent" {
			t.Errorf("%s: the step %s holds %v under the alias %q", what, e.provider, e.config, e.configAlias)
		}
	}
	consentOf := func(alias string) string { f := s.flows[alias]; return f.execs[len(f.execs)-1].id }

	s.writes = nil
	if err := kc.ApplyRealmProfile(context.Background(), "acme", testRealmProfile(t)); err != nil {
		t.Fatal(err)
	}
	apply("the bound flow has no configuration", one, "POST /authentication/executions/"+consentOf("fapi browser")+"/config")
	apply("the realm holds it", one)
	apply("the address changed", two, "PUT /authentication/config/"+step().configID)

	// The bound flow drifted: its replacement is configured before the switch.
	step().requirement = "DISABLED"
	s.writes = nil
	if err := kc.ApplyRealmProfile(context.Background(), "acme", configured(two)); err != nil {
		t.Fatal(err)
	}
	config := slices.Index(s.writes, "POST /authentication/executions/"+consentOf("fapi browser 2")+"/config")
	bind := slices.Index(s.writes, "PUT realm browserFlow=fapi browser 2")
	if config < 0 || bind < 0 || config > bind {
		t.Errorf("the replacement is configured by write %d and bound by write %d: %q", config, bind, s.writes)
	}
	apply("the realm bound to the replacement", two)
}

func TestApplyRealmProfile_EmptyRealm(t *testing.T) {
	s := newSimRealmKC(t)
	err := s.start().ApplyRealmProfile(context.Background(), "", testRealmProfile(t))
	if err == nil || err.Error() != "keycloak.ApplyRealmProfile: empty realm" || s.requests != 0 {
		t.Errorf("an empty realm: error %v after %d requests, want the empty-realm error and no request", err, s.requests)
	}
}

func TestCovers(t *testing.T) {
	obj := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		name              string
		desired, observed any
		want              bool
	}{
		{"equal object", obj("a", "1"), obj("a", "1"), true},
		{"a key only observed holds", obj("a", "1"), obj("a", "1", "b", "2"), true},
		{"a key observed lacks", obj("a", "1", "b", "2"), obj("a", "1"), false},
		// An absent key reads as nil, whose text "<nil>" a scalar can equal.
		{"a key observed lacks whose value has the text of nil", obj("a", "<nil>"), obj(), false},
		{"a value differs", obj("a", "1"), obj("a", "2"), false},
		{"true kept as text", obj("a", true), obj("a", "true"), true},
		{"a number kept as text", 5.0, "5", true},
		{"an object observed as a scalar", obj("a", "1"), "a", false},
		{"a scalar observed as an object", "a", obj("a", "1"), false},
		{"a scalar observed as a list", "a", []any{"a"}, false},
		// The text of a list or an object can equal a scalar's text.
		{"a scalar observed as a list of the same text", "[a]", []any{"a"}, false},
		{"a scalar observed as an object of the same text", "map[a:1]", obj("a", "1"), false},
		{"a list observed as a scalar", []any{"a"}, "a", false},
		{"equal lists", []any{"a", obj("b", "1")}, []any{"a", obj("b", "1", "c", "2")}, true},
		{"a list observed longer", []any{"a"}, []any{"a", "b"}, false},
		{"a list observed shorter", []any{"a", "b"}, []any{"a"}, false},
		{"a list in another order", []any{"a", "b"}, []any{"b", "a"}, false},
		{"a nested value differs", obj("a", []any{obj("b", "1")}), obj("a", []any{obj("b", "2")}), false},
		{"nothing observed", []any{}, nil, false},
		{"a value observed as null", obj("a", "1"), obj("a", nil), false},
		{"a value with the text of null observed as null", "<nil>", nil, false},
		{"null declared, a value with its text observed", nil, "<nil>", false},
		{"null declared and observed", nil, nil, true},
	}
	for _, tc := range cases {
		if got := covers(tc.desired, tc.observed); got != tc.want {
			t.Errorf("%s: covers(%v, %v) = %v, want %v", tc.name, tc.desired, tc.observed, got, tc.want)
		}
	}
}
