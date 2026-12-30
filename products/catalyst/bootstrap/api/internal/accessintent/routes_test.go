package accessintent

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	day = 24 * time.Hour
	why = "an incident under review"
)

// errMothership is what the dependencies answer on catalyst-zero, which has
// no SOVEREIGN_FQDN (cmd/api intentGitConfig): a permanent state of its
// configuration, never intent.ErrNotReady.
var errMothership error = namedErr{errors.New("intent: CATALYST_GITEA_URL, CATALYST_OPENBAO_ADDR and SOVEREIGN_FQDN are required"), intent.ErrNotConfigured}

// namedErr is an error with its own text that is name, as cmd/api names the
// absent configuration intent.ErrNotConfigured (accessintent_wire.go).
type namedErr struct {
	error
	name error
}

func (e namedErr) Is(target error) bool { return target == e.name }

// ask is the body of a request on ns/target for the window from..to after now.
func ask(ns, target string, from, to time.Duration, extra ...string) map[string]any {
	b := map[string]any{"namespace": ns, "target": target, "reason": "reading the orders table for a support case", "ticket": "SUP-1",
		"notBefore": testNow.Add(from).Format(time.RFC3339), "notAfter": testNow.Add(to).Format(time.RFC3339)}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "<absent>" {
			delete(b, extra[i])
			continue
		}
		b[extra[i]] = extra[i+1]
	}
	return b
}

// spec is the body of PUT /targets: a pod target on app, with the pairs kv
// added to its spec.
func spec(app string, kv ...any) map[string]any {
	s := map[string]any{"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": app}}}
	for i := 0; i+1 < len(kv); i += 2 {
		s[kv[i].(string)] = kv[i+1]
	}
	return map[string]any{"spec": s}
}

// message is the text the caller reads: the refusal's message, or the
// message of the grant written.
func message(body map[string]any) string {
	if g, ok := body["grant"].(map[string]any); ok {
		return g["message"].(string)
	}
	m, _ := body["message"].(string)
	return m
}

func items(body map[string]any) []map[string]any {
	var out []map[string]any
	list, _ := body["items"].([]any)
	for _, it := range list {
		out = append(out, it.(map[string]any))
	}
	return out
}

// pending is a grant of subject on target db for the next hour that the
// primary region reports Pending; each method below changes one part of it.
func pending(subject string) grantOpt {
	return grantOpt{target: "db", subject: subject, to: time.Hour, phase: "Pending"}
}
func (o grantOpt) on(target string) grantOpt              { o.target = target; return o }
func (o grantOpt) approved(by ...string) grantOpt         { o.approvals, o.phase = by, "Active"; return o }
func (o grantOpt) status(phase, reason string) grantOpt   { o.phase, o.reason = phase, reason; return o }
func (o grantOpt) window(from, to time.Duration) grantOpt { o.from, o.to = from, to; return o }
func (o grantOpt) ended() grantOpt                        { return o.window(-2*time.Hour, -time.Hour).status("Expired", "") }
func (o grantOpt) suspend() grantOpt {
	o.suspended, o.forced = why, true
	return o.status("Suspended", "")
}
func (o grantOpt) unapplied() grantOpt { o.fileOnly, o.phase = true, ""; return o }

func spec1(t *testing.T, e *env, plural, name string) map[string]any {
	t.Helper()
	f := e.file(plural, "shop", name)
	if f == nil {
		t.Fatalf("no file of %s shop/%s", plural, name)
	}
	return f["spec"].(map[string]any)
}

