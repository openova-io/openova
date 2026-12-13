package main

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/accessintent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// newAccessIntentRoutes builds the routes of access targets and grants
// (ACC-121) over the informer cache that factory gives (h.K8sCache in
// production), read on every call: the router is built before the cache
// starts. Their writes are commits through package intent (intentOnce); until
// the cache has started a call answers 503 intent-not-ready. An installation
// without the configuration of the commit library (catalyst-zero: no
// SOVEREIGN_FQDN) is intent.ErrNotConfigured, the one error the routes answer
// 404 access-not-installed; every other error of intentOnce answers 503.
func newAccessIntentRoutes(factory func() *k8scache.Factory, getenv func(string) string) *accessintent.Routes {
	once := &intentOnce{factory: factory, getenv: getenv}
	return &accessintent.Routes{
		Deps: func() (intent.Deps, error) {
			if _, err := intentGitConfig(getenv); err != nil {
				return intent.Deps{}, notConfiguredErr{err}
			}
			if factory() == nil {
				return intent.Deps{}, fmt.Errorf("%w: the informer cache is not started", intent.ErrNotReady)
			}
			return once.get()
		},
		List: func(clusterID, kind string) ([]*unstructured.Unstructured, error) {
			f := factory()
			if f == nil {
				return nil, errors.New("access: the informer cache is not started")
			}
			items, _, err := f.List(clusterID, kind, nil)
			return items, err
		},
		Synced: func(clusterID, kind string) bool {
			f := factory()
			return f != nil && f.Synced()[clusterID][kind]
		},
	}
}

// notConfiguredErr is an error of the configuration, which lasts as long as
// the configuration does, named intent.ErrNotConfigured; its text is its own.
type notConfiguredErr struct{ error }

func (e notConfiguredErr) Unwrap() error        { return e.error }
func (e notConfiguredErr) Is(target error) bool { return target == intent.ErrNotConfigured }
