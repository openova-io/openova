package main

import (
	"os"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterclass"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	machineroutes "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/routes"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelsim"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
)

func registerPublicSovereign(r chi.Router, d routeDeps) {
	h := d.h
	// /api/v1/sovereign/self — Sovereign self-discovery (deployment id +
	// FQDN) used by the catalyst-ui SovereignConsoleRedirect React
	// component to map clean `/console/<page>` URLs on a Sovereign to the
	// canonical deployment-scoped `/provision/<self-id>/<page>` pages
	// that render the same byte-byte data the mothership serves at
	// /sovereign/provision/<id>/<page>.
	//
	// Outside RequireSession: the response carries only public
	// identifiers (deployment id + FQDN — both visible in URLs anyway).
	// Bypassing the session gate keeps the redirect helper usable on
	// the very first browser hit before the operator has logged in.
	// Mothership returns 404 (CATALYST_OTECH_FQDN unset) — the UI hook
	// silently falls back to URL params there. See sovereign_self.go.
	// Package sovself adds the mode, phase, source, custody, release and
	// Kubernetes version, read from the variables document at run time.
	r.Get("/api/v1/sovereign/self", d.self.Serve)

	// D16 PR F (2026-05-17 t138 bug fix): mothership POSTs each
	// secondary-region kubeconfig here at handover. No operator session
	// exists on the child yet, so there the parent proves itself with a token
	// it signed for this Sovereign and this route (internal/parentcall). On a
	// parent the caller is a region's first-boot script, and the handler
	// demands the bearer token of its deployment. A Sovereign that is a parent
	// itself takes both calls (childRegions).
	// Earlier registration inside the auth group (rg) caused mothership
	// POSTs to 401, suppressing the D16 fan-out silently. Bytes never
	// leave the chroot disk or enter logged structs (INVIOLABLE-PRINCIPLES #10).
	r.Group(func(r chi.Router) {
		fromParent := newParentCalls(d).Only(parentcall.SecondaryKubeconfig)
		r.Use(onSovereign(childRegions(d.self.Mothership, fromParent)))
		r.Post("/api/v1/sovereign/secondary-kubeconfig", h.HandleSovereignSecondaryKubeconfig)
	})
}

