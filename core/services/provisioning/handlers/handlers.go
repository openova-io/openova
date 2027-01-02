package handlers

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// Handler holds dependencies for provisioning HTTP handlers.
type Handler struct {
	Store *store.Store
	// Producer is the canonical event-bus surface. In production this
	// is an events.MultiPublisher wired to NATS only.
	Producer   events.BrokerPublisher
	CatalogURL string // internal URL to catalog service

	// SovereignFQDN names the Sovereign in the order block sent to
	// catalyst-api (organization_api.go).
	SovereignFQDN string

	// Pool is the installation's domain pool. The tenant.created consumer makes
	// an Organization's address in the domain the customer chose, in the
	// pool's first one when he chose none, and refuses any other: it never
	// moves an address to another domain.
	Pool orgpool.Pool

	// OrganizationAPI creates the Organization of a `tenant.created` and adds
	// the Applications of a day-2 install through catalyst-api
	// (organization_api.go). nil: nothing is created and the event is sent
	// again.
	OrganizationAPI *OrganizationAPI

	// Jobs keeps the day-2 Jobs (jobs.go). nil: Store.
	Jobs jobStore
	// after runs f once when d has passed (resumeLater). nil: time.AfterFunc.
	after func(d time.Duration, f func())
	// ready waits for the workload of one product of an install. nil:
	// waitForVclusterApp. say is told the sentence the step shows meanwhile.
	ready func(ctx context.Context, namespace, appSlug string, timeout time.Duration, say func(string)) error
	// Provisions keeps the provision records, which the launch writes
	// (launch.go) and the two provision reads read (provision_reads.go); nil
	// means Store.
	Provisions provisionStore
	// Outbox keeps the events that have to leave (outbox.go); nil means Store.
	Outbox outboxStore

	// TenantURL is the tenant service, which says who may change an
	// Organization (caller.go). Empty: orgroutes.DefaultURL.
	TenantURL string

	// BillingURL is the billing service, which says which order of an
	// Organization is paid (caller.go). Empty: DefaultBillingURL.
	BillingURL string

	// InternalReviewer says whose token a call of an internal route carries
	// (ready_applications.go). nil: each is answered 401.
	InternalReviewer tokenreview.TokenReviewer

	// ReadCluster reads a path of the Kubernetes API for the internal route.
	// nil: k8sGet.
	ReadCluster func(path string) ([]byte, error)

	// day2Cancels tracks in-flight day-2 job wait contexts so tenant.deleted
	// can preempt them (issue #99). Zero value is ready to use.
	day2Cancels day2CancelRegistry

	// unstarted holds the ids of provision rows that were inserted but whose
	// workflow did not start because the database failed (launch.go). Zero
	// value is ready to use.
	unstarted sync.Map

	// failedDeletions counts the ordered deletions that were not done
	// (failDeletion); FailedDeletionCount reads it.
	failedDeletions atomic.Uint64
	// sending holds one lock per Organization, so that its events leave in their
	// order (outbox.go). Zero value is ready to use.
	sending sync.Map
	// Wake asks RunOutbox for one more look at the outbox. Whoever learns that
	// the broker or the store is back gives it a notice (main.go).
	Wake Wake
	// held says that a waiting event could not be sent (outbox.go).
	held atomic.Bool
	// pauses holds how long the events of an Organization wait after a refusal,
	// and retryAfter is the first pause (outbox_pause.go). Zero: outboxRetry.
	pauses     pauses
	retryAfter time.Duration
	// retrying says that a look is on its way after the store did not answer, and
	// unread counts how often that was so since it last did (outbox.go).
	retrying atomic.Bool
	unread   atomic.Int32
	// oldest is the last answer to how long an event waits (outbox_age.go).
	oldest oldest
	// forgetAfter is when RunOutbox removes finished records for the first time
	// (forget.go). Zero: forgetFirst.
	forgetAfter time.Duration
	// alone says that no earlier version runs beside this process any more
	// (markEarlier).
	alone atomic.Bool
	// unkept holds the ends the store has not taken yet (outbox.go).
	unkept unkept
}

// startRequest is the JSON body of a start: the order the caller has paid.
type startRequest struct {
	TenantID  string   `json:"tenant_id"`
	OrderID   string   `json:"order_id"`
	PlanID    string   `json:"plan_id"`
	Apps      []string `json:"apps"`
	Subdomain string   `json:"subdomain"`
}

