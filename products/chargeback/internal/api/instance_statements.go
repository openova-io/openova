package api

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/federation"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The codes of the intake's answers, so a child instance tells a refusal it
// must not send again from one it may retry.
const (
	intakeUnknownInstance  = "unknown-instance"
	intakeBadSignature     = "bad-signature"
	intakeTooLarge         = "too-large"
	intakeInvalidStatement = "invalid-statement"
	intakeStaleRevision    = "stale-revision"
	intakePeriodClosed     = "period-closed"
	intakeBusy             = "busy"
)

// intakeBusyRetrySeconds is the Retry-After of a statement refused while the
// source is held by another write.
const intakeBusyRetrySeconds = 5

// intakeRefusal is the body of a refused statement: the sentence, the code,
// and what the code needs to be acted on.
type intakeRefusal struct {
	Error         string `json:"error"`
	Code          string `json:"code"`
	Current       int    `json:"current,omitempty"`
	IssuedThrough string `json:"issuedThrough,omitempty"`
	ClosedMonth   string `json:"closedMonth,omitempty"`
}

// intakeAcceptance is the body of a statement taken in.
type intakeAcceptance struct {
	Accepted         bool `json:"accepted"`
	Duplicate        bool `json:"duplicate,omitempty"`
	Lines            int  `json:"lines"`
	ReplacedRevision int  `json:"replacedRevision"`
}

