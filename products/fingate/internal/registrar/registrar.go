package registrar

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/profile"
)

// Tables are the tables the registrar records its outcomes in; *Store is the real one.
type Tables interface {
	// Clients returns every client the registrar holds a row for: the requests it wrote.
	Clients(ctx context.Context) ([]ClientRow, error)
	// Client runs change on one client's row with no lock held and writes what it returns only
	// while the row is unchanged since it was read; otherwise it returns ErrClientChanged. A
	// client without a row is passed with only its identifier set.
	Client(ctx context.Context, clientID string, change func(ClientRow) ClientRow) error
	// State is the recorded state of one client, "" when it has no row.
	State(ctx context.Context, clientID string) (string, error)
	Claim(ctx context.Context) (Request, bool, error)
	// Begin records a signing before the PKI is called, only while more than SignBound of the
	// claim remains; Signed commits the serial the PKI answered before anything else is done
	// with the certificate.
	Begin(ctx context.Context, r Request) (int64, error)
	Signed(ctx context.Context, signing int64, serial string) error
	// Issue and Refuse write an outcome only while the claim r names is still held; otherwise
	// they return ErrClaimLost.
	Issue(ctx context.Context, r Request, signing int64, c Issued) error
	Refuse(ctx context.Context, r Request, message string, erase bool) error
	// Held is how long, by the database's clock, until the first lease on a pending request runs
	// out; ok is false when no pending request is held.
	Held(ctx context.Context) (left time.Duration, ok bool, err error)
}

// RetryAfter is the time after which a pass that failed is run again.
const RetryAfter = 30 * time.Second

// Worker runs the registrar's passes.
type Worker struct {
	Definitions *definitions.Holder
	// Security returns the security rules of the profile the definitions name.
	Security func(profileID string) (profile.Security, error)
	// Namespace is the Organization's namespace, the registrar's own.
	Namespace string
	// Objects are the PartnerClient objects of the namespace: the registrar's requests and the
	// organization controller's answers. They are a projection of the client rows: an object the
	// rows do not hold is deleted, and a missing or changed one is written again.
	Objects PartnerClients
	PKI     *PKI
	Tables  Tables
	// SignDeadline bounds the signing of one certificate, the sign-in to OpenBao included; 0 is
	// SignBound-SignSlack. It is never above SignBound-SignSlack, strictly shorter than the margin
	// SignBound that Begin requires of the Lease.
	SignDeadline time.Duration
	Logf         func(format string, a ...any)
}