// Start launches the paid order of the caller's own Organization. The tenant
// service says who may ask and at which address the Organization lives, billing
// says which order is paid and what was bought (caller.go): the plan and the
// applications of the body are not read for the launch.
func (h *Handler) Start(w http.ResponseWriter, r *http.Request) {
	var req startRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if req.TenantID == "" || req.OrderID == "" || req.PlanID == "" {
		respond.Error(w, http.StatusBadRequest, "tenant_id, order_id, and plan_id are required")
		return
	}

	slug, refusal := h.callerOrganization(r, req.TenantID, req.Subdomain)
	if refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}
	paid, refusal := h.paidOrderOf(r, req.TenantID, req.OrderID)
	if refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}

	provision, err := h.startProvisioning(r.Context(), req.TenantID, paid.OrderID, paid.Cart.PlanID, paid.Cart.Apps, slug, "")
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to start provisioning")
		return
	}

	respond.JSON(w, http.StatusCreated, provision)
}

// ApplyAppInstall is the HTTP equivalent of the tenant.app_install_requested
// event. The tenant service calls this directly after persisting tenant.Apps,
// with the signed-in User's bearer token. Only an owner or admin of the
// Organization changes it, and its slug is the tenant service's, never the
// body's (callerOrganization, caller.go). Returns 202 and runs the change in
// a goroutine on the same Job as the event (keyed by idempotency_key), so a
// change catalyst-api answers transiently stays open for the event's
// redelivery (runDay2Job).
func (h *Handler) ApplyAppInstall(w http.ResponseWriter, r *http.Request) {
	h.applyAppChange(w, r, h.runInstallJob)
}

// ApplyAppUninstall is the HTTP twin of ApplyAppInstall for uninstall.
func (h *Handler) ApplyAppUninstall(w http.ResponseWriter, r *http.Request) {
	h.applyAppChange(w, r, h.runUninstallJob)
}

func (h *Handler) applyAppChange(w http.ResponseWriter, r *http.Request, run func(context.Context, appChangeData) error) {
	var data appChangeData
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	slug, refusal := h.callerOrganization(r, data.TenantID, data.TenantSlug)
	if refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}
	if strings.TrimSpace(data.IdempotencyKey) == "" {
		respond.Error(w, http.StatusBadRequest, "idempotency_key is required")
		return
	}
	data.TenantSlug = slug
	go func() {
		if err := run(context.Background(), data); err != nil {
			slog.Warn("day-2 change (http): left to the event's redelivery", "tenant", data.TenantSlug, "app", data.AppSlug, "error", err)
		}
	}()
	respond.JSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// List returns all provisions with pagination (admin endpoint): the records of
// every Organization, so only for the superadmin role.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	if middleware.RoleFromContext(r.Context()) != "superadmin" {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}
	offsetStr := r.URL.Query().Get("offset")
	limitStr := r.URL.Query().Get("limit")

	offset := 0
	limit := 50

	if offsetStr != "" {
		if v, err := strconv.Atoi(offsetStr); err == nil && v >= 0 {
			offset = v
		}
	}
	if limitStr != "" {
		if v, err := strconv.Atoi(limitStr); err == nil && v > 0 && v <= 100 {
			limit = v
		}
	}

	provisions, err := h.Store.ListProvisions(r.Context(), offset, limit)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list provisions")
		return
	}
	respond.OK(w, provisions)
}

// --- catalog resolution helpers ---

// catalogAppResp mirrors the /catalog/apps response shape we care about.
// DependencyIDs is the resolved canonical-ID view of Dependencies that the
// catalog service computes once per request (see #89). Keying provisioning
// logic by ID lets us drop the slug↔ID translation maps that used to live
// here and in computePurgeRetention — the two services now agree on a single
// identifier kind.
type catalogAppResp struct {
	ID            string   `json:"id"`
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Dependencies  []string `json:"dependencies"`   // slugs (admin-friendly)
	DependencyIDs []string `json:"dependency_ids"` // canonical UUIDs — preferred
}

