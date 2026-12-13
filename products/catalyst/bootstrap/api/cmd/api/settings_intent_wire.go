package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// settingAdoption commits a setting a sovereign-admin saved before its route
// committed to Git (CTL-222): the ConfigMap of the setting as the cluster
// holds it becomes the file of the setting once, when there is no file yet
// (intent.AdoptSetting). Until then the ConfigMap stays as it is: Flux never
// applied it, so it never prunes it.
type settingAdoption struct {
	setting intent.Setting
	deps    func() (intent.Deps, error)
	synced  func(clusterID, kind string) bool
	// get reads the ConfigMap of the setting on cluster clusterID; nil, nil
	// when there is none. The cache strips the data of a ConfigMap, so the
	// read goes through the cluster's own client.
	get func(ctx context.Context, clusterID string) (*unstructured.Unstructured, error)
	log *slog.Logger
}

// The waits between the tries of an adoption: the first after the first
// failed try, then doubled, at most settingRetryMax.
const (
	settingRetryFirst = 5 * time.Second
	settingRetryMax   = 5 * time.Minute
)

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// newSettingAdoption builds the adoption of the setting s over the informer
// cache f, with the intent dependencies deps (those of the Application
// routes).
func newSettingAdoption(log *slog.Logger, f *k8scache.Factory, deps func() (intent.Deps, error), s intent.Setting) *settingAdoption {
	return &settingAdoption{
		setting: s,
		deps:    deps,
		synced:  func(clusterID, kind string) bool { return f.Synced()[clusterID][kind] },
		get: func(ctx context.Context, clusterID string) (*unstructured.Unstructured, error) {
			dyn, err := f.DynamicClientFor(clusterID)
			if err != nil {
				return nil, err
			}
			ns := s.Namespace
			if ns == "" {
				ns = intent.SettingsNamespace
			}
			obj, err := dyn.Resource(configMapGVR).Namespace(ns).Get(ctx, s.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return obj, err
		},
		log: log,
	}
}

// run adopts the setting once the dependencies are there and the informer of
// ConfigMaps of their cluster has synced. A failed try is logged and tried
// again after the wait, which doubles from first up to maxWait, until it
// succeeds. It returns nil then; the error at once when no new try can change
// it (a refusal before any call to Git); and ctx.Err() when ctx ends first.
func (a *settingAdoption) run(ctx context.Context, first, maxWait time.Duration) error {
	ready := func() bool {
		d, err := a.deps()
		return err == nil && a.synced(d.ClusterID, "configmap")
	}
	if !cache.WaitForCacheSync(ctx.Done(), ready) {
		return ctx.Err()
	}
	for wait := first; ; {
		d, err := a.deps()
		var live *unstructured.Unstructured
		if err == nil {
			live, err = a.get(ctx, d.ClusterID)
		}
		var committed bool
		if err == nil {
			committed, err = intent.AdoptSetting(ctx, d, a.setting, live)
		}
		if err == nil {
			a.log.Info("setting intent: the setting is in Git", "file", a.setting.File, "adopted", committed)
			return nil
		}
		if errors.Is(err, intent.ErrInvalid) || errors.Is(err, gitwrite.ErrInvalid) || errors.Is(err, gitwrite.ErrForbiddenPath) {
			a.log.Error("setting intent: the live setting cannot be committed; it stays as the cluster holds it", "file", a.setting.File, "err", err)
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.log.Warn("setting intent: not adopted yet; trying again", "file", a.setting.File, "wait", wait.String(), "err", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if wait *= 2; wait > maxWait {
			wait = maxWait
		}
	}
}
