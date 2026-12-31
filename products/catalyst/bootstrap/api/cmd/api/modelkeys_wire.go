package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// intentOnce builds the dependencies of package intent for the model-key
// routes (internal/modelkeys, AIP-270) on the first call that finds the
// informer cache started, and keeps them: the cache adapter holds one
// subscription per kind for the life of the process (intent_wire.go), so it
// is made once. A call before the cache has started, or one whose cache holds
// no cluster of this Sovereign, returns an error and keeps nothing. On a control
// plane that is no Sovereign the error is modelkeys.ErrNoRegistry: the chart
// renders CATALYST_OPENBAO_ADDR empty exactly there (global.sovereignFQDN is
// not set), and SOVEREIGN_FQDN is empty too. One of the two alone is a fault of
// the settings of a Sovereign and stays the error of intentGitConfig.
type intentOnce struct {
	mu      sync.Mutex
	deps    *intent.Deps
	factory func() *k8scache.Factory
	getenv  func(string) string
}

func (o *intentOnce) get() (intent.Deps, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.deps != nil {
		return *o.deps, nil
	}
	if strings.TrimSpace(o.getenv("CATALYST_OPENBAO_ADDR")) == "" && strings.TrimSpace(o.getenv("SOVEREIGN_FQDN")) == "" {
		return intent.Deps{}, modelkeys.ErrNoRegistry
	}
	f := o.factory()
	if f == nil {
		return intent.Deps{}, errors.New("intent: the informer cache is not started")
	}
	ids := f.Scope("").Clusters()
	id := intentClusterID(ids, o.getenv)
	if self := strings.TrimSpace(o.getenv("CATALYST_SELF_DEPLOYMENT_ID")); id == "" && self != "" {
		return intent.Deps{}, fmt.Errorf("intent: the informer cache holds no cluster %q (CATALYST_SELF_DEPLOYMENT_ID); it holds %v", self, ids)
	}
	if id == "" {
		return intent.Deps{}, fmt.Errorf("intent: none of the clusters %v of the informer cache is this Sovereign's own", ids)
	}
	d, err := newIntentDeps(f, id, o.getenv)
	if err != nil {
		return intent.Deps{}, err
	}
	o.deps = &d
	return d, nil
}

// intentClusterID is the cache's identifier of this Sovereign's own cluster,
// the writer region that applies the intent. When CATALYST_SELF_DEPLOYMENT_ID
// is set, it is that identifier if the cache holds it and "" if not: a
// stamped identifier the cache lacks is refused (intent-not-configured), never
// replaced by a guess. When it is not set, it is "sovereign-<SOVEREIGN_FQDN>"
// if the cache holds it: the identifier k8scache.buildChrootClusterRef gives
// the in-cluster primary of a Sovereign with no stamped identifier, whose
// other regions keep their "<depID>-<region>" identifiers, so that no single
// root exists. Otherwise it is the one identifier that is not another one's
// "<id>-" child (a Sovereign's cache holds its own cluster and the
// "<id>-<region>" clusters of its other regions; the rule of
// orgConsoleTLSSelfDeploymentID in internal/handler/org_console_tls.go), and
// "" when there is no such single identifier.
func intentClusterID(ids []string, getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("CATALYST_SELF_DEPLOYMENT_ID")); v != "" {
		for _, id := range ids {
			if id == v {
				return v
			}
		}
		return ""
	}
	if fqdn := strings.TrimSpace(getenv("SOVEREIGN_FQDN")); fqdn != "" {
		for _, id := range ids {
			if id == "sovereign-"+fqdn {
				return id
			}
		}
	}
	roots := []string{}
	for _, id := range ids {
		child := false
		for _, p := range ids {
			child = child || (p != id && strings.HasPrefix(id, p+"-"))
		}
		if !child {
			roots = append(roots, id)
		}
	}
	if len(roots) != 1 {
		return ""
	}
	return roots[0]
}