// fetchCatalogApps is the single place we call GET /catalog/apps. Every
// translation helper (name lookup, slug lookup, dependency walk) derives
// from the same response so we don't fan out N requests on a single event.
// Returns (nil, false) on any non-success so callers can fall back cleanly
// without duplicating the error-handling boilerplate.
func (h *Handler) fetchCatalogApps(ctx context.Context) ([]catalogAppResp, bool) {
	if h.CatalogURL == "" {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.CatalogURL+"/catalog/apps", nil)
	if err != nil {
		return nil, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return nil, false
	}
	var apps []catalogAppResp
	if err := json.NewDecoder(resp.Body).Decode(&apps); err != nil {
		return nil, false
	}
	return apps, true
}

// resolveAppNames fetches app names from the catalog service, keyed by ID.
func (h *Handler) resolveAppNames(ctx context.Context) map[string]string {
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		return nil
	}
	m := make(map[string]string, len(apps))
	for _, a := range apps {
		m[a.ID] = a.Name
	}
	return m
}

// resolveAppSlugs resolves app UUIDs to slugs via the catalog.
//
// # The pass-through is load-bearing, and so is telling you when it fired (#5910)
//
// Callers may legitimately pass values that are ALREADY slugs, so an id absent
// from the catalog map is returned unchanged rather than dropped. That is
// correct and must stay.
//
// What was wrong is that the pass-through made two very different situations
// byte-identical downstream:
//
//   - a real slug the catalog simply did not enumerate — fine; and
//   - an id that resolves to NOTHING anywhere — a purchase that is about to
//     evaporate.
//
// Because the returned slice is always len(appIDs), the CART COUNT survives
// either way. That is why UAT row 95 showed `Apps (1)` at checkout, the
// Organization reported state=done, and no Application ever existed: every
// count-based check along the path was satisfied.
//
// The unresolvable value then names no product that installs as an
// Application (applicationOfProduct), so nothing is installed for it.
//
// This does not change the resolution behaviour (dropping the app would trade a
// silent failure for a different silent failure, and guessing a slug would be
// worse). It makes the unresolvable case OBSERVABLE, which is the one thing
// nothing downstream can do — by the time the value leaves this function the
// evidence that it never resolved is gone.
func (h *Handler) resolveAppSlugs(ctx context.Context, appIDs []string) []string {
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		// Wholesale pass-through. If any of these are UUIDs rather than slugs,
		// every one of them is about to render as an unappliable husk.
		unknown := make([]string, 0, len(appIDs))
		for _, id := range appIDs {
			if _, known := applicationOfProduct[id]; !known {
				unknown = append(unknown, id)
			}
		}
		if len(unknown) > 0 {
			slog.Error("resolveAppSlugs: catalog unreachable AND these ids name no product that installs "+
				"as an Application — nothing is installed for them (#5910, UAT row 95). "+
				"The cart count still matches, so nothing downstream will report this.",
				"unresolved", unknown, "total", len(appIDs))
		}
		return appIDs
	}
	idToSlug := make(map[string]string, len(apps))
	for _, a := range apps {
		idToSlug[a.ID] = a.Slug
	}
	slugs := make([]string, len(appIDs))
	unresolved := make([]string, 0)
	for i, id := range appIDs {
		if slug, ok := idToSlug[id]; ok {
			slugs[i] = slug
			continue
		}
		// Not a catalog id. Legitimate ONLY if it is already a known app slug.
		slugs[i] = id // fallback to ID — see the doc comment
		if _, known := applicationOfProduct[id]; !known {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) > 0 {
		slog.Error("resolveAppSlugs: id resolved to neither a catalog app NOR a product that installs "+
			"as an Application — nothing is installed for it (#5910, UAT row 95). Cart count is "+
			"unaffected, so no count-based check will catch this.",
			"unresolved", unresolved, "total", len(appIDs), "catalog_apps", len(apps))
	}
	return slugs
}

