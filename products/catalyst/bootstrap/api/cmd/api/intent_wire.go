package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providersapi"
)

// intentWatchUser is the subject under which the watches of package intent
// subscribe to the informer cache.
const intentWatchUser = "system:catalyst-api:intent"

// intentCache adapts the informer cache to intent.ObjectCache. It reads
// the cache only; it never calls the API server. Each kind is subscribed to
// once, on its first Watch, and the subscription stays open: closing a
// subscription of the cache while it sends an event is a data race, so the
// adapter fans the events out to its own watchers instead.
type intentCache struct {
	f    *k8scache.Factory
	mu   sync.Mutex
	hubs map[string]*intentHub // by the cache's kind name
}

// intentHub holds the watchers of one kind.
type intentHub struct {
	next int
	subs map[int]intentSub
}

type intentSub struct {
	cluster string
	ch      chan intent.CacheEvent
}

var (
	_ intent.ObjectCache  = (*intentCache)(nil)
	_ agentproject.Lister = (*intentCache)(nil)
)

func newIntentCache(f *k8scache.Factory) *intentCache {
	return &intentCache{f: f, hubs: map[string]*intentHub{}}
}

// Get returns the cached object of one kind with this namespace and name
// in one cluster, or nil.
func (c *intentCache) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	items, _, err := c.f.List(clusterID, kind, nil)
	if err != nil {
		return nil
	}
	for _, it := range items {
		if it.GetNamespace() == namespace && it.GetName() == name {
			return it
		}
	}
	return nil
}

// List returns the cached objects of one kind in namespace, or in every
// namespace for ""; an error before the kind has synced.
func (c *intentCache) List(clusterID, kind, namespace string) ([]*unstructured.Unstructured, error) {
	if !c.f.Synced()[clusterID][kind] {
		return nil, fmt.Errorf("the informer cache of kind %s has not synced", kind)
	}
	items, _, err := c.f.List(clusterID, kind, nil)
	return slices.DeleteFunc(items, func(o *unstructured.Unstructured) bool {
		return namespace != "" && o.GetNamespace() != namespace
	}), err
}

// Regions returns the clusters of the other regions of clusterID's
// installation: the cache reads them under <clusterID>-<region>.
func (c *intentCache) Regions(clusterID string) []string {
	return slices.DeleteFunc(c.f.Clusters(), func(id string) bool { return !strings.HasPrefix(id, clusterID+"-") })
}

// Watch delivers the later events of one kind in one cluster until cancel
// is called; cancel closes the channel. When the channel is full, the
// oldest event is dropped, as the cache does for its own subscribers.
func (c *intentCache) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
	name := k8scache.CanonicalKindName(kind)
	if k, ok := c.f.Registry().Get(kind); ok {
		name = k8scache.CanonicalKindName(k.Name)
	}
	c.mu.Lock()
	h, ok := c.hubs[name]
	if !ok {
		h = &intentHub{subs: map[int]intentSub{}}
		c.hubs[name] = h
		src, _ := c.f.Subscribe(intentWatchUser, map[string]struct{}{name: {}})
		go c.pump(h, src)
	}
	id := h.next
	h.next++
	ch := make(chan intent.CacheEvent, 16)
	h.subs[id] = intentSub{cluster: clusterID, ch: ch}
	c.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			delete(h.subs, id)
			close(ch)
		})
	}
}

// pump hands every event of one kind to the watchers of its cluster.
func (c *intentCache) pump(h *intentHub, src <-chan k8scache.Event) {
	for ev := range src {
		ce := intent.CacheEvent{Type: string(ev.Type), Object: ev.Object}
		c.mu.Lock()
		for _, s := range h.subs {
			if s.cluster != ev.Cluster {
				continue
			}
			select {
			case s.ch <- ce:
			default:
				select {
				case <-s.ch:
				default:
				}
				select {
				case s.ch <- ce:
				default:
				}
			}
		}
		c.mu.Unlock()
	}
}

