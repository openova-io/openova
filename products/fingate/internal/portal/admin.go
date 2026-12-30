package portal

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/fingate/internal/definitions"
	"github.com/openova-io/openova/products/fingate/internal/token"
)

// AdminRoles are the realm roles that open the bank-admin screens. They are the platform's own
// privileged roles (rbacAssignPrivilegedRoles in
// products/catalyst/bootstrap/api/internal/handler/rbac_assign.go): the admin's token must also
// pass the platform's Application update route, which is where an approval is committed.
var AdminRoles = []string{"application-admin", "catalyst-admin", "catalyst-owner"}

// MaxListed is the most requests and dead deliveries one admin screen lists, newest first.
const MaxListed = 200

// AdminConfig names the bp-fingate Application the bank-admin screens change and the stores they
// read. The screens commit approvals and pins themselves, through the portal's own origin: the
// portal passes each read of the committed document and each write to the platform's Application
// route with the admin's token. An approval is recorded first and committed after; the decline of a
// request whose entry is committed removes the entry first and is recorded only after the removal.
type AdminConfig struct {
	PlatformURL string // the platform console's address, which serves the Application route
	Sovereign   string
	Application string // the bp-fingate Application whose parameters hold the partners
	Namespace   string
	Decisions   Decisions
	Deliveries  Deliveries
}

// Decisions keeps the bank's decisions on the onboarding requests.
type Decisions interface {
	// All returns the latest MaxListed requests of every submitter, newest first.
	All(ctx context.Context) ([]AdminRequest, error)
	// Decide records state (approved or declined) on a submitted request. A request that already
	// holds state is left as it is and is no error; one that holds the other state is a *StateError.
	Decide(ctx context.Context, id int64, state, by string) error
}

// Deliveries reads and replays the delivery log the relay keeps.
type Deliveries interface {
	// Dead returns the latest MaxListed dead deliveries, newest first.
	Dead(ctx context.Context) ([]Delivery, error)
	// Replay makes a dead delivery pending again, for one more attempt now.
	Replay(ctx context.Context, id string) error
}

// ErrUnknown is the error of a request or a delivery the stores do not hold.
var ErrUnknown = errors.New("not held")

// ErrNoLog is the error of a delivery log that does not exist: the relay has not created it.
var ErrNoLog = errors.New("the delivery log does not exist yet: the relay that keeps it is not installed")

// StateError is the error of a request or a delivery that is not in the state the change needs.
type StateError struct{ State string }

func (e *StateError) Error() string { return "the state is " + e.State }

// AdminRequest is one onboarding request as the bank admin sees it.
type AdminRequest struct {
	Request
	SubmittedBy string         `json:"submittedBy"`
	DecidedBy   string         `json:"decidedBy"`
	Entry       map[string]any `json:"entry,omitempty"`   // the partner entry an approval commits
	Pin         *Pin           `json:"pin,omitempty"`     // the issued certificate an approved request may pin
	Problem     string         `json:"problem,omitempty"` // why the entry or the pin cannot be shown
}

// Pin is a certificate as the definitions pin it.
type Pin struct {
	SHA256   string `json:"sha256"`
	NotAfter string `json:"notAfter"`
}

// Delivery is one dead delivery of the relay's log.
type Delivery struct {
	ID         string    `json:"id"`
	OutboxID   string    `json:"outboxId"`
	Type       string    `json:"type"`
	ClientID   string    `json:"clientId"`
	Attempt    int       `json:"attempt"`
	StatusCode *int      `json:"statusCode"` // nil: the last attempt got no answer
	At         time.Time `json:"at"`
}