// resolveAppDependencies returns the catalog-defined dependency slugs for the
// given app slugs. These are installed alongside the user-selected apps
// (e.g. WordPress → mysql). The existing NeedsDB mechanism in gitops still
// handles DB creation; this surface is here so the UI can show what's being
// installed and future non-DB deps can use the same path.
//
// #89: uses the shared fetchCatalogApps helper instead of re-implementing
// the request + decode. Output keyed by slug because the caller
// (startProvisioning) names provisioning steps by slug.
func (h *Handler) resolveAppDependencies(ctx context.Context, appSlugs []string) map[string][]string {
	deps := make(map[string][]string, len(appSlugs))
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		return deps
	}
	bySlug := make(map[string][]string, len(apps))
	for _, a := range apps {
		bySlug[a.Slug] = a.Dependencies
	}
	for _, slug := range appSlugs {
		if d := bySlug[slug]; len(d) > 0 {
			deps[slug] = d
		}
	}
	return deps
}

// appDisplayName returns a human-readable name for an app.
func appDisplayName(names map[string]string, id string) string {
	if names != nil {
		if n, ok := names[id]; ok {
			return n
		}
	}
	if len(id) > 8 {
		return fmt.Sprintf("app-%s", id[:8])
	}
	return id
}

// --- K8s API helpers for monitoring deployment status ---

// waitForDeployment polls the K8s API until the deployment has at least one
// ready replica or the timeout expires.
func (h *Handler) waitForDeployment(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ready, err := h.checkDeploymentReady(namespace, name)
		if err == nil && ready {
			return nil
		}
		time.Sleep(10 * time.Second)
	}
	return fmt.Errorf("deployment %s/%s not ready after %s", namespace, name, timeout)
}

// waitForAnyPod waits until at least one pod is Running in the namespace.
func (h *Handler) waitForAnyPod(ctx context.Context, namespace string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		running, err := h.checkAnyPodRunning(namespace)
		if err == nil && running {
			return nil
		}
		time.Sleep(10 * time.Second)
	}
	return fmt.Errorf("no running pods in %s after %s", namespace, timeout)
}

// checkDeploymentReady uses the in-cluster K8s API to check deployment readiness.
func (h *Handler) checkDeploymentReady(namespace, name string) (bool, error) {
	body, err := h.k8sGet(fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", namespace, name))
	if err != nil {
		return false, err
	}
	var dep struct {
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &dep); err != nil {
		return false, err
	}
	return dep.Status.ReadyReplicas > 0, nil
}

// checkAnyPodRunning checks if any pod in the namespace is Running.
func (h *Handler) checkAnyPodRunning(namespace string) (bool, error) {
	body, err := h.k8sGet(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace))
	if err != nil {
		return false, err
	}
	var podList struct {
		Items []struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &podList); err != nil {
		return false, err
	}
	for _, pod := range podList.Items {
		if pod.Status.Phase == "Running" {
			return true, nil
		}
	}
	return false, nil
}

