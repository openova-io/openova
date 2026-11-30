// Package hooks keeps the one Gitea system webhook that pushes every commit
// of this Sovereign's Gitea to the Flux Receiver of its own cluster (CTL-130).
//
// The Receiver flux-system/sovereign-gitea
// (clusters/_template/sovereign-region/base/receiver.yaml) reconciles the
// selected Git sources when Gitea posts a push to its webhook path. Flux sets
// that path in status.webhookPath once it has read the Receiver's token. The
// reconciler of this package watches that one object; when the path is set
// it calls gitea.Client.EnsureSystemHook with the URL
// http://webhook-receiver.flux-system.svc.cluster.local<webhookPath> and the
// token. It runs at start-up (the first list of the watch) and on every
// change of the Receiver. It writes nothing to the cluster, deletes no hook
// and never polls: the Git sources keep their interval, so delivery still
// works when the hook is lost.
//
// The token is read from the Secret the Receiver itself names
// (spec.secretRef, key "token"), straight from the API server, so the hook
// and the Receiver always hold the same value. A mounted copy of the token
// cannot reach this controller: the library's copy is
// written below the value's own namespace (mounted/data/flux-system/...),
// and a pod reads only mounted/data/<its namespace>/sa/<its account>/*
// (platform/openbao/chart/templates/_config.tpl, policy workload); the
// controller runs in catalyst-system. Its ClusterRole already reads Secrets.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	// ReceiverNamespace and ReceiverName name the one Receiver of a region.
	ReceiverNamespace = "flux-system"
	ReceiverName      = "sovereign-gitea"
	// ReceiverHost is the cluster-local address of Flux's webhook receiver.
	// Each region's Gitea resolves it to its own cluster, so one hook serves
	// every region. Gitea's ALLOWED_HOST_LIST names this host
	// (platform/gitea/chart/values.yaml, section webhook).
	ReceiverHost = "http://webhook-receiver.flux-system.svc.cluster.local"
	// TokenKey is the key of the Receiver's Secret that holds the token.
	TokenKey = "token"
)

// ReceiverGVK is the Flux Receiver kind (Flux 2.4, API v1).
var ReceiverGVK = schema.GroupVersionKind{Group: "notification.toolkit.fluxcd.io", Version: "v1", Kind: "Receiver"}

// ErrNoReceiverKind is returned by SetupWithManager when the cluster serves
// no Receiver kind: Flux's notification-controller is not installed. No hook
// is kept then; commits reach Flux by the sources' interval only.
var ErrNoReceiverKind = errors.New("hooks: the cluster serves no Flux Receiver kind")

// SystemHooks is the part of gitea.Client the reconciler uses.
type SystemHooks interface {
	EnsureSystemHook(ctx context.Context, hookURL, secret string) (gitea.SystemHook, error)
}

// Reconciler keeps the Gitea system webhook of the Receiver
// flux-system/sovereign-gitea.
type Reconciler struct {
	Client  client.Client // reads the Receiver (the manager's cache)
	Secrets client.Reader // reads the Receiver's Secret from the API server (the manager's API reader)
	Gitea   SystemHooks   // an admin token's client
	Log     logr.Logger
}

// Reconcile ensures the system webhook for the Receiver of req. Another
// object, a Receiver that does not exist and one without a webhook path yet
// end with nothing done: the watch calls again when the Receiver changes.
// A Receiver that names no Secret, a missing Secret, a token that is empty
// and a refusal of Gitea return an error, so the request is retried with
// back-off.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if req.Namespace != ReceiverNamespace || req.Name != ReceiverName {
		return reconcile.Result{}, nil
	}
	rcv := receiverObject()
	if err := r.Client.Get(ctx, req.NamespacedName, rcv); err != nil {
		if apierrors.IsNotFound(err) {
			r.Log.Info("no Receiver; no system webhook is kept", "receiver", req.String())
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("hooks: read Receiver %s: %w", req, err)
	}
	path, _, _ := unstructured.NestedString(rcv.Object, "status", "webhookPath")
	if path == "" {
		r.Log.Info("the Receiver has no webhook path yet; the system webhook waits for its next change", "receiver", req.String())
		return reconcile.Result{}, nil
	}
	if !strings.HasPrefix(path, "/") {
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("hooks: Receiver %s has webhook path %q, which does not start with /", req, path))
	}
	secretName, _, _ := unstructured.NestedString(rcv.Object, "spec", "secretRef", "name")
	if secretName == "" {
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("hooks: Receiver %s names no Secret", req))
	}
	var s corev1.Secret
	key := types.NamespacedName{Namespace: ReceiverNamespace, Name: secretName}
	if err := r.Secrets.Get(ctx, key, &s); err != nil {
		return reconcile.Result{}, fmt.Errorf("hooks: read Secret %s of Receiver %s: %w", key, req, err)
	}
	token := string(s.Data[TokenKey])
	if token == "" {
		return reconcile.Result{}, fmt.Errorf("hooks: Secret %s has no value under key %q", key, TokenKey)
	}
	hook, err := r.Gitea.EnsureSystemHook(ctx, ReceiverHost+path, token)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("hooks: ensure the Gitea system webhook: %w", err)
	}
	r.Log.Info("the Gitea system webhook is in place", "id", hook.ID, "url", hook.URL, "events", hook.Events, "active", hook.Active)
	return reconcile.Result{}, nil
}

// SetupWithManager registers the reconciler with a watch on the Receiver
// kind that passes only flux-system/sovereign-gitea. It returns
// ErrNoReceiverKind, and registers nothing, when the cluster serves no
// Receiver kind: a watch on a missing kind would stop the manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := checkKind(mgr.GetRESTMapper()); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gitea-system-hook").
		For(receiverObject(), builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == ReceiverNamespace && o.GetName() == ReceiverName
		}))).
		Complete(r)
}

// checkKind returns ErrNoReceiverKind when m knows no Receiver kind of
// version v1, and any other error of m as it is.
func checkKind(m meta.RESTMapper) error {
	if _, err := m.RESTMapping(ReceiverGVK.GroupKind(), ReceiverGVK.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return fmt.Errorf("%w: %v", ErrNoReceiverKind, err)
		}
		return fmt.Errorf("hooks: look up the Receiver kind: %w", err)
	}
	return nil
}

// receiverObject is an empty Receiver, the form in which the reconciler
// reads it.
func receiverObject() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ReceiverGVK)
	return u
}