// TestRoutes is the one table of the access routes, through the real
// handler: who calls, what each route checks, and what every refusal
// answers. The rows marked ★ are the cases the story names.
func TestRoutes(t *testing.T) {
	type row struct {
		name   string
		seed   func(e *env)
		who    *auth.Claims
		call   string // method and path
		body   any
		hdr    []string
		status int
		code   string // the refusal's code; "" for an answer that is no refusal
		text   string // part of the text the caller reads
		check  func(t *testing.T, e *env, body map[string]any)
	}
	const (
		apr = "POST /grants/shop/g1/approvals"
		sus = "POST /grants/shop/g1/suspend"
		res = "POST /grants/shop/g1/resume"
		del = "DELETE /grants/shop/g1"
		req = "POST /grants"
	)
	reason := map[string]any{"reason": why}
	g1 := func(o grantOpt) func(e *env) { return func(e *env) { e.grant("shop", "g1", o) } }
	g0 := func(o ...grantOpt) func(e *env) {
		return func(e *env) {
			for _, g := range o {
				e.grant("shop", "g0", g)
			}
		}
	}
	two := func(s string) func(e *env) { // g1 of s and g2 of another person
		return func(e *env) { e.grant("shop", "g1", pending(s)); e.grant("shop", "g2", pending("op@example.org")) }
	}
	// g1 of the Organization session in its own namespace shop, and gb in
	// north, another Organization's namespace, naming the same address
	crossed := func(e *env) {
		e.grant("shop", "g1", pending("orgdev@example.org"))
		e.grant("north", "gb", pending("orgdev@example.org").on("vault"))
	}
	devOpen := pending("dev@example.org").on("open").window(-30*time.Minute, 30*time.Minute)
	strict := pending("op@example.org").on("strict")
	rows := []row{
		// ★ a requester approving their own request
		{name: "★ the requester approves its own request", seed: g1(pending("admin@example.org")), who: admin, call: apr, status: 403, code: "self-approval", text: "subject of a grant may not approve"},
		// ★ an approver of a lower tier than the target needs
		{name: "★ an operator approves where approvers are admins", seed: g1(pending("dev@example.org")), who: operator, call: apr, status: 403, code: "tier-too-low", text: "needs tier admin or higher; the session has tier operator"},
		{name: "★ an admin approves where approvers are owners", seed: g1(strict), who: admin, call: apr, status: 403, code: "tier-too-low", text: "needs tier owner"},
		{name: "★ an admin resumes where approvers are owners", seed: g1(strict.suspend()), who: admin, call: res, status: 403, code: "tier-too-low", text: "needs tier owner"},
		// ★ a request for a target the caller may not see
		{name: "★ an Organization session requests a target of another Organization", who: orgDev, call: req, body: ask("north", "vault", 0, time.Hour), status: 404, code: "target-not-found", text: "no access target north/vault"},
		{name: "★ the same answer for a target that does not exist", who: orgDev, call: req, body: ask("shop", "nothing", 0, time.Hour), status: 404, code: "target-not-found", text: "no access target shop/nothing"},
		{name: "★ an Organization session lists the targets of its own namespaces only", who: orgDev, call: "GET /targets", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				for _, it := range items(body) {
					if len(items(body)) != 3 || it["namespace"] != "shop" || it["mayApprove"] != false {
						t.Fatalf("targets = %v, want the three of shop, mayApprove false", items(body))
					}
				}
			}},
		// ★ approval of an expired or already decided request
		{name: "★ approval of an expired request", seed: g1(pending("dev@example.org").ended()), who: admin, call: apr, status: 409, code: "not-pending", text: "ended at 2026-12-01T09:00:00Z"},
		{name: "★ approval of a request whose window ended, before the controller says Expired", seed: g1(pending("dev@example.org").window(-2*time.Hour, -time.Second)), who: admin, call: apr, status: 409, code: "not-pending", text: "ended at"},
		{name: "★ approval of an already decided request", seed: g1(pending("dev@example.org").approved("admin2@example.org")), who: admin, call: apr, status: 409, code: "not-pending", text: "already decided: approved by admin2@example.org"},
		{name: "★ a second approval by the same approver", seed: g1(strict.approved("owner@example.org").status("Pending", "")), who: owner, call: apr, status: 409, code: "already-approved", text: "already holds an approval by owner@example.org"},
		{name: "★ approval of a suspended request", seed: g1(pending("dev@example.org").suspend()), who: admin, call: apr, status: 409, code: "not-pending", text: "suspended"},
		{name: "★ approval of a request the primary region reports Invalid", seed: g1(pending("dev@example.org").status("Invalid", "WindowTooLong")), who: admin, call: apr, status: 409, code: "not-pending", text: "invalid: WindowTooLong"},
		{name: "★ approval of a request whose target is gone", seed: g1(pending("dev@example.org").on("gone").status("Invalid", "TargetNotFound")), who: admin, call: apr, status: 409, code: "not-pending", text: "the target gone does not exist"},
		// ★ a resume without the forced approval after a suspension
		{name: "★ the subject resumes its own suspended grant", seed: g1(pending("admin2@example.org").suspend()), who: admin2, call: res, status: 403, code: "self-approval", text: "may not approve or resume"},
		{name: "★ the subject withdraws a suspended grant to request again", seed: g1(pending("dev@example.org").suspend()), who: dev, call: del, status: 409, code: "grant-suspended", text: "stays until housekeeping"},
		{name: "★ an approver deletes a suspended grant", seed: g1(pending("dev@example.org").suspend()), who: admin, call: del, status: 409, code: "grant-suspended"},
		{name: "★ a new request after a suspension needs an approval on a target that needs none", seed: g0(devOpen.suspend()), who: dev, call: req, body: ask("shop", "open", 0, time.Hour), status: 202, text: "requested, 0 of 1 approvals given",
			check: func(t *testing.T, e *env, body map[string]any) {
				g := body["grant"].(map[string]any)
				f := e.file(pluralGrants, "shop", g["name"].(string))
				if ann := f["metadata"].(map[string]any)["annotations"].(map[string]any); g["approvalForced"] != true || g["inForce"] != false || ann["access.openova.io/approval-forced"] != "true" {
					t.Fatalf("grant = %v, file annotations %v: want approval forced, not in force", g, ann)
				}
			}},
		{name: "★ a suspension committed and not applied yet forces the approval too", seed: g0(devOpen.suspend().unapplied()), who: dev, call: req, body: ask("shop", "open", 0, time.Hour), status: 202, text: "requested, 0 of 1 approvals given"},
		{name: "★ a cached grant whose file a suspension changed a moment ago forces the approval", seed: g0(devOpen.status("Active", ""), devOpen.suspend().unapplied()), who: dev, call: req, body: ask("shop", "open", 0, time.Hour), status: 202, text: "requested, 0 of 1 approvals given"},
		{name: "a suspension of a grant that ended more than 30 days ago forces nothing", seed: g0(devOpen.window(-31*day, -31*day+time.Hour).suspend()), who: dev, call: req, body: ask("shop", "open", 0, time.Hour), status: 202, text: "approved, not yet in force",
			check: func(t *testing.T, e *env, body map[string]any) {
				if g := body["grant"].(map[string]any); g["approvalForced"] != false {
					t.Fatalf("grant = %v, want no forced approval", g)
				}
			}},
		{name: "another person's suspension forces nothing on the caller", seed: g0(pending("op@example.org").on("open").suspend()), who: dev, call: req, body: ask("shop", "open", 0, time.Hour), status: 202, text: "approved, not yet in force"},
		{name: "★ the resume of a suspension the primary region has not applied", seed: g1(pending("dev@example.org").suspend().unapplied()), who: admin, call: res, status: 503, code: "intent-not-ready", text: "not applied in the primary region"},

		// the session
		{name: "no session", call: "GET /grants", status: 401, code: "unauthorized"},
		{name: "a session without an e-mail address", who: &auth.Claims{Tier: "owner"}, call: "GET /grants", status: 401, code: "unauthorized"},
		{name: "an agent token", who: agent, call: req, body: ask("shop", "db", 0, time.Hour), status: 403, code: "agent-refused"},
		{name: "an Organization session that names no Organization", who: &auth.Claims{Email: "x@example.org", Tier: auth.OrgScopedTier}, call: "GET /targets", status: 403, code: "organization-unknown"},
		{name: "an Organization session approves", seed: g1(pending("dev@example.org")), who: orgAdmin, call: apr, status: 403, code: "organization-session"},
		{name: "an Organization session suspends", seed: g1(pending("dev@example.org")), who: orgAdmin, call: sus, body: reason, status: 403, code: "organization-session"},
		{name: "an Organization session resumes", seed: g1(pending("dev@example.org")), who: orgAdmin, call: res, status: 403, code: "organization-session"},
		{name: "an Organization session manages a target", who: orgAdmin, call: "PUT /targets/shop/x", body: spec("x"), status: 403, code: "organization-session"},
		{name: "an Organization session deletes a target", who: orgAdmin, call: "DELETE /targets/shop/open", status: 403, code: "organization-session"},
		{name: "to an Organization session another person's grant does not exist", seed: g1(pending("dev@example.org")), who: orgAdmin, call: del, status: 404, code: "grant-not-found"},

		// the module and the dependencies
		{name: "the access module is not installed", seed: func(e *env) { e.cache.unserved["accessgrant"] = true }, who: admin, call: "GET /grants", status: 404, code: "access-not-installed"},
		{name: "the cache has not listed the access kinds", seed: func(e *env) { e.sync = false }, who: admin, call: "GET /targets", status: 503, code: "cache-not-synced"},
		{name: "the commit library is not configured", seed: func(e *env) { e.dErr = fmt.Errorf("%w: no Gitea URL", intent.ErrNotConfigured) }, who: admin, call: req, body: ask("shop", "db", 0, time.Hour), status: 404, code: "access-not-installed", text: "no intent configuration"},
		{name: "★ catalyst-zero (no SOVEREIGN_FQDN): the targets read says not installed", seed: func(e *env) { e.dErr = errMothership }, who: admin, call: "GET /targets", status: 404, code: "access-not-installed", text: "no intent configuration, so it has no access plane: intent: CATALYST_GITEA_URL"},
		{name: "★ catalyst-zero (no SOVEREIGN_FQDN): the grants read says not installed", seed: func(e *env) { e.dErr = errMothership }, who: dev, call: "GET /grants", status: 404, code: "access-not-installed", text: "SOVEREIGN_FQDN are required"},
		{name: "★ a Sovereign whose own cluster the cache has not registered yet: unknown, never absent", seed: func(e *env) {
			e.dErr = errors.New("intent: none of the clusters [a b] of the informer cache is this Sovereign's own")
		}, who: admin, call: "GET /targets", status: 503, code: "access-state-unknown"},
		{name: "★ the stamped own cluster is not in the cache yet: unknown, never absent", seed: func(e *env) {
			e.dErr = errors.New(`intent: the informer cache holds no cluster "c2" (CATALYST_SELF_DEPLOYMENT_ID); it holds [c1]`)
		}, who: dev, call: "GET /grants", status: 503, code: "access-state-unknown"},
		{name: "★ a reset connection: unknown, never absent", seed: func(e *env) { e.dErr = errors.New("store: connection reset by peer") }, who: admin, call: "GET /grants", status: 503, code: "access-state-unknown"},
		{name: "★ an error the dependencies do not name: unknown, never absent", seed: func(e *env) { e.dErr = errors.New("x") }, who: admin, call: req, body: ask("shop", "db", 0, time.Hour), status: 503, code: "access-state-unknown", text: "could not be read: x"},
		{name: "dependencies without a commit library: not installed", seed: func(e *env) { e.d.Git = nil }, who: admin, call: "GET /grants", status: 404, code: "access-not-installed", text: "no commit library or informer cache"},
		{name: "the intent wiring is not ready", seed: func(e *env) { e.dErr = intent.ErrNotReady }, who: admin, call: req, body: ask("shop", "db", 0, time.Hour), status: 503, code: "intent-not-ready"},
		{name: "★ the intent wiring is not ready: the targets read stays unknown, never absent", seed: func(e *env) { e.dErr = fmt.Errorf("%w: the informer cache has not started", intent.ErrNotReady) }, who: dev, call: "GET /targets", status: 503, code: "intent-not-ready"},

		// requests
		{name: "a developer requests a grant", who: dev, call: req, body: ask("shop", "db", 0, time.Hour), status: 202, text: "requested, 0 of 1 approvals given",
			check: func(t *testing.T, e *env, body map[string]any) {
				g := body["grant"].(map[string]any)
				cs := e.git.Commits()
				subject := spec1(t, e, pluralGrants, g["name"].(string))["subject"].(map[string]any)["email"]
				if !strings.HasPrefix(g["name"].(string), "ag-") || g["subject"] != "dev@example.org" || g["inForce"] != false || body["state"] != "applied" || subject != "dev@example.org" {
					t.Fatalf("answer = %v, subject of the file %v", body, subject)
				}
				if last := cs[len(cs)-1]; last.Author.Email != "dev@example.org" || len(last.Paths) != 1 {
					t.Fatalf("commit = %+v, want one file by the requester", last)
				}
			}},
		{name: "an Organization session requests a target of its own namespace", who: orgDev, call: req, body: ask("shop", "db", 0, time.Hour), status: 202, text: "requested, 0 of 1 approvals given"},
		{name: "a realm role catalyst-operator meets requesters.minTier operator", who: realmOp, call: req, body: ask("shop", "strict", 0, time.Hour), status: 202, text: "requested, 0 of 2 approvals given"},
		{name: "a window that opens later", who: dev, call: req, body: ask("shop", "open", 2*time.Hour, 3*time.Hour), status: 202, text: "approved, not yet in force; the window opens at 2026-12-01T12:00:00Z"},
		{name: "a request below requesters.minTier", who: dev, call: req, body: ask("shop", "strict", 0, time.Hour), status: 403, code: "tier-too-low", text: "needs tier operator"},
		{name: "a viewer requests", who: viewer, call: req, body: ask("shop", "db", 0, time.Hour), status: 403, code: "tier-too-low"},
		{name: "a request that names an account", who: dev, call: req, body: ask("shop", "db", 0, time.Hour, "account", "root"), status: 422, code: "account-not-allowed"},
		{name: "a session whose e-mail address no grant can name", who: person("not an address", "developer"), call: req, body: ask("shop", "db", 0, time.Hour), status: 422, code: "email-invalid"},
		{name: "a request with a short reason", who: dev, call: req, body: ask("shop", "db", 0, time.Hour, "reason", "because"), status: 422, code: "reason-invalid"},
		{name: "a request with a long ticket", who: dev, call: req, body: ask("shop", "db", 0, time.Hour, "ticket", strings.Repeat("x", 81)), status: 422, code: "ticket-invalid"},
		{name: "a request without notAfter", who: dev, call: req, body: ask("shop", "db", 0, time.Hour, "notAfter", "<absent>"), status: 422, code: "window-invalid"},
		{name: "a window that ends before it opens", who: dev, call: req, body: ask("shop", "db", time.Hour, 30*time.Minute), status: 422, code: "window-invalid"},
		{name: "a window longer than maxDuration", who: dev, call: req, body: ask("shop", "db", 0, 2*time.Hour+time.Second), status: 422, code: "window-too-long", text: "2h0m0s"},
		{name: "a window that opened more than 5 minutes ago", who: dev, call: req, body: ask("shop", "db", -6*time.Minute, 30*time.Minute), status: 422, code: "window-in-past"},
		{name: "a window that opens more than 30 days ahead", who: dev, call: req, body: ask("shop", "db", 30*day+time.Second, 30*day+time.Hour), status: 422, code: "window-too-far"},
		{name: "a request with a field the route does not know", who: dev, call: req, body: ask("shop", "db", 0, time.Hour, "subject", "admin@example.org"), status: 400, code: "invalid-body"},

		// decisions
		{name: "an admin approves", seed: g1(pending("dev@example.org")), who: admin, call: apr, status: 202, text: "approved, not yet in force",
			check: func(t *testing.T, e *env, body map[string]any) {
				a := spec1(t, e, pluralGrants, "g1")["approvals"].([]any)
				if g := body["grant"].(map[string]any); len(a) != 1 || a[0].(map[string]any)["by"] != "admin@example.org" || a[0].(map[string]any)["at"] != "2026-12-01T10:00:00Z" || g["inForce"] != false || g["phase"] != "" {
					t.Fatalf("approvals = %v, grant %v: a commit is not a grant in force", a, g)
				}
			}},
		{name: "an owner gives the first of two approvals", seed: g1(strict), who: owner, call: apr, status: 202, text: "requested, 1 of 2 approvals given"},
		{name: "a grant that does not exist", who: admin, call: "POST /grants/shop/nothing/approvals", status: 404, code: "grant-not-found"},
		{name: "a name that is no object name", who: admin, call: "POST /grants/shop/Not_A_Name/approvals", status: 404, code: "grant-not-found"},
		{name: "a grant whose last change the primary region has not applied", seed: g1(pending("dev@example.org").unapplied()), who: admin, call: apr, status: 503, code: "intent-not-ready"},
		{name: "a file that holds no grant", seed: func(e *env) {
			e.git.Put(intent.OfferRepo, pathOf(testFQDN, pluralGrants, "shop", "g1"), []byte("apiVersion: access.openova.io/v1alpha1\nkind: AccessGrant\nmetadata: {name: g1, namespace: shop}\nspec: {window: {notAfter: soon}}\n"))
		}, who: admin, call: apr, status: 500, code: "intent-failed"},
		{name: "a grant that runs without a file", seed: g1(grantOpt{target: "db", subject: "dev@example.org", to: time.Hour, cacheOnly: true}), who: admin, call: apr, status: 409, code: "grant-not-in-git"},
		{name: "an admin suspends an active grant", seed: g1(pending("dev@example.org").approved("admin2@example.org")), who: admin, call: sus, body: reason, status: 202, text: "suspended: an incident under review",
			check: func(t *testing.T, e *env, body map[string]any) {
				f := e.file(pluralGrants, "shop", "g1")
				if s := f["spec"].(map[string]any); s["suspended"] != true || s["approvals"] != nil || f["metadata"].(map[string]any)["annotations"].(map[string]any)["access.openova.io/approval-forced"] != "true" {
					t.Fatalf("file = %v, want suspended, no approvals, approval forced", f)
				}
			}},
		{name: "a suspension of a change not applied yet is not delayed", seed: g1(pending("dev@example.org").approved("admin2@example.org").unapplied()), who: admin, call: sus, body: reason, status: 202, text: "suspended"},
		{name: "a suspension with a short reason", seed: g1(pending("dev@example.org")), who: admin, call: sus, body: map[string]any{"reason": "no"}, status: 422, code: "reason-invalid"},
		{name: "a suspension of a suspended grant", seed: g1(pending("dev@example.org").suspend()), who: admin, call: sus, body: reason, status: 409, code: "not-suspendable"},
		{name: "a suspension of an ended grant", seed: g1(pending("dev@example.org").ended()), who: admin, call: sus, body: reason, status: 409, code: "not-suspendable"},
		{name: "a suspension by an approver of a lower tier", seed: g1(pending("dev@example.org")), who: operator, call: sus, body: reason, status: 403, code: "tier-too-low"},
		{name: "another approver resumes a suspended grant", seed: g1(pending("dev@example.org").suspend()), who: admin, call: res, status: 202, text: "approved, not yet in force",
			check: func(t *testing.T, e *env, body map[string]any) {
				s := spec1(t, e, pluralGrants, "g1")
				a, _ := s["approvals"].([]any)
				if s["suspended"] != nil || s["suspendReason"] != nil || len(a) != 1 || a[0].(map[string]any)["by"] != "admin@example.org" || body["grant"].(map[string]any)["approvalForced"] != true {
					t.Fatalf("spec = %v, answer %v: want not suspended, the one approval of the resume, the forced mark kept", s, body)
				}
			}},
		{name: "a resume of a grant that is not suspended", seed: g1(pending("dev@example.org")), who: admin, call: res, status: 409, code: "not-suspended"},
		{name: "a resume of an ended grant", seed: g1(pending("dev@example.org").ended().suspend()), who: admin, call: res, status: 409, code: "not-pending", text: "ended at"},
		{name: "the subject withdraws", seed: g1(pending("dev@example.org")), who: dev, call: del, status: 202, text: "withdrawn",
			check: func(t *testing.T, e *env, body map[string]any) {
				if body["action"] != "withdrawn" || e.file(pluralGrants, "shop", "g1") != nil {
					t.Fatalf("answer = %v; the file must be gone", body)
				}
			}},
		{name: "an Organization session withdraws its own grant", seed: g1(pending("orgdev@example.org")), who: orgDev, call: del, status: 202, text: "withdrawn"},
		{name: "an admin rejects a pending grant", seed: g1(pending("dev@example.org")), who: admin, call: del, status: 202, text: "rejected"},
		{name: "an admin revokes an approved grant", seed: g1(pending("dev@example.org").approved("admin2@example.org")), who: admin, call: del, status: 202, text: "revoked"},
		{name: "a person below approvers.minTier deletes another person's grant", seed: g1(pending("dev@example.org")), who: operator, call: del, status: 403, code: "tier-too-low"},

		// targets
		{name: "an admin creates a target", who: admin, call: "PUT /targets/shop/new", body: spec("new", "policy", map[string]any{"requesters": map[string]any{"minTier": "operator"}}), status: 202,
			check: func(t *testing.T, e *env, body map[string]any) {
				if spec1(t, e, pluralTargets, "new") == nil || body["target"].(map[string]any)["requesterMinTier"] != "operator" {
					t.Fatalf("answer = %v", body)
				}
			}},
		{name: "a developer manages a target", who: dev, call: "PUT /targets/shop/x", body: spec("x"), status: 403, code: "tier-too-low"},
		{name: "a target in a namespace that does not exist", who: admin, call: "PUT /targets/nowhere/x", body: spec("x"), status: 404, code: "namespace-not-found"},
		{name: "a target with a maxDuration over 12h", who: admin, call: "PUT /targets/shop/x", body: spec("x", "policy", map[string]any{"maxDuration": "13h"}), status: 422, code: "schema-invalid"},
		{name: "a target in review mode enforce without the key strokes recorded", who: admin, call: "PUT /targets/shop/x", body: spec("x", "policy", map[string]any{"review": map[string]any{"mode": "enforce"}}), status: 422, code: "schema-invalid",
			text: "spec.policy.review.mode enforce needs spec.policy.recording.keystrokes true",
			check: func(t *testing.T, e *env, body map[string]any) {
				if e.file(pluralTargets, "shop", "x") != nil {
					t.Fatal("a refused target was written")
				}
			}},
		{name: "a target in review mode enforce with the key strokes recorded", who: admin, call: "PUT /targets/shop/x", body: spec("x", "policy", map[string]any{"review": map[string]any{"mode": "enforce"}, "recording": map[string]any{"keystrokes": true}}), status: 202},
		{name: "a target of kind pod without pods", who: admin, call: "PUT /targets/shop/x", body: map[string]any{"spec": map[string]any{"kind": "pod"}}, status: 422, code: "schema-invalid"},
		{name: "a target with a tier the definition does not know", who: admin, call: "PUT /targets/shop/x", body: spec("x", "policy", map[string]any{"approval": map[string]any{"approvers": map[string]any{"minTier": "viewer"}}}), status: 422, code: "schema-invalid"},
		{name: "a target body with a field the definition does not know", who: admin, call: "PUT /targets/shop/x", body: spec("x", "colour", "red"), status: 400, code: "invalid-body"},
		{name: "a target change at a stale ETag", who: admin, call: "PUT /targets/shop/open", hdr: []string{"If-Match", `"0000"`}, body: spec("web"), status: 409, code: "conflict"},
		{name: "an admin changes a target", who: admin, call: "PUT /targets/shop/open", body: spec("web2"), status: 202,
			check: func(t *testing.T, e *env, body map[string]any) {
				if sel := spec1(t, e, pluralTargets, "open")["pod"].(map[string]any)["selector"].(map[string]any); sel["app"] != "web2" {
					t.Fatalf("selector = %v", sel)
				}
			}},
		{name: "a target that runs without a file", seed: func(e *env) {
			o := e.cache.Get(testCluster, "accesstarget", "shop", "open")
			o.SetName("loose")
			e.cache.set(o)
		}, who: admin, call: "PUT /targets/shop/loose", body: spec("x"), status: 409, code: "target-not-in-git"},
		{name: "an admin deletes an unused target", who: admin, call: "DELETE /targets/shop/open", status: 202,
			check: func(t *testing.T, e *env, body map[string]any) {
				if e.file(pluralTargets, "shop", "open") != nil {
					t.Fatal("the file of the target is still there")
				}
			}},
		{name: "deleting a target a grant uses", seed: g1(pending("dev@example.org")), who: admin, call: "DELETE /targets/shop/db", status: 409, code: "target-in-use", text: "g1"},
		{name: "deleting a target a committed, unapplied grant uses", seed: g1(pending("dev@example.org").unapplied()), who: admin, call: "DELETE /targets/shop/db", status: 409, code: "target-in-use", text: "g1"},

		// lists
		{name: "a viewer lists every grant", seed: two("dev@example.org"), who: viewer, call: "GET /grants", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				if l := items(body); len(l) != 2 || l[0]["message"] != "requested, 0 of 1 approvals given" {
					t.Fatalf("items = %v", l)
				}
			}},
		{name: "an Organization session lists its own grants only", seed: two("orgdev@example.org"), who: orgDev, call: "GET /grants", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				if l := items(body); len(l) != 1 || l[0]["name"] != "g1" {
					t.Fatalf("items = %v", l)
				}
			}},

		// ★ Organization isolation: a grant in another Organization's
		// namespace that names the session's own address
		{name: "★ an Organization session lists its own grant and nothing of another Organization that names it", seed: crossed, who: orgDev, call: "GET /grants", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				if l := items(body); len(l) != 1 || l[0]["namespace"] != "shop" || l[0]["name"] != "g1" {
					t.Fatalf("items = %v, want shop/g1 alone", l)
				}
			}},
		{name: "★ an Organization session asks for the other Organization's namespace", seed: crossed, who: orgDev, call: "GET /grants?namespace=north", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				if l := items(body); len(l) != 0 {
					t.Fatalf("items = %v, want none", l)
				}
			}},
		{name: "★ an Organization session withdraws a grant of another Organization that names it", seed: crossed, who: orgDev, call: "DELETE /grants/north/gb", status: 404, code: "grant-not-found", text: "no grant north/gb",
			check: func(t *testing.T, e *env, body map[string]any) {
				if e.file(pluralGrants, "north", "gb") == nil {
					t.Fatal("the grant north/gb is gone")
				}
			}},
		{name: "★ a Sovereign session sees the grants of both Organizations", seed: crossed, who: viewer, call: "GET /grants", status: 200,
			check: func(t *testing.T, e *env, body map[string]any) {
				seen := map[string]bool{}
				for _, g := range items(body) {
					seen[g["namespace"].(string)+"/"+g["name"].(string)] = true
				}
				if len(seen) != 2 || !seen["shop/g1"] || !seen["north/gb"] {
					t.Fatalf("items = %v, want shop/g1 and north/gb", items(body))
				}
			}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			e := newEnv(t)
			if r.seed != nil {
				r.seed(e)
			}
			before := len(e.git.Commits())
			method, path, _ := strings.Cut(r.call, " ")
			status, hdr, body := e.do(r.who, method, path, r.body, r.hdr...)
			if got, _ := body["error"].(string); status != r.status || got != r.code || !strings.Contains(message(body), r.text) {
				t.Fatalf("%s = %d %v, want %d %q with the text %q", r.call, status, body, r.status, r.code, r.text)
			}
			after := len(e.git.Commits())
			switch {
			case status == http.StatusAccepted && (after != before+1 || hdr.Get("Catalyst-Change-Id") == ""):
				t.Fatalf("a write made %d commits (change id %q), want one", after-before, hdr.Get("Catalyst-Change-Id"))
			case status != http.StatusAccepted && after != before:
				t.Fatalf("a refused call made %d commits, want none", after-before)
			}
			if r.check != nil {
				r.check(t, e, body)
			}
		})
	}
}