func (s *server) adminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /portal/v1/admin/config", s.adminOnly(s.adminConfig))
	mux.HandleFunc("GET /portal/v1/admin/application", s.adminOnly(s.application))
	mux.HandleFunc("PUT /portal/v1/admin/application", s.adminOnly(s.application))
	mux.HandleFunc("GET /portal/v1/admin/requests", s.adminOnly(s.adminRequests))
	mux.HandleFunc("POST /portal/v1/admin/requests/{id}/decision", s.adminOnly(s.decide))
	mux.HandleFunc("GET /portal/v1/admin/deliveries", s.adminOnly(s.deadDeliveries))
	mux.HandleFunc("POST /portal/v1/admin/deliveries/{id}/replay", s.adminOnly(s.replay))
}

// adminOnly passes only signed-in users who hold one of AdminRoles, and only when the portal names
// the Application the screens change and holds both stores.
func (s *server) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	refusal := "the user holds none of the realm roles " + strings.Join(AdminRoles, ", ")
	return s.holding(AdminRoles, refusal, func(w http.ResponseWriter, r *http.Request) {
		a := s.cfg.Admin
		if a.PlatformURL == "" || a.Sovereign == "" || a.Application == "" || a.Namespace == "" ||
			a.Decisions == nil || a.Deliveries == nil {
			fail(w, http.StatusServiceUnavailable,
				"the bank-admin screens are not configured: the portal names no platform address, Sovereign, Application or namespace")
			return
		}
		next(w, r)
	})
}

func (s *server) adminConfig(w http.ResponseWriter, _ *http.Request) {
	a := s.cfg.Admin
	reply(w, http.StatusOK, map[string]string{"platformUrl": a.PlatformURL, "sovereign": a.Sovereign,
		"application": a.Application, "namespace": a.Namespace})
}

// MaxApplication is the largest Application document the portal passes between the screens and the
// platform: its parameters hold every partner of the bank.
const MaxApplication = 1 << 20

// platform is the client of the portal's calls to the platform's Application route.
var platform = &http.Client{Timeout: 30 * time.Second}

// application passes the screens' read and write of the bp-fingate Application to the platform's
// Application route, so the browser calls only the portal's own origin. The read is the committed
// one (committed=true): the Application's file in Git, its blob as the ETag, which the write carries
// as If-Match. The admin's token, If-Match and the body go to the platform as they came; its status,
// ETag and body come back as they are.
func (s *server) application(w http.ResponseWriter, r *http.Request) {
	a := s.cfg.Admin
	target := strings.TrimRight(a.PlatformURL, "/") + "/api/v1/sovereigns/" + url.PathEscape(a.Sovereign) +
		"/applications/" + url.PathEscape(a.Application) + "?namespace=" + url.QueryEscape(a.Namespace)
	var body io.Reader
	if r.Method == http.MethodGet {
		target += "&committed=true"
	} else {
		body = http.MaxBytesReader(w, r.Body, MaxApplication)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "the platform address cannot be called: "+err.Error())
		return
	}
	for _, k := range []string{"Authorization", "If-Match", "Content-Type"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	res, err := platform.Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "the platform cannot be reached now; try again shortly")
		return
	}
	defer func() { _ = res.Body.Close() }()
	for _, k := range []string{"Content-Type", "ETag"} {
		if v := res.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(res.Body, MaxApplication))
}

func (s *server) adminRequests(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Admin.Decisions.All(r.Context())
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "the requests cannot be read now; try again shortly")
		return
	}
	if list == nil {
		list = []AdminRequest{}
	}
	for i := range list {
		var problems []string
		entry, problem := entryOf(list[i].Application)
		list[i].Entry = entry
		if problem != "" {
			problems = append(problems, problem)
		}
		if g := list[i].Registrar; list[i].State == "approved" && g != nil && g.Certificate == "issued" {
			pin, problem := pinOf(g.CertificatePEM)
			list[i].Pin = pin
			if problem != "" {
				problems = append(problems, problem)
			}
		}
		list[i].Problem = strings.Join(problems, "; ")
	}
	reply(w, http.StatusOK, map[string]any{"requests": list})
}

