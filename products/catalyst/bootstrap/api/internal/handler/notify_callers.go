// notify_callers.go — a child Sovereign becomes a caller of this Sovereign's
// notification service (ADR-0044). The service trusts a child by the public
// signing keys of the child's clusters; this console reads them with the
// kubeconfig each region sends once, and registers them.
//
// The registration never holds up the kubeconfig PUT: one loop per deployment
// repeats it until the service has it. The state is the stored kubeconfigs, so
// after a restart StartNotificationCallers puts the same registration again.
package handler

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

const (
	envNotifyOfferDomain  = "NOTIFY_OFFER_DOMAIN"
	notifyPrimaryCluster  = "primary"
	notifyRegisterTimeout = time.Minute
	// notifyRegisterTries bounds one loop to about two hours. A child that
	// cannot be read for that long is registered by the route or at the next
	// start of this API.
	notifyRegisterTries = 60
	notifyRemoveTries   = 5
)

var (
	errNotifyNoKubeconfig = errors.New("no kubeconfig of this Sovereign is stored here")
	errNotifyGone         = errors.New("the deployment is wiped or released")
)

// notifyRetryDelay is the pause after the try-th failure: 5 seconds, doubled up
// to 2 minutes, with a fifth of jitter. A test shortens it.
var notifyRetryDelay = func(try int) time.Duration {
	d := 2 * time.Minute
	if try < 5 {
		d = 5 * time.Second << try
	}
	return d - d/10 + rand.N(d/5) //nolint:gosec // the spread of a repeat, no secret
}

// notifyJWKS reads the published signing keys of the cluster behind a
// kubeconfig file. A test replaces it: a fake clientset has no raw request.
var notifyJWKS = func(ctx context.Context, h *Handler, path string) ([]byte, error) {
	cs, err := h.clientsetFromKubeconfigPath(path)
	if err != nil {
		return nil, err
	}
	return cs.Discovery().RESTClient().Get().AbsPath("/openid/v1/jwks").DoRaw(ctx)
}

// NotifyDomainRecords returns the records of the sender domain this Sovereign
// offers to its children, as names with their final dot. Package notifydomain
// sets it from the records document of the mail server.
var NotifyDomainRecords func(ctx context.Context, domain string) ([]powerdns.RRSet, error)

// notifyRuns holds the running registration loops. The value says that a
// kubeconfig came in after the loop last read the regions.
type notifyRuns struct {
	mu  sync.Mutex
	run map[*Deployment]bool
}

var notifyRegistrations = notifyRuns{run: map[*Deployment]bool{}}

// begin reports whether the caller starts the loop of dep; a loop that runs is
// told to go round once more instead.
func (n *notifyRuns) begin(dep *Deployment) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, running := n.run[dep]
	n.run[dep] = running
	return !running
}

// end reports whether the loop of dep may stop.
func (n *notifyRuns) end(dep *Deployment) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.run[dep] {
		n.run[dep] = false
		return false
	}
	delete(n.run, dep)
	return true
}

// registerNotifyCaller starts the registration of dep and returns at once. On a
// Sovereign without a notification service it does nothing.
func (h *Handler) registerNotifyCaller(dep *Deployment) {
	if notifycallers.FromEnv(os.Getenv) == nil || h.chrootServesDeployment(dep) || !notifyRegistrations.begin(dep) {
		return
	}
	go func() {
		for {
			h.registerNotifyCallerUntilDone(dep)
			if notifyRegistrations.end(dep) {
				return
			}
		}
	}()
}

func (h *Handler) registerNotifyCallerUntilDone(dep *Deployment) {
	for try := 0; ; try++ {
		clusters, err := h.putNotifyCaller(context.Background(), dep)
		switch {
		case err == nil:
			h.log.Info("notification caller registered", "id", dep.ID, "clusters", clusters)
			return
		case errors.Is(err, errNotifyGone), errors.Is(err, errNotifyNoKubeconfig):
			return
		case try+1 >= notifyRegisterTries:
			h.log.Error("notification caller not registered; repeat it with POST /api/v1/deployments/{id}/notification-caller",
				"id", dep.ID, "tries", try+1, "err", err)
			return
		}
		h.log.Warn("notification caller not registered yet", "id", dep.ID, "try", try+1, "err", err)
		time.Sleep(notifyRetryDelay(try))
	}
}

// putNotifyCaller reads the keys of every region and puts the whole set. The
// set is all or nothing: the service replaces the keys it holds, so a set
// without a region that did not answer would lock that region out.
func (h *Handler) putNotifyCaller(ctx context.Context, dep *Deployment) ([]string, error) {
	client := notifycallers.FromEnv(os.Getenv)
	if client == nil {
		return nil, fmt.Errorf("%s is not set", notifycallers.EnvURL)
	}
	if notifyCallerGone(dep) {
		return nil, errNotifyGone
	}
	ctx, cancel := context.WithTimeout(ctx, notifyRegisterTimeout)
	defer cancel()
	paths := h.notifyKubeconfigs(dep)
	if len(paths) == 0 {
		return nil, errNotifyNoKubeconfig
	}
	clusters := make([]string, 0, len(paths))
	for cluster := range paths {
		clusters = append(clusters, cluster)
	}
	sort.Strings(clusters)
	reg := notifycallers.Registration{DisplayName: dep.Request.SovereignFQDN, Subject: notifycallers.Subject}
	for _, cluster := range clusters {
		document, err := notifyJWKS(ctx, h, paths[cluster])
		if err != nil {
			return nil, fmt.Errorf("signing keys of cluster %s: %w", cluster, err)
		}
		keys, err := notifycallers.KeysOf(cluster, document)
		if err != nil {
			return nil, err
		}
		reg.Keys = append(reg.Keys, keys...)
	}
	if err := client.Put(ctx, dep.ID, reg); err != nil {
		return nil, err
	}
	// A wipe that began meanwhile removed the caller before this PUT made it.
	if notifyCallerGone(dep) {
		h.removeNotifyCaller(dep.ID)
		return nil, errNotifyGone
	}
	return clusters, nil
}