// intentGitConfig is the configuration of the commit library: the Gitea
// URL (CATALYST_GITEA_URL), the token of each robot read from OpenBao at
// run time (CATALYST_OPENBAO_ADDR, intent.RobotTokens), and the robot
// e-mail domain robots.<SOVEREIGN_FQDN>. The committer of a commit is the
// robot its scope names.
func intentGitConfig(getenv func(string) string) (gitwrite.Config, error) {
	base := strings.TrimSpace(getenv("CATALYST_GITEA_URL"))
	bao := strings.TrimSpace(getenv("CATALYST_OPENBAO_ADDR"))
	fqdn := strings.TrimSpace(getenv("SOVEREIGN_FQDN"))
	if base == "" || bao == "" || fqdn == "" {
		return gitwrite.Config{}, errors.New("intent: CATALYST_GITEA_URL, CATALYST_OPENBAO_ADDR and SOVEREIGN_FQDN are required")
	}
	tokens := intent.NewRobotTokens(bao)
	tokens.TokenFile = robotTokenFile
	return gitwrite.Config{BaseURL: base, Tokens: tokens, RobotDomain: "robots." + fqdn}, nil
}

// robotTokenFile is the projected service-account token the robot tokens
// log in to OpenBao with, intent.RobotTokenFile; a test of this package
// that commits through the library points it at a file of its own.
var robotTokenFile = intent.RobotTokenFile

// newIntentDeps builds the dependencies of package intent. clusterID is the
// cache's identifier of the cluster that applies the intent; getenv reads
// the environment (os.Getenv in production). CATALYST_INTENT_SYNC_WAIT is a
// Go duration above zero, default 15s. The model-key routes call it through
// intentOnce (modelkeys_wire.go).
func newIntentDeps(f *k8scache.Factory, clusterID string, getenv func(string) string) (intent.Deps, error) {
	if f == nil || clusterID == "" {
		return intent.Deps{}, errors.New("intent: the informer cache and its cluster identifier are required")
	}
	cfg, err := intentGitConfig(getenv)
	if err != nil {
		return intent.Deps{}, err
	}
	wait := intent.DefaultSyncWait
	if v := strings.TrimSpace(getenv("CATALYST_INTENT_SYNC_WAIT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return intent.Deps{}, fmt.Errorf("intent: CATALYST_INTENT_SYNC_WAIT=%q is not a duration above zero", v)
		}
		wait = d
	}
	w, err := gitwrite.New(cfg)
	if err != nil {
		return intent.Deps{}, err
	}
	domains := []string{}
	for _, p := range handler.LoadOrganizationParentDomainsFromEnv() {
		domains = append(domains, p.Name)
	}
	// The API's own Git access reads an Organization's repository whose robot is gone; it commits nothing.
	own, err := intent.OwnGitFromEnv(getenv)
	if err != nil {
		return intent.Deps{}, err
	}
	return intent.Deps{
		// In this Pod's own namespace: the application-controller, which asks for the records, runs there too.
		Records: &intent.ApplicationRecords{Client: jobauth.InCluster,
			Namespace: cmp.Or(strings.TrimSpace(getenv(modelkeys.InstallVaultNamespaceEnv)), "catalyst-system")},
		OwnGit:        own,
		Git:           w,
		Cache:         newIntentCache(f),
		ClusterID:     clusterID,
		ParentDomains: domains,
		FQDN:          strings.TrimSpace(getenv("SOVEREIGN_FQDN")),
		SyncWait:      wait,
		// The flavors a virtual machine may take are the cloud profile's of role virtual-machine.
		MachineFlavors: providersapi.New(cloudprofile.DefaultDir, providersapi.FromCluster(jobauth.InCluster)).MachineFlavors,
		Everywhere:     everywhere(f, clusterID),
	}, nil
}