// entryOf returns the partner entry a stored submission becomes in the definitions: the keys and
// the values the definitions document holds, the state approved.
func entryOf(stored json.RawMessage) (map[string]any, string) {
	var sub Submission
	if err := json.Unmarshal(stored, &sub); err != nil {
		return nil, "the stored request cannot be read: " + err.Error()
	}
	a := sub.Application
	raw, err := yaml.Marshal(definitions.Partner{ID: sub.PartnerID, LegalName: sub.LegalName, Contacts: sub.Contacts,
		State: "approved", Applications: []definitions.Application{{ID: a.ID, ClientAuth: a.ClientAuth,
			RedirectURIs: a.RedirectURIs, Certificates: a.Certificates, Products: a.Products, Webhook: a.Webhook}}})
	if err != nil {
		return nil, "the partner entry cannot be written: " + err.Error()
	}
	var entry map[string]any
	if err := yaml.Unmarshal(raw, &entry); err != nil {
		return nil, "the partner entry cannot be written: " + err.Error()
	}
	// The document's addresses must start with https:// when present (blueprint.yaml), and the
	// structs write an address the request did not give as "": such an address is left out.
	apps, _ := entry["applications"].([]any)
	for _, app := range apps {
		m, _ := app.(map[string]any)
		for _, k := range []string{"jwksUri", "webhook"} {
			if m[k] == "" {
				delete(m, k)
			}
		}
	}
	return entry, ""
}

// pinOf returns the pin of an issued certificate.
func pinOf(text string) (*Pin, string) {
	b, _ := pem.Decode([]byte(text))
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, "the issued certificate is not a PEM CERTIFICATE block"
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, "the issued certificate cannot be read: " + err.Error()
	}
	return &Pin{SHA256: token.Thumbprint(cert.Raw), NotAfter: cert.NotAfter.UTC().Format(time.DateOnly)}, ""
}

func (s *server) decide(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		fail(w, http.StatusNotFound, fmt.Sprintf("the portal holds no request %q", r.PathValue("id")))
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	var d struct {
		State string `json:"state"`
	}
	if err := dec.Decode(&d); err != nil || dec.More() || (d.State != "approved" && d.State != "declined") {
		fail(w, http.StatusBadRequest, `the decision is {"state": "approved"} or {"state": "declined"}`)
		return
	}
	var held *StateError
	switch err := s.cfg.Admin.Decisions.Decide(r.Context(), id, d.State, r.Context().Value(subjectKey{}).(string)); {
	case errors.Is(err, ErrUnknown):
		fail(w, http.StatusNotFound, fmt.Sprintf("the portal holds no request %d", id))
	case errors.As(err, &held):
		fail(w, http.StatusConflict, "the request is already "+held.State)
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "the decision cannot be recorded now; try again shortly")
	default:
		reply(w, http.StatusOK, map[string]any{"id": id, "state": d.State})
	}
}

func (s *server) deadDeliveries(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Admin.Deliveries.Dead(r.Context())
	switch {
	case errors.Is(err, ErrNoLog):
		fail(w, http.StatusServiceUnavailable, ErrNoLog.Error())
		return
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "the delivery log cannot be read now; try again shortly")
		return
	}
	if list == nil {
		list = []Delivery{}
	}
	reply(w, http.StatusOK, map[string]any{"deliveries": list})
}

func (s *server) replay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var held *StateError
	switch err := s.cfg.Admin.Deliveries.Replay(r.Context(), id); {
	case errors.Is(err, ErrUnknown):
		fail(w, http.StatusNotFound, fmt.Sprintf("the delivery log holds no delivery %q", id))
	case errors.As(err, &held):
		fail(w, http.StatusConflict, "the delivery is "+held.State+": only a dead delivery is sent again")
	case errors.Is(err, ErrNoLog):
		fail(w, http.StatusServiceUnavailable, ErrNoLog.Error())
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "the delivery cannot be replayed now; try again shortly")
	default:
		reply(w, http.StatusOK, map[string]string{"id": id, "state": "pending"})
	}
}