// Clients runs one pass over the clients the definitions ask for and over every client the
// registrar holds a row for. It records each request in the client's row before it writes the
// request as an object, moves each row to the answer the organization controller wrote for
// exactly that request, and then makes the objects the projection of the rows.
func (w *Worker) Clients(ctx context.Context, defs *definitions.Definitions) error {
	if defs == nil {
		return definitions.ErrNoDefinitions
	}
	sec, err := w.Security(defs.Profile)
	if err != nil {
		return fmt.Errorf("profile %s: %w", defs.Profile, err)
	}
	want := Desired(w.Namespace, defs, sec)
	rows, err := w.Tables.Clients(ctx)
	if err != nil {
		return err
	}
	objs, err := w.Objects.Objects()
	if err != nil {
		return err
	}
	byName := map[string]Object{}
	for _, o := range objs {
		byName[o.Name] = o
	}
	asked := map[string]bool{}
	for _, c := range want {
		asked[c.ClientID] = true
	}
	for _, r := range rows {
		if !asked[r.ClientID] {
			want = append(want, Client{ClientID: r.ClientID, PartnerID: r.PartnerID, ApplicationID: r.ApplicationID,
				Reason: "the definitions no longer hold this application"})
		}
	}
	var errs []error
	for _, c := range want {
		obj, seen := byName[c.PartnerID+"."+c.ApplicationID]
		err := w.Tables.Client(ctx, c.ClientID, func(row ClientRow) ClientRow { return next(c, row, obj, seen) })
		if err != nil {
			errs = append(errs, fmt.Errorf("client %s: %w", c.ClientID, err))
		}
	}
	if err := w.project(ctx, byName); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// next is the row of client c after its pass: the request the row holds, and the state the
// organization controller's answer gives it. A wanted client takes its spec from the
// definitions and is asked for active only while its application pins a certificate; a client
// no longer wanted keeps the spec of its row, both are asked for suspended, and a client never
// wanted is not asked for.
func next(c Client, row ClientRow, obj Object, seen bool) ClientRow {
	if !c.Wanted && row.Desired == "" {
		return row
	}
	out := row
	out.PartnerID, out.ApplicationID = c.PartnerID, c.ApplicationID
	out.Desired = StateSuspended
	if c.Wanted {
		out.RedirectURIs, out.Thumbprint = c.RedirectURIs, c.Thumbprint
	}
	if c.Active {
		out.Desired = StateActive
	}
	if out.RedirectURIs == nil {
		out.RedirectURIs = []string{}
	}
	switch {
	case row.Desired == "" || out.Desired != row.Desired || out.Thumbprint != row.Thumbprint ||
		!equalURIs(out.RedirectURIs, row.RedirectURIs):
		out.State, out.Message = "requested", "the request is written for the organization controller"
	case !seen || !obj.sameSpec(out):
		out.State, out.Message = "requested", "the request is written again for the organization controller"
	case obj.ObservedGeneration != obj.Generation:
	case obj.Ready == "True":
		out.State, out.Message = "ready", obj.Message
	case obj.Ready == "False" && obj.Reason != "" && obj.Reason != "Pending":
		out.State, out.Message = "refused", obj.Reason+": "+obj.Message
	}
	if !c.Active && out.State != "refused" {
		out.Message = c.Reason
	}
	return out
}

func equalURIs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// project writes the request of every row whose object is missing or holds another spec, and
// deletes every object of the namespace the rows do not hold.
func (w *Worker) project(ctx context.Context, byName map[string]Object) error {
	rows, err := w.Tables.Clients(ctx)
	if err != nil {
		return err
	}
	var errs []error
	held := map[string]bool{}
	for _, r := range rows {
		if r.ClientID != ClientID(w.Namespace, r.PartnerID, r.ApplicationID) {
			continue
		}
		name := r.PartnerID + "." + r.ApplicationID
		held[name] = true
		if o, ok := byName[name]; ok && o.sameSpec(r) {
			continue
		}
		o := Object{Name: name, PartnerID: r.PartnerID, ApplicationID: r.ApplicationID, RedirectURIs: r.RedirectURIs,
			Thumbprint: r.Thumbprint, State: r.Desired}
		if err := w.Objects.Put(ctx, o); err != nil {
			errs = append(errs, err)
		}
	}
	for name := range byName {
		if held[name] {
			continue
		}
		if err := w.Objects.Remove(ctx, name); err != nil {
			errs = append(errs, err)
			continue
		}
		w.Logf("partner client %s: the registrar holds no row for the object: it is deleted", name)
	}
	return errors.Join(errs...)
}

// Requests signs or refuses every pending request, oldest first. A request that fails for a
// reason other than itself stays pending and ends the pass. A certificate the PKI signed and the
// registrar did not record is honoured nowhere: fingate-api, the only reader of the table and the
// only audience of the tokens, honours a certificate only while an active client row of the
// Organization holds its thumbprint, and nothing takes one back at the PKI.
func (w *Worker) Requests(ctx context.Context) error {
	for {
		r, ok, err := w.Tables.Claim(ctx)
		if err != nil || !ok {
			return err
		}
		if err := w.request(ctx, r); err != nil {
			return fmt.Errorf("request %d: %w", r.ID, err)
		}
	}
}

// SignSlack is how much shorter than SignBound, the margin of the claim's lease that Begin
// requires, the signing deadline always is: the deadline starts before Begin, so the signing
// ends strictly before the lease can pass to another worker.
const SignSlack = 5 * time.Second

// deadline is the bound of one signing: SignDeadline when set and below SignBound-SignSlack,
// else SignBound-SignSlack.
func (w *Worker) deadline() time.Duration {
	if w.SignDeadline > 0 && w.SignDeadline < SignBound-SignSlack {
		return w.SignDeadline
	}
	return SignBound - SignSlack
}

func (w *Worker) request(ctx context.Context, r Request) error {
	csr, err := CheckRequest(r.Text)
	if err != nil {
		return w.refuse(ctx, r, err.Error(), errors.Is(err, ErrPrivateKey))
	}
	defs := w.Definitions.Current()
	if defs == nil {
		return definitions.ErrNoDefinitions
	}
	sec, err := w.Security(defs.Profile)
	if err != nil {
		return fmt.Errorf("profile %s: %w", defs.Profile, err)
	}
	if msg := Refusal(defs, sec, r.PartnerID, r.ApplicationID); msg != "" {
		return w.refuse(ctx, r, msg, false)
	}
	state, err := w.Tables.State(ctx, ClientID(w.Namespace, r.PartnerID, r.ApplicationID))
	if err != nil {
		return err
	}
	if state != "ready" {
		if state == "" {
			state = "not requested yet"
		}
		return w.refuse(ctx, r, fmt.Sprintf("the application's partner client is not ready at the sign-in service (%s): send the request again once it is", state), false)
	}
	// One deadline covers the sign-in to OpenBao and the sign call. It starts before Begin, which
	// requires more than SignBound of the lease, and is strictly shorter than SignBound.
	sctx, cancel := context.WithTimeout(ctx, w.deadline())
	defer cancel()
	signing, err := w.Tables.Begin(ctx, r)
	if errors.Is(err, ErrClaimLost) {
		w.Logf("request %d of %s.%s: less than %s of the claim remains: not signed", r.ID, r.PartnerID, r.ApplicationID, SignBound)
		return nil
	}
	if err != nil {
		return err
	}
	c, err := w.PKI.Sign(sctx, r, csr)
	if c.Serial != "" {
		// The serial is committed before anything else is done with the certificate.
		if serr := w.Tables.Signed(ctx, signing, c.Serial); serr != nil {
			return errors.Join(err, serr)
		}
	}
	var refused *RefusedError
	switch {
	case errors.As(err, &refused):
		return w.refuse(ctx, r, refused.Error(), false)
	case err != nil:
		return err
	}
	if err := w.Tables.Issue(ctx, r, signing, c); err != nil {
		if errors.Is(err, ErrClaimLost) {
			w.Logf("request %d of %s.%s: the claim ran out before serial %s was recorded: it is not answered, and no client row holds it, so it is honoured nowhere",
				r.ID, r.PartnerID, r.ApplicationID, c.Serial)
			return nil
		}
		return err
	}
	w.Logf("request %d of %s.%s: issued serial %s, valid until %s", r.ID, r.PartnerID, r.ApplicationID,
		c.Serial, c.NotAfter.Format(time.RFC3339))
	return nil
}

func (w *Worker) refuse(ctx context.Context, r Request, msg string, erase bool) error {
	if err := w.Tables.Refuse(ctx, r, msg, erase); err != nil {
		if errors.Is(err, ErrClaimLost) {
			w.Logf("request %d of %s.%s: the claim ran out before the refusal was recorded", r.ID, r.PartnerID, r.ApplicationID)
			return nil
		}
		return err
	}
	w.Logf("request %d of %s.%s: refused: %s", r.ID, r.PartnerID, r.ApplicationID, msg)
	return nil
}

// Run runs a full pass at once, a pass over the clients whenever the definitions or a
// PartnerClient object change, and a pass over the requests whenever wake receives, until ctx
// ends. Nothing is looked at on a period: the only timers are the end of the first lease on a
// pending request (a request claimed by a registrar that stopped is claimed again then) and
// RetryAfter once a pass failed. The first pass re-asserts the objects from the rows, so a
// registrar that starts, in any region, refills an emptied namespace.
func (w *Worker) Run(ctx context.Context, wake <-chan struct{}) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var changed <-chan struct{}
	clients, requests := true, true
	for {
		failed := false
		if clients {
			changed = w.Definitions.Changed()
			if err := w.Clients(ctx, w.Definitions.Current()); err != nil {
				w.Logf("clients: %v", err)
				failed = true
			}
		}
		if requests {
			if err := w.Requests(ctx); err != nil {
				w.Logf("certificate requests: %v", err)
				failed = true
			}
		}
		clients, requests = false, false
		w.arm(ctx, timer, failed)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			clients, requests = true, true
		case <-wake:
			requests = true
		case <-changed:
			clients = true
		case <-w.Objects.Events():
			clients = true
		}
	}
}

// arm sets the timer of Run: to RetryAfter after a failed pass, or sooner when the first lease
// on a pending request ends sooner; to the end of that lease otherwise; and stops it when no
// pending request is held and nothing failed.
func (w *Worker) arm(ctx context.Context, timer *time.Timer, failed bool) {
	left, ok, err := w.Tables.Held(ctx)
	if err != nil {
		w.Logf("certificate requests: %v", err)
		failed = true
	}
	switch {
	case failed && (!ok || left > RetryAfter):
		timer.Reset(RetryAfter)
	case ok:
		timer.Reset(left)
	default:
		timer.Stop()
	}
}