// waitForVclusterDNS waits for the synced kube-dns service that the
// vcluster's syncer creates (named kube-dns-x-kube-system-x-vcluster) in the
// host NS, for up to 150 seconds. Returns nil once it is there, an error when
// it is still missing. Issue #103.
//
// Why this matters: without kube-dns synced, pods inside the vcluster stay
// Pending with "waiting for DNS service IP" — every app install that follows
// times out at 10 min. CTL-205: this service writes no object of the cluster,
// so it no longer restarts vcluster-0 when the DNS is late; the vCluster is
// the organization-controller's.
func (h *Handler) waitForVclusterDNS(ctx context.Context, hostNS string) error {
	dnsSvc := "/api/v1/namespaces/" + hostNS + "/services/kube-dns-x-kube-system-x-vcluster"
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := h.k8sGet(dnsSvc); err == nil {
			slog.Info("vcluster dns synced", "ns", hostNS)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("kube-dns service still missing in %s after 150s", hostNS)
}

// waitForHelmRelease polls Flux's HelmRelease resource until its Ready condition
// is True or the timeout expires. Used to gate on vCluster being online.
func (h *Handler) waitForHelmRelease(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		body, err := h.k8sGet(fmt.Sprintf("/apis/helm.toolkit.fluxcd.io/v2/namespaces/%s/helmreleases/%s", namespace, name))
		if err == nil {
			var hr struct {
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
						Reason string `json:"reason"`
					} `json:"conditions"`
				} `json:"status"`
			}
			if jerr := json.Unmarshal(body, &hr); jerr == nil {
				for _, c := range hr.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
						slog.Info("helmrelease ready", "namespace", namespace, "name", name)
						return nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return fmt.Errorf("helmrelease %s/%s not ready after %s", namespace, name, timeout)
}

// applicationOfProduct names the Application each catalogue product installs
// as: catalyst-api commits it (its chart is bp-<Application>) and Flux
// installs it as a HelmRelease on the Organization's host namespace. It is the
// table of catalyst-api's organization route (internal/orgintake,
// cartProducts). A product not in the table installs nothing.
var applicationOfProduct = map[string]string{
	"wordpress":     "wordpress-tenant",
	"stalwart-mail": "stalwart-tenant",
	"agenity":       "agenity",
}

// retiredProducts are the products whose Application is retiring (AIP-181:
// the model plane of the Sovereign replaces the per-Organization gateway and
// proxy shell). They stay KNOWN while an Organization still runs them: an
// uninstall is accepted and waits as before; an install, at sign-up or day 2,
// is refused with retiredSentence and nothing is written. It is the list of
// catalyst-api's intent.RetiringApplications.
var retiredProducts = map[string]string{
	"newapi":   "newapi",
	"openclaw": "openclaw",
}

// retiredSentence is the answer to an install of a retired product; the same
// sentence as catalyst-api's intent.RetiredSentence.
const retiredSentence = "this product is retired: the model plane of the Sovereign replaces it"

// applicationOf is the Application of a product that installs or is retiring.
func applicationOf(product string) (string, bool) {
	if app, ok := applicationOfProduct[product]; ok {
		return app, true
	}
	app, ok := retiredProducts[product]
	return app, ok
}

// orgAppPodMatches is the matcher the install and uninstall waits use for the
// pod of a product in the Organization's host namespace: a native pod (the
// vCluster syncer did not write it; the label decides, since the syncer cuts
// and hashes a name longer than 63 characters) that is the workload of the
// product's Application (applicationWorkloadPod). A product without an
// Application matches nothing.
func orgAppPodMatches(podName string, labels map[string]string, product string) bool {
	if labels[vclusterManagedByLabel] != "" {
		return false
	}
	if _, synced := vclusterInnerPodName(podName); synced {
		return false
	}
	return applicationWorkloadPod(labels, product)
}

// applicationWorkloadPod reports whether a pod is the workload of the
// product's Application: it carries the chart's selector labels,
// app.kubernetes.io/name bp-<Application> and app.kubernetes.io/instance the
// release, which the application controller names <Application>-<cluster
// token>, and it is none of the other pods the release puts in the namespace.
// The name label alone is not enough: the chart's own CNPG instance, a hook
// Job, a CronJob pod and Stalwart's webmail pod carry it too, and none of them
// is evidence that the product is Ready.
func applicationWorkloadPod(labels map[string]string, product string) bool {
	app, ok := applicationOf(product)
	if !ok {
		return false
	}
	if labels["app.kubernetes.io/name"] != "bp-"+app || !strings.HasPrefix(labels["app.kubernetes.io/instance"], app+"-") {
		return false
	}
	if labels["cnpg.io/cluster"] != "" || labels["job-name"] != "" || labels["batch.kubernetes.io/job-name"] != "" {
		return false
	}
	return labels["catalyst.openova.io/component"] != "webmail"
}

// vclusterManagedByLabel is the label the vCluster syncer stamps on every pod
// it writes into the host namespace (the label the Organization's
// platform-scope Policy and fence select on, core/controllers/organization/
// internal/gitops platform_scope.go and manifests.go).
const vclusterManagedByLabel = "vcluster.loft.sh/managed-by"

// run polls. The time a product waits for the Organization's sign-in is no
// time of its own install: the install's limit starts again when it ends.
func (w appWait) run(ctx context.Context, namespace, product string) error {
	start := time.Now()
	deadline := start.Add(w.ready)
	preparing := false
	var said time.Time
	for time.Now().Before(deadline) {
		if body, err := w.get(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace)); err == nil {
			if pod := readyWorkloadPod(body, product); pod != "" {
				slog.Info("vcluster app pod ready", "namespace", namespace, "pod", pod)
				return nil
			}
		}
		if waits, known := w.preparesSignIn(namespace, product); known && waits != preparing {
			preparing = waits
			said = time.Time{}
			deadline = time.Now().Add(w.ready)
			if waits {
				deadline = start.Add(w.signIn)
			} else if w.say != nil {
				w.say("")
			}
		}
		if preparing && w.say != nil && time.Since(said) >= w.ready/2 {
			said = time.Now()
			w.say(preparingSignInSentence)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(w.pollEvery):
		}
	}
	if preparing {
		return fmt.Errorf("the sign-in of your Organization was not ready after %s, so %s is not installed yet; it installs by itself when the sign-in is ready", w.signIn, product)
	}
	return fmt.Errorf("app %s not ready in %s after %s", product, namespace, w.ready)
}