// everywhere is intent.Deps.Everywhere over the caches of f: the cluster clusterID and its regions, which the cache
// names <clusterID>-<region>. A region whose cache has not synced the kind is an error, never an empty answer. A
// cluster that has no definition of an optional kind holds none of it; the cached definitions say whether it has one.
func everywhere(f *k8scache.Factory, clusterID string) func(kind, namespace string) ([]*unstructured.Unstructured, error) {
	return func(kind, namespace string) ([]*unstructured.Unstructured, error) {
		name, definition := k8scache.CanonicalKindName(kind), ""
		if k, ok := f.Registry().Get(kind); ok {
			name = k8scache.CanonicalKindName(k.Name)
			if k.Optional {
				definition = k.GVR.Resource + "." + k.GVR.Group
			}
		}
		synced, found := f.Synced(), false
		var out []*unstructured.Unstructured
		for _, id := range f.Clusters() {
			if id != clusterID && !strings.HasPrefix(id, clusterID+"-") {
				continue
			}
			found = true
			if !synced[id][name] {
				if definition != "" && synced[id][k8scache.KindCustomResourceDefinition] {
					defs, _, err := f.List(id, k8scache.KindCustomResourceDefinition, nil)
					if err != nil {
						return nil, err
					}
					if !slices.ContainsFunc(defs, func(o *unstructured.Unstructured) bool { return o.GetName() == definition }) {
						continue
					}
				}
				return nil, fmt.Errorf("the informer cache of %s has not synced %s", id, name)
			}
			items, _, err := f.List(id, kind, nil)
			if err != nil {
				return nil, err
			}
			for _, it := range items {
				if it.GetNamespace() == namespace {
					out = append(out, it)
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("the informer cache holds no cluster %s", clusterID)
		}
		return out, nil
	}
}

// entitlementRedeliver is how long a decision event that is not committed
// waits before the stream delivers it again; a test of this package lowers it.
var entitlementRedeliver = 30 * time.Second

// startEntitlementConsumer starts, with CATALYST_NATS_URL set, the consumer
// that commits every decision the billing engine publishes on
// intent.EntitlementSubject (runEntitlementConsumer), with the dependencies
// of the Organization routes as orgIntakeIntent hands them over (until
// setK8sCache sets them, a decision waits on the stream); its refusals go to
// bus. Without the URL it logs why, starts nothing and returns false.
// registerPublicInternal calls it once, when main() builds the router;
// getenv reads the environment (os.Getenv in production).
func startEntitlementConsumer(ctx context.Context, log *slog.Logger, getenv func(string) string, bus *audit.Bus) bool {
	url := strings.TrimSpace(getenv("CATALYST_NATS_URL"))
	if url == "" {
		log.Warn("entitlement: CATALYST_NATS_URL is empty; no decision the billing engine publishes is committed")
		return false
	}
	go runEntitlementConsumer(ctx, log, url, orgIntakeIntent.deps, entitlementAudit(bus), entitlementRedeliver)
	return true
}

// runEntitlementConsumer runs intent.ConsumeEntitlementDecisions on the bus
// at url until ctx ends, a decision it does not commit coming again after
// redeliver, and starts it again after a failure, with the waits of the offer
// consumer.
func runEntitlementConsumer(ctx context.Context, log *slog.Logger, url string, deps func(context.Context) (intent.Deps, error), refused intent.EntitlementRefused, redeliver time.Duration) {
	nc, err := nats.Connect(url, append(natsbus.SignIn(), nats.Name(intent.EntitlementDurable), nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectWait(2*time.Second))...)
	if err != nil {
		log.Error("entitlement: the decision consumer cannot connect to the bus", "err", err)
		return
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		log.Error("entitlement: the decision consumer has no JetStream", "err", err)
		return
	}
	log.Info("entitlement: the decision consumer started", "subject", intent.EntitlementSubject, "durable", intent.EntitlementDurable)
	wait := offerRetryFirst
	for {
		err := intent.ConsumeEntitlementDecisions(ctx, js, deps, log, refused, redeliver)
		if ctx.Err() != nil {
			return
		}
		log.Warn("entitlement: the decision consumer stopped; it starts again", "wait", wait.String(), "err", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if wait *= 2; wait > offerRetryMax {
			wait = offerRetryMax
		}
	}
}

// entitlementAudit publishes the refusal of a decision event on the audit
// bus; with no bus the consumer's log line is the only record.
func entitlementAudit(bus *audit.Bus) intent.EntitlementRefused {
	return func(ctx context.Context, id, reason string) {
		if bus != nil {
			bus.Publish(ctx, audit.Event{AuditType: "entitlement-decision-refused", Actor: "catalyst-api", Result: "error", Detail: "decision event " + id + ": " + reason})
		}
	}
}
