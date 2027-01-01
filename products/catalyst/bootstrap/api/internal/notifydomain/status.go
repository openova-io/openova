package notifydomain

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
)

// MailSetupServiceAccount is the TokenReview username of the mail server's
// setup Job (platform/stalwart-sovereign, installed by slot 95).
const MailSetupServiceAccount = "system:serviceaccount:platform:bp-stalwart-sovereign-setup"

// StatusAudience is the audience of the token the setup Job shows this route.
const StatusAudience = "catalyst-mail-records-status"

// StatusRoute keeps the last outcome of the OwnPublisher and serves it to the
// setup Job, which ends green only on state Published for the present version of
// the records ConfigMap. It lives in memory: after a restart it is empty until
// the first comparison, which the publisher makes at its start.
type StatusRoute struct {
	core func() (kubernetes.Interface, error)

	mu   sync.Mutex
	last OwnStatus
}

// NewStatusRoute returns the route. core gives the client of the TokenReview.
func NewStatusRoute(core func() (kubernetes.Interface, error)) *StatusRoute {
	return &StatusRoute{core: core}
}

// Report keeps s. The replaced values stay until others are replaced.
func (rt *StatusRoute) Report(s OwnStatus) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(s.Replaced) == 0 {
		s.Replaced = rt.last.Replaced
	}
	rt.last = s
}

// HandleStatus serves GET /api/v1/internal/mail-domain/records-status.
func (rt *StatusRoute) HandleStatus(w http.ResponseWriter, r *http.Request) {
	if !rt.authenticate(w, r) {
		return
	}
	rt.mu.Lock()
	s := rt.last
	rt.mu.Unlock()
	dkim := ""
	if s.DKIM {
		dkim = OwnPublished
	}
	answer(w, http.StatusOK, map[string]string{
		"dkim": dkim, "state": s.State, "reason": s.Reason, "zone": s.Zone,
		"observedResourceVersion": s.Version, "replaced": strings.Join(s.Replaced, "\n"),
	})
}

func (rt *StatusRoute) authenticate(w http.ResponseWriter, r *http.Request) bool {
	kind, bearer, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if bearer = strings.TrimSpace(bearer); bearer == "" || !strings.EqualFold(kind, "bearer") {
		refuse(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> is required")
		return false
	}
	core, err := rt.core()
	if err != nil || core == nil {
		refuse(w, http.StatusServiceUnavailable, "no-cluster-client", "the caller's token cannot be reviewed: catalyst-api has no client of its cluster")
		return false
	}
	user, err := sacaller.Validate(r.Context(), core, StatusAudience, bearer)
	if err != nil {
		refuse(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return false
	}
	if user != MailSetupServiceAccount {
		slog.Warn("mail records status: unauthorized ServiceAccount", "user", user)
		refuse(w, http.StatusForbidden, "unauthorized-sa", fmt.Sprintf("token resolved to %q, which may not read the status of the mail records", user))
		return false
	}
	return true
}

func refuse(w http.ResponseWriter, code int, reason, detail string) {
	answer(w, code, map[string]string{"error": reason, "detail": detail})
}

func answer(w http.ResponseWriter, code int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body) // the caller has gone
}