// k8sGet makes a GET request to the in-cluster Kubernetes API. Beside the review
// of an internal caller's token it is the only request this service makes to that
// API: it reads and never writes (CTL-205).
// The Organization is created through catalyst-api (organization_api.go).
func (h *Handler) k8sGet(path string) ([]byte, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in cluster")
	}

	tokenBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token")
	if err != nil {
		return nil, fmt.Errorf("read SA token: %w", err)
	}

	url := fmt.Sprintf("https://%s:%s%s", host, port, path)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tokenBytes))

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return respBody, fmt.Errorf("k8s %s %s: status %d: %s", http.MethodGet, path, resp.StatusCode, string(respBody))
	}
	return respBody, nil
}

// vclusterKubeconfigWaitTimeout bounds the funnel's wait, after the vcluster
// HelmRelease is Ready, for the Organization's kubeconfig to be held in both
// Secrets its readers use. The vCluster writes the source when it starts and
// bp-reflector copies it into flux-system on the source's own watch event, so
// the expected wait is seconds; the bound only turns a broken producer into a
// failed step instead of a silent hang.
const (
	vclusterKubeconfigWaitTimeout = 5 * time.Minute
	vclusterKubeconfigPollEvery   = 5 * time.Second
)

// waitForVClusterKubeconfig waits until `tenant-<slug>-kubeconfig` holds the
// Organization's vCluster kubeconfig in `<slug>` (read by the per-Org
// application HelmReleases, whose kubeConfig.secretRef has no namespace) and
// in flux-system (read by the apps-sync Kustomization, issue #97).
//
// The funnel only READS the two Secrets. The Organization's boundary tree
// produces them in every region (core/controllers/organization/internal/
// gitops/region_local.go): the vCluster writes `<slug>/tenant-<slug>-kubeconfig`
// itself and bp-reflector auto-reflects it into flux-system. The funnel used
// to copy `vc-vcluster` into both names with a full-object PUT; that PUT would
// strip the source's reflection opt-in, after which the reflector deletes the
// flux-system copy. So the funnel writes neither, and each Secret has one
// writer.
func (h *Handler) waitForVClusterKubeconfig(ctx context.Context, tenantSlug string) error {
	return waitForKubeconfigHeld(ctx, h.k8sGet, tenantSlug, vclusterKubeconfigWaitTimeout, vclusterKubeconfigPollEvery)
}

// waitForKubeconfigHeld polls through get (GET only) until the kubeconfig
// Secret of slug holds a kubeconfig under the data key `config` (the key every
// reader names) in `<slug>` and in flux-system. A Secret that exists without
// that key is the boundary tree's metadata-only stub before the kubeconfig is
// written, and does not count.
func waitForKubeconfigHeld(ctx context.Context, get func(path string) ([]byte, error), slug string, timeout, every time.Duration) error {
	name := vclusterKubeconfigSecretName(slug)
	deadline := time.Now().Add(timeout)
	for {
		var missing []string
		for _, ns := range []string{slug, "flux-system"} {
			body, err := get(fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", ns, name))
			if err != nil || !secretHoldsKubeconfig(body) {
				missing = append(missing, ns)
			}
		}
		if len(missing) == 0 {
			slog.Info("vCluster kubeconfig present", "slug", slug, "secret", name)
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("secret %s holds no kubeconfig in namespace %s after %s",
				name, strings.Join(missing, ", "), timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// secretHoldsKubeconfig reports whether a Secret's JSON carries a non-empty
// data key `config`.
func secretHoldsKubeconfig(body []byte) bool {
	var s struct {
		Data map[string]string `json:"data"`
	}
	return json.Unmarshal(body, &s) == nil && s.Data["config"] != ""
}
