package lifecycle

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// AuditTypeDecommissionReported is the audit event of every call of
// Decommissioned: ok, denied or error.
const AuditTypeDecommissionReported = "decommission-reported"

// Decommissioned handles POST /api/v1/deployments/{id}/decommissioned, the
// report that a released Sovereign is gone (ADR-0060, decision 4). The parent
// cannot see that itself: it holds nothing of a released child. It takes the
// fingerprint of the child's cloud key off the tombstone and writes when, so a
// new Sovereign may have the key. The header ConfirmFQDNHeader carries the FQDN
// of the Sovereign that is gone: under the id of another one the report would
// free the key of a Sovereign that runs.
//
//	404 unknown-deployment  an unknown id, or a session that is neither the
//	                        owner of the record nor a sovereign-admin
//	412 confirm-fqdn-required  the header is missing or names another Sovereign
//	                        than the record; nothing is freed
//	409 not-released        the parent still has the child: its wipe frees the key
//	500 not-freed           the record was not saved; the key stays taken
//	200                     {"deploymentId":"<id>","credentialFreedAt":"<time>"}
//
// A repeat changes nothing and answers the time of the first report. The
// release lock orders it with a release and with another report. A create
// needs no order with it: it reads the key as taken or as free, and a key is
// never taken again on this record.
func (c *Custody) Decommissioned(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	child, known := c.child(id)
	if !known || !mayReportGone(r, child.Record) {
		why := "refused: neither the owner of the record nor a sovereign-admin"
		if !known {
			why = "refused: no such deployment"
		}
		c.record(r, id, "denied", why)
		refuse(w, http.StatusNotFound, "unknown-deployment", "no deployment "+id+" of this session")
		return
	}
	defer LockRelease(id)()
	child, _ = c.child(id)
	rec := child.Record
	if !namesFQDN(rec.Request.SovereignFQDN, r.Header.Get(ConfirmFQDNHeader)) {
		c.record(r, id, "denied", "refused: the report does not name the Sovereign of this record")
		refuse(w, http.StatusPreconditionFailed, ErrConfirmFQDNRequired, "nothing was freed: the header "+ConfirmFQDNHeader+" must be the FQDN of the Sovereign that is gone, and it is not the one of deployment "+id)
		return
	}
	if rec.Status != StatusReleased {
		c.record(r, id, "denied", "refused: the Sovereign is not released")
		refuse(w, http.StatusConflict, "not-released", "this Sovereign is not released, so nothing was freed: the parent's wipe removes it and frees its cloud key")
		return
	}
	if at := rec.Custody.CredentialFreedAt; at != nil {
		c.record(r, id, "ok", "reported again: the cloud key was free already, nothing changed")
		freedAnswer(w, id, *at)
		return
	}
	at := c.now()
	rec.Request.CloudCredentialFingerprint, rec.Custody.CredentialFreedAt = nil, &at
	if err := c.Store.Release(id, rec); err != nil {
		c.log().Warn("custody: the cloud key of a decommissioned child is not freed: the record was not saved", "id", id, "err", err.Error())
		c.record(r, id, "error", "the record was not saved: the cloud key stays taken")
		refuse(w, http.StatusInternalServerError, "not-freed", "the record was not saved, so the cloud key stays taken; send the report again: "+err.Error())
		return
	}
	c.log().Info("custody: a released child was reported as decommissioned; its cloud key is free", "id", id)
	c.record(r, id, "ok", "the Sovereign was reported as decommissioned: its cloud key is free")
	freedAnswer(w, id, at)
}

func freedAnswer(w http.ResponseWriter, id string, at time.Time) {
	writeJSON(w, http.StatusOK, map[string]string{"deploymentId": id, "credentialFreedAt": at.UTC().Format(time.RFC3339)})
}

// mayReportGone is stricter than owns: a key that is freed too early can be
// ended under the next Sovereign that has it. A request without a session and
// a session confined to one Organization never pass.
func mayReportGone(r *http.Request, rec store.Record) bool {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil || auth.ClaimsAreOrgScoped(claims) {
		return false
	}
	owner := strings.TrimSpace(rec.OwnerEmail)
	return auth.IsSovereignAdmin(claims) || owner != "" && strings.EqualFold(owner, strings.TrimSpace(claims.Email))
}

// record publishes the audit event of one call. The change has happened by
// then, so the event outlives a caller that hangs up; the outbox of the bus
// keeps it while the stream does not take it.
func (c *Custody) record(r *http.Request, id, result, detail string) {
	if c.Audit == nil {
		return
	}
	bus := c.Audit()
	if bus == nil {
		return
	}
	if !deploymentID.MatchString(id) {
		id = "" // not an id of a deployment: the caller's own text stays out of the trail
	}
	bus.Publish(context.WithoutCancel(r.Context()), audit.Event{AuditType: AuditTypeDecommissionReported, SovereignID: id,
		Actor: clusterwrite.Actor(auth.ClaimsFromContext(r.Context()), r), Result: result, Detail: detail})
}