func registerSessionSovereign(rg chi.Router, d routeDeps) {
	// The effective cloud profile of this Sovereign (internal/providersapi).
	rg.Get("/api/v1/sovereign/cloud-profile", d.providers.Sovereign)
	// The cluster classes admitted on this Sovereign's cloud, each with the
	// features its capabilities allow (internal/clusterclass, ADR-0037).
	rg.Get("/api/v1/sovereign/cluster-classes", clusterclass.New(clusterclass.ReferenceDir, cloudprofile.DefaultDir).Sovereign)
	h := d.h
	// Sovereign Console populated views (issue #933). Read-only
	// endpoints the Console pages on console.<sov-fqdn>/console/*
	// hit to render LIVE local-cluster data (HelmReleases, Jobs,
	// catalog, nodes/namespaces/ingresses). Without these the
	// freshly-handed-over Sovereign Console renders only
	// placeholders — useless on day one.
	//
	// All four endpoints use rest.InClusterConfig + the
	// catalyst-api ServiceAccount on the Sovereign cluster, so
	// they continue to function after the Self-Sovereignty
	// Cutover (issue #792) severs every mothership-side tether.
	// On the mothership these endpoints also work (catalyst-api
	// runs in-cluster on contabo too), but the mothership
	// Console serves the per-deployment endpoints instead — the
	// /api/v1/sovereign/* surface is the customer-side Console's
	// data plane.
	rg.Get("/api/v1/sovereign/status", h.HandleSovereignStatus)
	rg.Get("/api/v1/sovereign/jobs", h.HandleSovereignJobs)
	rg.Get("/api/v1/sovereign/apps", h.HandleSovereignApps)
	rg.Get("/api/v1/sovereign/cloud", h.HandleSovereignCloud)
	// PATCH /api/v1/sovereign/apps/{slug}/publish — operator-admin
	// toggle to publish/unpublish a SaaS app on this Sovereign's
	// marketplace. Replaces the deleted /catalog page (PR #1058);
	// chip lives on each AppsPage card, proxies to the in-cluster
	// Organization catalog service.
	rg.Patch("/api/v1/sovereign/apps/{slug}/publish", h.HandleSovereignAppPublish)

	// EPIC-3 (#1098) — Sovereign-prefix RBAC access-matrix surface
	// (TBD-F4 / C6-007). Chroot-friendly mirror of
	// /api/v1/sovereigns/{id}/rbac/access-matrix; the id is resolved
	// server-side from SOVEREIGN_FQDN + the catalyst_session cookie
	// (same chain as HandleSovereignSelf). Same query-param filters
	// and response shape as the per-deployment endpoint, so the
	// AccessMatrixPage in the chroot can call this path without
	// first round-tripping to /sovereign/self.
	rg.With(orgaccess.RequireGrantAdmin).Get("/api/v1/sovereign/rbac/matrix", h.HandleSovereignRBACMatrix)

	// C6-006 / #1739 — Sovereign-prefix RBAC assign surface. Same
	// wire contract as /api/v1/sovereigns/{id}/rbac/assign but the
	// active deployment id is resolved server-side from
	// SOVEREIGN_FQDN + the catalyst_session cookie (mirrors
	// HandleSovereignRBACMatrix one line above). The Sovereign
	// Console's Members UI hits this seam directly so it doesn't
	// have to round-trip /sovereign/self → /sovereigns/{id}/rbac/assign
	// per click; without it every chroot-side assign 404'd or
	// stamped a generic 500 `rbac-assign-failed: resource not
	// found` when the FE constructed the path with an empty id.
	rg.Post("/api/v1/sovereign/rbac/assign", h.HandleSovereignRBACAssign)

	// TBD-E16 — Sovereign-prefix UserAccess listing. Chroot-friendly
	// mirror of /api/v1/deployments/{depId}/admin/user-access; the
	// depId is resolved server-side from SOVEREIGN_FQDN +
	// catalyst_session cookie (same chain as HandleSovereignSelf).
	// Operator-side smoke probes / external monitors can hit a
	// single stable URL without first round-tripping
	// /sovereign/self. Same response shape as the per-deployment
	// endpoint (userAccessListResponse).
	rg.With(orgaccess.RequireGrantAdmin).Get("/api/v1/sovereign/users", h.HandleSovereignUsers)

	// Self-Sovereignty Cutover (issue #792 — parent epic #790). The
	// post-handover step that severs a Sovereign's remaining
	// tethers to the openova-io mothership: harbor-prewarm,
	// registry-pivot DaemonSet, upstream-flip, ownership-pivot,
	// parent-release, and an egress-block self-test.
	// PodSpec ConfigMaps are shipped by bp-self-sovereign-cutover
	// (issue #791); catalyst-api creates the actual Jobs.
	// Operator-admin gating is provided by RequireSession above —
	// only authenticated console operators can fire this.
	rg.Post("/api/v1/sovereign/cutover/start", h.HandleCutoverStart)
	rg.Get("/api/v1/sovereign/cutover/status", h.HandleCutoverStatus)
	rg.Get("/api/v1/sovereign/cutover/events", h.HandleCutoverEvents)
	// The Sovereign's cloud key (ADR-0060): owner only, and no answer holds the key.
	// The PUT under /cutover is its first address and leaves with the next release.
	cloudKey := newCloudKeyRoute(d.log, handler.OwnerKeyDeps(h), d.providers.SovereignProfile)
	rg.Get("/api/v1/sovereign/cloud-key", cloudKey.Read)
	rg.Put("/api/v1/sovereign/cloud-key", cloudKey.Put)
	rg.Post("/api/v1/sovereign/cloud-key/check", cloudKey.Check)
	rg.Post("/api/v1/sovereign/cloud-key/shared", cloudKey.MarkShared)
	rg.Post("/api/v1/sovereign/cloud-key/unused", cloudKey.MarkUnused)
	rg.Put("/api/v1/sovereign/cutover/own-cloud-key", cloudKey.Put)
	// What the Sovereign found when it last planned each of its clouds: owner only.
	rg.Get("/api/v1/sovereign/cloud-watch", newCloudWatch(d.log).Get)
	rg.Post("/api/v1/sovereign/cutover/way-back", handler.WayBackRoute(h).Post)
	// Release delivery after cutover (#7922): a sovereign-admin asks for a later
	// release candidate; one Job merges it into every region's main, prewarms
	// what it pins with step 03, then fast-forwards main. See internal/lifecycle.
	// Its version form sets the release keys of every region's variables
	// document by one commit (SOV-520).
	release := newReleaseRoute(d.log, os.Getenv)
	rg.Put("/api/v1/sovereign/release", release.Request)
	rg.Get("/api/v1/sovereign/release", release.Status)
	// A kit key of the variables document, set by one commit to the regions'
	// documents (SOV-760). See internal/lifecycle/kitkeys.go.
	kitKeys := newKitKeysRoute(d.log, os.Getenv)
	rg.Put("/api/v1/sovereign/kit-keys/{key}", kitKeys.Put)
	// The Kubernetes version, K3S_VERSION of every region's variables document,
	// set by one commit; the upgrade Plans of bp-system-upgrade-controller read
	// it (SOV-720). See internal/lifecycle/kubernetes_version.go.
	kubeVersion := newKubernetesVersionRoute(d.log, os.Getenv)
	rg.Put("/api/v1/sovereign/kubernetes/version", kubeVersion.Put)
	// The maintenance window of the base Workspace, opened and closed by one
	// commit to the regions' files (SOV-740). See internal/lifecycle/window.go.
	window := newWindowRoute(d.log, os.Getenv)
	rg.Post("/api/v1/sovereign/infrastructure/base/window", window.Open)
	rg.Delete("/api/v1/sovereign/infrastructure/base/window", window.Close)
	// A region added to this Sovereign by one commit to every region's files
	// and the new region's folder (SOV-970). See internal/lifecycle/regions.go.
	rg.Post("/api/v1/sovereign/infrastructure/regions", newRegionsRoute(d.log, os.Getenv, d.providers.SovereignProfile).Add)
	// The kit's rings switched off: the key RINGS_DISABLED_JSON and the kit's
	// delete patches, by one commit to every region (SOV-765). See
	// internal/lifecycle/rings.go.
	rg.Put("/api/v1/sovereign/rings", newRingsRoute(d.log, os.Getenv).Put)
	// An additional node pool of the primary region, added, scaled and
	// removed by one commit to its file (SOV-710). See internal/lifecycle/pools.go.
	pools := newPoolsRoute(d.log, os.Getenv)
	rg.Get("/api/v1/sovereign/pools", pools.List)
	rg.Put("/api/v1/sovereign/pools/{region}/{name}", pools.Put)
	rg.Delete("/api/v1/sovereign/pools/{region}/{name}", pools.Delete)
	// The image catalogue of the virtual machines (INF-250), changed by one
	// commit to every region's file. See internal/machines/routes.
	machineroutes.Register(rg, d.log, h.K8sCache, os.Getenv, intentGitConfig)
	// Request, approve and cancel a patch run of the machines (INF-455),
	// each write recorded in the audit stream first. See internal/machines/routes.
	runs := machineroutes.RegisterRuns(rg, d.log, h.K8sCache, os.Getenv, h.AuditBus())
	machineroutes.RegisterAdoption(rg, d.log, h.K8sCache, os.Getenv, h.AuditBus(), orgIntakeApps.deps)
	// Set and remove the machine operations policies (INF-490): each a commit
	// of the object's file to every region folder of the fleet repository,
	// an add refused while a region cluster still holds the name.
	machineroutes.RegisterIntent(rg, d.log, newMachineIntentDeps(h.K8sCache, os.Getenv), h.K8sCache)
	// Enrol a discovered machine (INF-460): the one-time credential is stored
	// in OpenBao only and erased when the run is over. See internal/machines/routes.
	machineroutes.RegisterEnrol(rg, runs, modelkeys.NewBao(os.Getenv("CATALYST_OPENBAO_ADDR")))
	// The simulation credential of Axon (AIP-160): stored in OpenBao only, read
	// back as the stored version and Axon's state. See internal/modelsim.
	simulation := modelsim.New(d.log, os.Getenv("CATALYST_OPENBAO_ADDR"))
	rg.Put("/api/v1/sovereign/simulation-credential", simulation.Put)
	rg.Get("/api/v1/sovereign/simulation-credential", simulation.Status)

	// Multi-domain Sovereign — admin "Add another parent domain" flow
	// + live DNS propagation status panel (issue #829, parent #825).
	// LIST returns the operator's parent-domain pool (primary +
	// org-pool entries). POST queues a new domain through the
	// NS-flip → PowerDNS-zone-create → cert-issue pipeline. Per
	// issue #827 (this PR) the zone-create step now invokes the
	// real PowerDNS REST API via internal/powerdns.Client when the
	// catalyst-api Pod has CATALYST_POWERDNS_API_URL +
	// CATALYST_POWERDNS_API_KEY wired (Sovereign-side); otherwise
	// the call falls back to the stub no-op so contabo-side
	// installs stay green.
	// /propagation fans out to 5 public DNS resolvers via Go's
	// net.Resolver and reports per-resolver convergence so the
	// operator can see the gTLD 48h NS TTL window settle.
	rg.Get("/api/v1/sovereign/parent-domains", h.ListParentDomains)
	rg.Post("/api/v1/sovereign/parent-domains", h.AddParentDomain)
	rg.Delete("/api/v1/sovereign/parent-domains/{name}", h.DeleteParentDomain)
	rg.Get("/api/v1/sovereign/parent-domains/{name}/propagation", h.GetPropagation)
	// D16 secondary-kubeconfig moved OUT of auth group in PR F
	// (2026-05-17). Now at top-level r.Post (alongside
	// /api/v1/internal/deployments/import) so mothership handover
	// POSTs aren't 401'd before any operator session exists.
}