func notifyCallerGone(dep *Deployment) bool {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.wipeInFlight || dep.Status == "wiping" || dep.Status == "wiped" || dep.Status == lifecycle.StatusReleased
}

// notifyKubeconfigs finds the stored kubeconfig of each region: the recorded
// ones and those on disk, which a restart leaves.
func (h *Handler) notifyKubeconfigs(dep *Deployment) map[string]string {
	paths := map[string]string{}
	dep.mu.Lock()
	for region, path := range dep.secondaryKubeconfigPaths {
		paths[region] = path
	}
	dep.mu.Unlock()
	for _, region := range onDiskSecondaryKubeconfigKeys(h.kubeconfigsDir, dep.ID) {
		if _, ok := paths[region]; !ok {
			paths[region] = filepath.Join(h.kubeconfigsDir, dep.ID+"-"+region+".yaml")
		}
	}
	if path, ok := h.resolvePrimaryKubeconfigPath(dep); ok {
		paths[notifyPrimaryCluster] = path
	}
	return paths
}

// removeNotifyCaller takes the child's right to send away and returns at once.
// A failure is logged with the route that removes the caller by hand; it never
// stops the wipe.
func (h *Handler) removeNotifyCaller(id string) {
	client := notifycallers.FromEnv(os.Getenv)
	if client == nil {
		return
	}
	go func() {
		for try := 0; ; try++ {
			err := client.Delete(context.Background(), id)
			if err == nil {
				h.log.Info("notification caller removed", "id", id)
				return
			}
			if try+1 >= notifyRemoveTries {
				h.log.Error("notification caller not removed; remove it with DELETE /v1/callers/{id} of the notification service",
					"id", id, "tries", try+1, "err", err)
				return
			}
			time.Sleep(notifyRetryDelay(try))
		}
	}()
}

// RegisterNotificationCaller serves
// POST /api/v1/deployments/{id}/notification-caller for a sovereign-admin: it
// reads the keys of every region again and puts the whole set. It writes
// nothing on the child and may be repeated.
func (h *Handler) RegisterNotificationCaller(w http.ResponseWriter, r *http.Request) {
	if !callerIsSovereignAdmin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": "only a sovereign-admin registers a notification caller"})
		return
	}
	id := chi.URLParam(r, "id")
	val, ok := h.deployments.Load(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not-found", "message": "no such deployment"})
		return
	}
	dep := val.(*Deployment)
	if refuseReleased(w, dep) {
		return
	}
	if notifycallers.FromEnv(os.Getenv) == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable", "message": "this Sovereign runs no notification service"})
		return
	}
	clusters, err := h.putNotifyCaller(r.Context(), dep)
	switch {
	case errors.Is(err, errNotifyGone):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "wiped", "message": "the deployment is wiped"})
	case errors.Is(err, errNotifyNoKubeconfig):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no-kubeconfig",
			"message": errNotifyNoKubeconfig.Error() + ": put the public keys of its clusters with PUT /v1/callers/" + id + " of the notification service"})
	case err != nil:
		h.log.Error("notification caller not registered", "id", id, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "not-registered",
			"message": "the keys of a cluster could not be read or the notification service did not take them; the log of this API names the cause"})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "clusters": clusters})
	}
}

// StartNotificationCallers registers every child whose kubeconfig is stored
// here, and publishes the sender domain when this Sovereign offers one. main
// calls it once, after the options of the handler are set.
func (h *Handler) StartNotificationCallers(ctx context.Context) {
	h.deployments.Range(func(_, val any) bool {
		if dep, ok := val.(*Deployment); ok {
			h.registerNotifyCaller(dep)
		}
		return true
	})
	domain := strings.TrimSpace(os.Getenv(envNotifyOfferDomain))
	if domain == "" {
		return
	}
	go func() {
		for try := 0; ; try++ {
			err := h.publishNotifyDomain(ctx, domain)
			if err == nil || ctx.Err() != nil {
				return
			}
			h.log.Warn("notification domain not published yet", "domain", domain, "try", try+1, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(notifyRetryDelay(try)):
			}
		}
	}()
}

// publishNotifyDomain writes the records of the offered sender domain into the
// zone that holds it. Without a DNS client it says so and offers nothing: a
// repeat cannot change that.
func (h *Handler) publishNotifyDomain(ctx context.Context, domain string) error {
	if h.powerdnsZoneClient == nil || NotifyDomainRecords == nil {
		h.log.Error("notification domain not offered: this API has no DNS client or no source of the records", "domain", domain)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, notifyRegisterTimeout)
	defer cancel()
	records, err := NotifyDomainRecords(ctx, domain)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return errors.New("the records document is empty")
	}
	for zone := strings.TrimSuffix(domain, "."); strings.Contains(zone, "."); {
		found, err := h.powerdnsZoneClient.ZoneExists(ctx, zone)
		if err != nil {
			return err
		}
		if found {
			if err := h.powerdnsZoneClient.PatchRRSets(ctx, zone, records); err != nil {
				return err
			}
			h.log.Info("notification domain published", "domain", domain, "zone", zone, "records", len(records))
			return nil
		}
		_, zone, _ = strings.Cut(zone, ".")
	}
	return fmt.Errorf("no DNS zone here holds %s", domain)
}