// createInstanceSource creates the customer's source for a child instance,
// kind bss-instance: project_id is the child's instance id, a UUID in lower
// case, and region and scope_token are not for this kind. A source of link
// mode push, the default, is issued a link secret: answered once, in
// link_secret with 201, and kept only sealed. Asking again for the same child
// answers 200 with the source and no secret. A child already the source of
// another customer is 409, and so is a link mode other than the one the
// existing source has.
func (h *Handler) createInstanceSource(w http.ResponseWriter, r *http.Request, customerID string, in createSourceBody) {
	ctx := r.Context()
	instanceID := strings.TrimSpace(in.ProjectID)
	if !store.ValidInstanceID(instanceID) {
		writeErr(w, http.StatusBadRequest, "project_id must be the child instance's id, a UUID in lower case")
		return
	}
	if strings.TrimSpace(in.Region) != "" || strings.TrimSpace(in.ScopeToken) != "" {
		writeErr(w, http.StatusBadRequest, "region and scope_token are not for a source of kind bss-instance")
		return
	}
	mode := in.LinkMode
	if mode == "" {
		mode = store.LinkModePush
	}
	if !store.ValidLinkMode(mode) {
		writeErr(w, http.StatusBadRequest, "link_mode must be "+store.LinkModePush+" or "+store.LinkModeNone)
		return
	}
	own, err := h.Store.InstanceID(ctx)
	if err != nil {
		storeErr(w, err)
		return
	}
	if own == instanceID {
		writeErr(w, http.StatusBadRequest, "project_id is this instance's own id; a source names a child instance")
		return
	}
	if _, err := h.Store.GetCustomer(ctx, store.OperatorScope, customerID); err != nil {
		storeErr(w, err)
		return
	}
	var secret string
	var sealed []byte
	if mode == store.LinkModePush {
		secret = rand.Text()
		if sealed, err = h.Keys.Seal([]byte(secret)); err != nil {
			slog.Error("instance source: seal the link secret", "customer", customerID, "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	src, created, err := h.Store.CreateInstanceSource(ctx, customerID, instanceID, mode, strings.TrimSpace(in.PriceBookID), sealed)
	if err != nil {
		storeErr(w, err)
		return
	}
	if !created && src.LinkMode != mode {
		writeErr(w, http.StatusConflict, "the source of this instance exists with link_mode "+src.LinkMode)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		h.audit(r, &customerID, "source.create", map[string]any{"source_id": src.ID, "kind": src.Kind, "layer": src.Layer, "project_id": src.ProjectID, "link_mode": src.LinkMode, "price_book_id": src.PriceBookID})
	} else {
		secret = ""
	}
	writeJSON(w, status, struct {
		store.CostSource
		LinkSecret string `json:"link_secret,omitempty"`
	}{src, secret})
}

// instanceStatement — POST /api/v1/instances/{instanceId}/usage-statements.
// A child instance sends one day of its usage, a total per SKU, signed with
// the link secret its source was issued. It is unauthenticated: the child is
// a machine of another instance, so the request is verified by the signature
// over the raw bytes, before the body is read as a statement.
//
// In order: a body over the cap is 413; an instance no source of kind
// bss-instance names, or whose source is disabled, is 404; a source that
// does not push, or a signature that does not verify, is 401; a statement
// that does not parse is 422; a day already billed or of a closed finance
// month, or a revision not above the one held, is 409; the source held by
// another write is 503 with Retry-After. A statement equal to the revision
// held answers 200 and writes nothing.
func (h *Handler) instanceStatement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	instanceID := r.PathValue("instanceId")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, federation.MaxStatementBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, intakeRefusal{Error: "a statement is at most " + strconv.Itoa(federation.MaxStatementBytes>>10) + " KiB", Code: intakeTooLarge})
			return
		}
		writeJSON(w, http.StatusBadRequest, intakeRefusal{Error: "the body could not be read", Code: intakeInvalidStatement})
		return
	}
	src, err := h.Store.FindInstanceSource(ctx, instanceID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && src.Status == store.StatusDisabled) {
		writeJSON(w, http.StatusNotFound, intakeRefusal{Error: "no source takes statements from this instance", Code: intakeUnknownInstance})
		return
	}
	if err != nil {
		slog.Error("instance statement: read the source", "instance", instanceID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	secret, ok := h.linkSecret(ctx, w, src)
	if !ok {
		return
	}
	verified := federation.Verify(secret, body, r.Header.Get(federation.SignatureHeader))
	for i := range secret {
		secret[i] = 0
	}
	if !verified {
		writeJSON(w, http.StatusUnauthorized, intakeRefusal{Error: "the signature does not verify under the link secret of this instance", Code: intakeBadSignature})
		return
	}
	st, err := federation.Parse(body, instanceID, h.Now())
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, intakeRefusal{Error: err.Error(), Code: intakeInvalidStatement})
		return
	}
	lines := make([]store.InstanceStatementLine, len(st.Lines))
	for i, l := range st.Lines {
		lines[i] = store.InstanceStatementLine{SKU: l.SKU, Unit: l.Unit, Quantity: store.Decimal(l.Quantity)}
	}
	got, err := h.Store.AcceptInstanceStatement(ctx, store.InstanceStatement{
		SourceID:   src.ID,
		InstanceID: instanceID,
		Day:        st.Date(),
		Revision:   st.Revision,
		BodyHash:   federation.BodyHash(body),
		Lines:      lines,
	})
	var closed *store.PeriodClosedError
	var stale *store.StaleRevisionError
	switch {
	case err == nil:
	case errors.Is(err, store.ErrBusy):
		w.Header().Set("Retry-After", strconv.Itoa(intakeBusyRetrySeconds))
		writeJSON(w, http.StatusServiceUnavailable, intakeRefusal{Error: "the source is held by another write; send the statement again", Code: intakeBusy})
		return
	case errors.As(err, &closed):
		writeJSON(w, http.StatusConflict, intakeRefusal{Error: closed.Error(), Code: intakePeriodClosed, IssuedThrough: closed.IssuedThrough, ClosedMonth: closed.ClosedMonth})
		return
	case errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, intakeRefusal{Error: stale.Error(), Code: intakeStaleRevision, Current: stale.Current})
		return
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, intakeRefusal{Error: "no source takes statements from this instance", Code: intakeUnknownInstance})
		return
	default:
		slog.Error("instance statement: take it in", "instance", instanceID, "day", st.Day, "revision", st.Revision, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, intakeAcceptance{Accepted: true, Duplicate: got.Duplicate, Lines: got.Lines, ReplacedRevision: got.ReplacedRevision})
}

// linkSecret opens the link secret of a child instance's source. A source
// that does not push, or has no credential, answers 401: nothing it sends
// can verify. A secret that cannot be read or opened is 500, never a
// refusal of the statement.
func (h *Handler) linkSecret(ctx context.Context, w http.ResponseWriter, src store.CostSource) ([]byte, bool) {
	refuse := func() ([]byte, bool) {
		writeJSON(w, http.StatusUnauthorized, intakeRefusal{Error: "this instance does not push its usage to this one", Code: intakeBadSignature})
		return nil, false
	}
	if src.LinkMode != store.LinkModePush || src.CredentialID == nil {
		return refuse()
	}
	_, enc, err := h.Store.GetCredentialSecret(ctx, *src.CredentialID)
	if errors.Is(err, store.ErrNotFound) {
		return refuse()
	}
	if err != nil {
		slog.Error("instance statement: read the link secret", "source", src.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return nil, false
	}
	secret, err := h.Keys.Open(enc)
	if err != nil {
		slog.Error("instance statement: open the link secret", "source", src.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return nil, false
	}
	return secret, true
}
