// Package accessintent serves the routes of access targets and grants
// (bp-guacamole's AccessTarget and AccessGrant) under
// /api/v1/sovereigns/{id}/access.
//
// Every write is ONE commit by ONE writer: intent.Submit with the scope
// fleet-intent, at the folder intent.AccessDir(<fqdn>)/<plural>/<namespace>/
// of the Sovereign's intent repository; no route writes a cluster object.
// Flux applies the file; the access controller of the primary region decides
// the phase. Requested is not granted: an answer says a grant is in force
// only when that region's own object, carrying the change, reports Active
// for its current generation (state.go); until then it says "approved, not
// yet in force". A change of a file is committed at the blob it was read at:
// of two people deciding at once one wins, and the other is told what was
// decided (409).
//
// # The routes
//
// Every route first runs the checks of begin (routes.go:103), in this order,
// and answers the first that fails:
//
//   - the session, by callerOf (caller.go:37): 401 unauthorized; 403
//     agent-refused; 403 organization-unknown (an Organization session that
//     names no Organization); the dependencies: only an installation whose
//     dependencies name intent.ErrNotConfigured (the mothership, no
//     SOVEREIGN_FQDN) has no access plane, 404 access-not-installed
//     (notConfigured, routes.go:150); a wiring not ready yet is 503
//     intent-not-ready, and every other error, one that may pass or that
//     nothing names, is 503 access-state-unknown; both access kinds served by the
//     primary region: 404 access-not-installed, and listed once: 503
//     cache-not-synced.
//
// A Sovereign session is at the highest of its tier and its realm roles
// catalyst-<tier>; an Organization session at its tier (org-admin as admin)
// and sees only the namespaces labelled with its Organization (caller.go:101
// sees). In catalyst-api the Organization guard of the session group
// (handler.OrgScopeGuard) runs before these routes: it lets an Organization
// session through to GET /targets and GET /grants alone, and refuses it every
// other route here (its refusal org-scoped-forbidden). It refuses any other
// session on the console host of an Organization, those two included, since
// these routes read the session and not the host. The rows below hold all the
// same, so no route returns another Organization's objects. "Tier X" is atLeast
// (caller.go:78); "Sovereign" is sovereign (caller.go:92); a decision's rules
// are approverOf (grants.go:351) and undecided (state.go:109). A route's path
// is relative to Base.
//
//	| Route | Who may call | Checks on every call, in order | Failure answers |
//	| GET /targets | any session; an Organization session sees its own namespaces (caller.go:101) | ?namespace= | those of begin |
//	| PUT /targets/{namespace}/{name} | Sovereign (caller.go:92), tier admin (caller.go:78) | name; the body {spec} strictly; checkTarget (targets.go:105): the section of the kind and no other, maxDuration 5m..12h and at most 55m for database and rdp, the review; the namespace exists; the file applied; spec.kind unchanged; If-Match; the schema | 403 organization-session, 403 tier-too-low, 404 target-not-found, 400 invalid-body, 422 schema-invalid, 404 namespace-not-found, 409 target-not-in-git, 503 intent-not-ready, 409 conflict |
//	| DELETE /targets/{namespace}/{name} | Sovereign (caller.go:92), tier admin (caller.go:78) | the file exists and is applied; no grant on the target has a file, cached or committed (targets.go:249) | 403 organization-session, 403 tier-too-low, 404 target-not-found, 409 target-not-in-git, 503 intent-not-ready, 409 target-in-use, 409 conflict |
//	| GET /grants | any session; a Sovereign session of tier viewer sees every grant, any other its own (grants.go:83) | ?namespace=, ?target= | those of begin |
//	| POST /grants | any session at the target's policy.requesters.minTier, default admin (caller.go:78); an Organization session in its own namespaces (caller.go:101) | the body strictly; the target exists and is seen; the tier; the account is one the target offers (ssh.principals, database.modes), or none where it offers none; the session's e-mail; reason 10..500; ticket up to 80; window (grants.go:126): maxDuration, at most 5m back, at most 30d ahead; a suspension of the caller's grant on the target within 30 days forces the approval (grants.go:261); housekeeping in the same commit (housekeeping.go:27) | 400 invalid-body, 404 target-not-found, 403 tier-too-low, 422 account-not-allowed, 422 email-invalid, 422 reason-invalid, 422 ticket-invalid, 422 window-invalid, 422 window-too-long, 422 window-in-past, 422 window-too-far |
//	| POST /grants/{namespace}/{name}/approvals | Sovereign, never the subject, tier at the target's policy.approval.approvers.minTier, default admin (grants.go:351) | the file; undecided (state.go:109): not suspended, not ended on the server's clock, the target exists, not approved by the caller, fewer approvals than needed, not Invalid at its generation; the last change applied; the commit at the file's blob, read and checked again once on a conflict (grants.go:310) | 403 organization-session, 403 self-approval, 403 tier-too-low, 404 grant-not-found, 409 grant-not-in-git, 409 not-pending, 409 already-approved, 503 intent-not-ready, 409 conflict, 500 intent-failed |
//	| DELETE /grants/{namespace}/{name} | the subject withdraws (any session); else Sovereign, tier at approvers.minTier, rejects or revokes (grants.go:351); to an Organization session another person's grant does not exist | the file; not suspended; the commit at the file's blob | 404 grant-not-found, 409 grant-not-in-git, 403 tier-too-low, 409 grant-suspended, 409 conflict |
//	| POST /grants/{namespace}/{name}/suspend | Sovereign, tier at approvers.minTier, the subject included (grants.go:351) | reason 10..300; not suspended; not ended; does not wait for an earlier change; removes the approvals and marks the approval forced | 403 organization-session, 403 tier-too-low, 400 invalid-body, 422 reason-invalid, 404 grant-not-found, 409 grant-not-in-git, 409 not-suspendable, 409 conflict |
//	| POST /grants/{namespace}/{name}/resume | Sovereign, never the subject, tier at approvers.minTier (grants.go:351) | suspended; not ended; the target exists; the suspension applied; the resume is the grant's one approval, the forced mark stays | 403 organization-session, 403 self-approval, 403 tier-too-low, 404 grant-not-found, 409 grant-not-in-git, 409 not-suspended, 409 not-pending, 503 intent-not-ready, 409 conflict |
//	| POST /sessions/{namespace}/{name}/findings/{findingId}/disposition | a session that sees the session's namespace, never the session's subject, a member of the session's reviewer groups (dispositions.go:110) | the finding id; the body {decision, comment} strictly; decision confirmed or dismissed; comment up to 300 characters; the session exists and is seen; the finding exists and is not disposed; the broker records it (dispositions.go:124) | 400 invalid-body, 422 decision-invalid, 422 comment-invalid, 404 access-not-installed, 404 session-not-found, 403 own-session, 403 not-reviewer, 404 finding-not-found, 409 disposed, 503 broker-unavailable |
package accessintent
