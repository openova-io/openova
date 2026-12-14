package accessintent

// dispositions.go — POST /sessions/{namespace}/{name}/findings/{findingId}/disposition
// (ACC-204): a reviewer confirms or dismisses one finding of a recorded
// session. The route checks the reviewer the way the broker checks a replay
// (a member of one of the session's reviewer groups, never its subject) and
// forwards the disposition to the broker's internal listener, which sends the
// event catalyst.access.finding_disposed.v1 and records the disposition in the
// session's status. catalyst-api writes no Git file for it: a disposition is
// status of a running object, not intent.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/util/validation"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// DispositionTokenFile is the projected service-account token, audience
// access-disposition, that catalyst-api presents to the broker; the broker
// accepts it from the one account it names (--disposition-account).
const DispositionTokenFile = "/var/run/secrets/access-disposition/token" //nolint:gosec // G101: a file path, not a credential

// Forward is the broker's internal listener the disposition route forwards to.
type Forward struct {
	URL       string       // the listener's address: CATALYST_ACCESS_BROKER_URL, the chart's http://access-controller.guacamole.svc.cluster.local:8081
	TokenFile string       // DispositionTokenFile when empty
	Client    *http.Client // a client with a 10 s timeout when nil
}

// dispositionBody is the body of POST .../disposition.
type dispositionBody struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
}

// POST /sessions/{namespace}/{name}/findings/{findingId}/disposition.
func (rt *Routes) dispose(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "session", "", "")
	if !ok {
		return
	}
	id := chi.URLParam(r, "findingId")
	if id == "" || len(id) > 128 || len(validation.IsDNS1123Subdomain(id)) > 0 {
		(&refusal{http.StatusNotFound, "finding-not-found", "no finding " + id + " in session " + ns + "/" + name}).write(w)
		return
	}
	var b dispositionBody
	if !decode(w, r, &b) {
		return
	}
	if b.Decision != "confirmed" && b.Decision != "dismissed" {
		(&refusal{http.StatusUnprocessableEntity, "decision-invalid", "decision must be confirmed or dismissed"}).write(w)
		return
	}
	if utf8.RuneCountInString(b.Comment) > 300 { // characters, as the broker and the screen count them
		(&refusal{http.StatusUnprocessableEntity, "comment-invalid", "comment must hold at most 300 characters"}).write(w)
		return
	}
	if _, err := rt.List(c.d.ClusterID, k8scache.KindAccessSession); err != nil {
		(&refusal{http.StatusNotFound, "access-not-installed", "the primary region serves no accesssession: " + err.Error()}).write(w)
		return
	}
	o := c.d.Cache.Get(c.d.ClusterID, k8scache.KindAccessSession, ns, name)
	var s accessv1.AccessSession
	if o == nil || !c.sees(ns) || typed(o, &s) != nil {
		(&refusal{http.StatusNotFound, "session-not-found", "no session " + ns + "/" + name}).write(w)
		return
	}
	if ref := reviewerOf(auth.ClaimsFromContext(r.Context()), c.who.email, &s); ref != nil {
		ref.write(w)
		return
	}
	var f *accessv1.ReviewFinding
	if rv := s.Status.Review; rv != nil { // a session not reviewed yet has no finding
		for i := range rv.Findings {
			if rv.Findings[i].ID == id {
				f = &rv.Findings[i]
			}
		}
	}
	switch {
	case f == nil:
		(&refusal{http.StatusNotFound, "finding-not-found", "no finding " + id + " in session " + ns + "/" + name}).write(w)
		return
	case f.Disposition != nil:
		(&refusal{http.StatusConflict, "disposed", "the finding was " + f.Disposition.Decision + " by " + f.Disposition.By + " already"}).write(w)
		return
	}
	if ref := rt.forward(r.Context(), ns, name, id, c.who.email, b); ref != nil {
		ref.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disposition": map[string]any{"by": c.who.email, "decision": b.Decision, "comment": b.Comment}})
}

// reviewerOf refuses a caller who may not dispose a session's findings: its
// subject (own-session) and anyone in none of its reviewer groups.
func reviewerOf(claims *auth.Claims, email string, s *accessv1.AccessSession) *refusal {
	if strings.EqualFold(email, s.Spec.Subject.Email) {
		return &refusal{http.StatusForbidden, "own-session", "the subject of a session may not review it; another reviewer does"}
	}
	_, groups := s.Retention()
	for _, g := range groups {
		if claims != nil && claims.HasGroup(g) {
			return nil
		}
	}
	return &refusal{http.StatusForbidden, "not-reviewer", "only a member of the session's reviewer groups reviews it"}
}

// forward sends the disposition to the broker and maps its answer.
func (rt *Routes) forward(ctx context.Context, ns, name, id, by string, b dispositionBody) *refusal {
	unavailable := func(why string) *refusal {
		return &refusal{http.StatusServiceUnavailable, "broker-unavailable", "the access broker did not record the disposition: " + why}
	}
	fw := rt.Disposition
	if fw == nil || fw.URL == "" {
		return unavailable("its address is not configured")
	}
	path := fw.TokenFile
	if path == "" {
		path = DispositionTokenFile
	}
	tok, err := os.ReadFile(path) //nolint:gosec // the mounted token's fixed path, or a test's file
	if err != nil || strings.TrimSpace(string(tok)) == "" {
		return unavailable("no token in " + path)
	}
	body, _ := json.Marshal(map[string]string{"by": by, "decision": b.Decision, "comment": b.Comment})
	url := strings.TrimRight(fw.URL, "/") + "/internal/v1/sessions/" + ns + "/" + name + "/findings/" + id + "/disposition"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return unavailable(err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	client := fw.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return unavailable(err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	var answer struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4096)).Decode(&answer)
	switch res.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return &refusal{http.StatusNotFound, "finding-not-found", "no finding " + id + " in session " + ns + "/" + name}
	case http.StatusConflict:
		return &refusal{http.StatusConflict, "disposed", "the finding was disposed already"}
	case http.StatusForbidden:
		if answer.Error == "own-session" {
			return &refusal{http.StatusForbidden, "own-session", "the subject of a session may not review it; another reviewer does"}
		}
		return &refusal{http.StatusForbidden, "not-reviewer", "only a member of the session's reviewer groups reviews it"}
	}
	return unavailable("it answered " + res.Status)
}
