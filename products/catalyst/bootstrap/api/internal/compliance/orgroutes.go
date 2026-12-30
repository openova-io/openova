package compliance

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// BaseOrganization is the base path of the posture of an Organization of
// its own, on the Organization host (CMP-141): the reads and the stream of
// BaseSovereign with the scope forced to the Organization of the session.
const BaseOrganization = "/api/v1/org/compliance"

type organizationKey struct{}

// WithOrganization returns ctx confined to the Organization org: a route
// under BaseOrganization answers for that Organization only.
func WithOrganization(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, organizationKey{}, org)
}

// OrganizationOf is the Organization a route under BaseOrganization confined
// the request to; "" on a route of the Sovereign.
func OrganizationOf(ctx context.Context) string {
	org, _ := ctx.Value(organizationKey{}).(string)
	return org
}

// RequestOrganization is the Organization of the request by org (Deps.Org),
// or false when the session is not one of an Organization.
func RequestOrganization(org func(*http.Request) (string, bool), r *http.Request) (string, bool) {
	if org == nil {
		return "", false
	}
	o, ok := org(r)
	o = strings.TrimSpace(o)
	return o, ok && o != ""
}

// RegisterOrg registers under BaseOrganization the reads R1 to R5, R12 to
// R16 and the stream R19 of the Organization of the session. Without a scope
// a read answers for the whole Organization; a scope outside it, the
// Sovereign's or another Organization's, answers 403 forbidden-scope, as does
// a session that is not one of an Organization. The policies (R6, R7), the
// approvals (R10), the export (R17), the regions (R18) and the snapshot
// commit (R20) are the Sovereign's and are not registered here.
func RegisterOrg(r chi.Router, d Deps) {
	reads := []struct {
		path string
		h    func(Deps, http.ResponseWriter, *http.Request)
	}{
		{"/posture", Deps.posture},
		{"/checks", Deps.checks},
		{"/findings", Deps.findings},
		{"/subjects", Deps.subjects},
		{"/subjects/{cluster}/{namespace}/{kind}/{name}", Deps.subject},
		{"/vulnerabilities", Deps.vulnerabilities},
		{"/runtime", Deps.runtime},
		{"/resilience", Deps.resilience},
		{"/frameworks", Deps.frameworks},
		{"/frameworks/{fid}", Deps.framework},
		{"/history", Deps.history},
		{"/stream", Deps.stream},
	}
	for _, rd := range reads {
		r.Get(BaseOrganization+rd.path, d.inOrg(rd.h))
	}
}

// inOrg confines h to the Organization of the session: it sets the scope of
// the whole Organization when the request names none, and refuses a scope
// that is not inside the Organization.
func (d Deps) inOrg(h func(Deps, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		org, ok := RequestOrganization(d.Org, r)
		if !ok {
			fail(w, http.StatusForbidden, "forbidden-scope", "", "the posture of an Organization is read with the session of that Organization")
			return
		}
		t, ok := d.target(w, r)
		if !ok {
			return
		}
		v := r.URL.Query()
		ref := ScopeRef{Scope: v.Get("scope"), ID: v.Get("scopeId")}
		if cluster := chi.URLParam(r, "cluster"); cluster != "" {
			ref = ScopeRef{ScopeWorkload, cluster + "/" + chi.URLParam(r, "namespace") + "/" + chi.URLParam(r, "kind") + "/" + chi.URLParam(r, "name")}
		}
		switch {
		case ref.Scope == "" && ref.ID == "":
			v.Set("scope", ScopeOrganization)
			v.Set("scopeId", org)
		case ref.Scope != "" && !scopes[ref.Scope]:
			// the read answers 400 invalid-parameter
		case !inside(t, org, ref):
			fail(w, http.StatusForbidden, "forbidden-scope", "scope", "the scope is not inside the Organization "+org)
			return
		}
		rr := r.WithContext(WithOrganization(r.Context(), org))
		u := *r.URL
		u.RawQuery = v.Encode()
		rr.URL = &u
		h(d, w, rr)
	}
}

// inside reports whether the scope belongs to the Organization org: its own
// scope, an Application of it, or an Environment, a namespace or a workload
// whose subjects in the regions of t all are of org. One with no subject is
// not inside: nothing tells whose it is. The Sovereign and a region never are.
func inside(t Target, org string, ref ScopeRef) bool {
	switch ref.Scope {
	case ScopeOrganization:
		return ref.ID == org
	case ScopeApplication:
		o, _, ok := strings.Cut(ref.ID, "/")
		return ok && o == org
	case ScopeEnvironment, ScopeNamespace, ScopeWorkload:
		found := false
		for _, cluster := range t.regions() {
			for _, s := range t.Model.subjectsOf(cluster) {
				if !inScope(s, ref.Scope, ref.ID) {
					continue
				}
				if s.Organization != org {
					return false
				}
				found = true
			}
		}
		return found
	}
	return false
}

// orgFrame is f as the stream of the Organization org sends it. A
// resync and a change that names only the Sovereign (a policy, the runtime,
// a producer, a break-glass use: no Organization's data) pass unchanged; a
// change keeps the scopes inside org and the Sovereign's, and is not sent
// when it names no scope inside org.
func orgFrame(t Target, org string, f Frame) (Frame, bool) {
	if f.Event != EventChange {
		return f, true
	}
	var body map[string]json.RawMessage
	var refs []ScopeRef
	if json.Unmarshal(f.Data, &body) != nil || json.Unmarshal(body["scopes"], &refs) != nil {
		return f, false
	}
	kept, own := []ScopeRef{}, false
	for _, ref := range refs {
		switch {
		case ref.Scope == ScopeSovereign:
			kept = append(kept, ref)
		case inside(t, org, ref):
			kept, own = append(kept, ref), true
		}
	}
	if len(kept) == len(refs) {
		return f, true
	}
	if !own {
		return f, false
	}
	scopesJSON, err := json.Marshal(kept)
	if err != nil {
		return f, false
	}
	body["scopes"] = scopesJSON
	data, err := json.Marshal(body)
	if err != nil {
		return f, false
	}
	f.Data = data
	return f, true
}

// orgCompare keeps the rows of a comparison of two snapshots (R16) whose
// scope is inside the Organization org.
func orgCompare(t Target, org string, rows []compareRow) []compareRow {
	out := []compareRow{}
	for _, row := range rows {
		if inside(t, org, ScopeRef{row.Scope, row.ID}) {
			out = append(out, row)
		}
	}
	return out
}

// orgLocations blanks the provider and the bucket of the storage locations
// of the backup tool (R14) for an Organization: the locations are the
// Sovereign's, shared by the backups of every Organization; their state is
// what tells the Organization whether its backups have a place to go.
func orgLocations(items []any) {
	for i, it := range items {
		if row, ok := it.(backupLocationRow); ok {
			row.Provider, row.Bucket = "", ""
			items[i] = row
		}
	}
}
