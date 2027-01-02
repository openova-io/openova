package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// defaultDeploymentsDir is the deployment store's directory when
// CATALYST_DEPLOYMENTS_DIR is unset: the default of handler.New, which
// restores the records from it (the chart sets the variable).
const defaultDeploymentsDir = "/var/lib/catalyst/deployments"

// storeRecords reads the deployment store for the network registry (#7938).
type storeRecords struct{ st *store.Store }

// registryRecord is what the registry reads of a store record: id, status,
// owner and the request as the handler restores it (fromRecord), whose regions
// give the deployment's provider groups.
func registryRecord(rec store.Record) lifecycle.DeploymentRecord {
	return lifecycle.DeploymentRecord{ID: rec.ID, Status: rec.Status, OwnerEmail: rec.OwnerEmail, Request: rec.Request.ToProvisionerRequest()}
}

func (s storeRecords) Load(id string) (lifecycle.DeploymentRecord, error) {
	rec, err := s.st.Load(id)
	return registryRecord(rec), err
}

func (s storeRecords) LoadAll() ([]lifecycle.DeploymentRecord, error) {
	recs, err := s.st.LoadAll(nil)
	out := make([]lifecycle.DeploymentRecord, 0, len(recs))
	for _, rec := range recs {
		out = append(out, registryRecord(rec))
	}
	return out, err
}

// newNetworkRegistry gives the network registry the parent's deployment
// store (opened once, at first use), the cluster cache of h and the OpenTofu
// work directory of the provisioner.
func newNetworkRegistry(log *slog.Logger, h *handler.Handler) *lifecycle.NetworkRegistry {
	var once sync.Once
	var records lifecycle.DeploymentRecords
	var openErr error
	return &lifecycle.NetworkRegistry{
		Log: log,
		Records: func() (lifecycle.DeploymentRecords, error) {
			once.Do(func() {
				dir := os.Getenv("CATALYST_DEPLOYMENTS_DIR")
				if dir == "" {
					dir = defaultDeploymentsDir
				}
				st, err := store.New(dir)
				records, openErr = storeRecords{st: st}, err
			})
			return records, openErr
		},
		Clusters: func() lifecycle.Clusters {
			if f := h.K8sCache(); f != nil {
				return f
			}
			return nil
		},
		StateDir: func() string { return provisioner.New().WorkDir },
		Accepted: func(r *http.Request, id string) {
			handler.RecordRetryCall(h, nil, id, retrycall.RouteNetworkRegistry, "network registry of the hand-over", r)
		},
	}
}

// setK8sCache wires the cluster cache into the handler, then starts the
// network registry's start pass: from here on the parent holds both its
// restored records and the cache (#7938). It also opens the Application
// routes to Git and adopts the existing Applications once the cache has
// synced, on the process context main starts the factory with (CTL-162),
// and does the same for the Organization routes and the live Organizations
// with the same intent dependencies (CTL-180). With them it starts the
// writer of the Environment files (CTL-182) and, once the control plane is
// committed, the registration of the platform's own Applications (CTL-650),
// and it does the same for the
// access routes and the live grants (CTL-210), which end the sessions of the
// person whose grant changes (record ended) and whose dependencies also
// commit the owner's grant at start (runBakeTimeOwnerSeed), which is retried
// until it succeeds or srv begins to shut down (SOV-658). Last, it
// commits the console sidebar a sovereign-admin saved in the cluster before its
// route committed to Git (CTL-222).
func setK8sCache(srv *http.Server, log *slog.Logger, h *handler.Handler, ended *endedsessions.Record, standing *auth.Standing, f *k8scache.Factory, sar *k8scache.SARCache, userHeader string) {
	h.SetK8sCache(f, sar, userHeader)
	go newNetworkRegistry(log, h).ReconcileReady(context.Background())
	apps := newApplicationIntent(log, f, os.Getenv)
	h.SetApplicationIntent(agentproject.HoldFile(apps.get))
	orgIntakeApps.set(apps.get)
	sched := newScheduleIntent(log, f, apps.deps)
	h.SetScheduleIntent(sched.get)
	go sched.start(context.Background())
	go apps.start(context.Background())
	orgs := newOrganizationIntent(log, f, apps.deps)
	h.SetOrganizationIntent(orgs.get)
	orgIntakeIntent.set(orgs.get)
	go orgs.start(context.Background())
	envs := newEnvironmentIntent(log, f, apps.deps, handler.ControlPlaneIntent, os.Getenv("CLOUD_PROVIDER"))
	controlPlaneDone := make(chan struct{})
	envs.controlPlaneDone = controlPlaneDone
	go envs.start(context.Background())
	go newPlatformApplications(log, f, apps.deps, handler.PlatformApplications, controlPlaneDone).start(context.Background())
	access := newAccessIntent(log, f, endingSessions(apps.deps, ended, standing))
	h.SetAccessIntent(access.get)
	go access.start(context.Background())
	standing.Resume(ended)
	serverCtx, stop := context.WithCancel(context.Background())
	srv.RegisterOnShutdown(stop)
	go runBakeTimeOwnerSeed(serverCtx, log, access.get)
	sidebar := newSettingAdoption(log, f, apps.deps, intent.ConsoleSidebar)
	go func() { _ = sidebar.run(context.Background(), settingRetryFirst, settingRetryMax) }()
}
