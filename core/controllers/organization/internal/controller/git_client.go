// git_client.go: the client of a product at the Git server (SVC-638).
//
// A Blueprint that works with code declares one ConfigMap in its
// Organization's namespace, next to the one that declares its sign-in client:
//
//	metadata:
//	  labels: {git.openova.io/app-registration: "true"}
//	data:
//	  client.json: |
//	    {"name": "Workspace",
//	     "redirectUri": "https://<host>/<path>",
//	     "scopes": ["read:user", "write:repository"],
//	     "serviceAccount": "<the account that reads the id and the secret>"}
//
// This reconciler registers it at the Git server of every region as a
// confidential application (authorization code flow; the product sends the
// PKCE challenge) and writes the client's id and secret into the secret store
// of the same region, at the place that ServiceAccount alone reads.
//
// The Git server is the record. A registration carries its owner in its name,
// "<name> (<namespace>/<declaration>/<account>)": people see it on the
// consent page, and an application without such a mark is never touched. So
// one pass compares all declarations with all marks and needs no finalizer:
//
//   - new: the value's place is emptied, the application created, its id and
//     secret stored.
//   - changed, or the stored value is missing (the Git server never shows a
//     secret again): the old value goes first, then the application is changed,
//     which gives it a new secret, then that is stored. A pass that stops in
//     between leaves the place empty, which is what the next pass repairs.
//   - removed: value first, then the application, in every region. Only when
//     the declarations of EVERY region were read: a region that does not answer
//     says nothing about what it declares.
//   - wrong: refused with an Event on the ConfigMap that names the reason; what
//     an earlier, correct declaration registered stays.
//
// Scopes are a declaration, not a limit: the Git server keeps none with an
// application, and the version the platform ships (1.22.3) does not enforce the
// ones a product asks for at the consent. A token of this flow carries the whole
// right of the person who gave the consent. What is held here is only the
// declaration: one that names a scope outside the closed list is refused.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

const (
	// GitClientLabel marks the ConfigMap that declares a Git client.
	GitClientLabel = "git.openova.io/app-registration"
	// gitClientKey is the key of the declaration in that ConfigMap.
	gitClientKey = "client.json"
	// GitClientRefused is the reason of the Event of a refused declaration.
	GitClientRefused = "GitClientRefused"
)

// gitClientScopes is the closed list of what a product may declare. It names no
// scope of administration, but it does not narrow a token: until the Git server
// enforces scopes, each consent gives the person's whole right (see above).
var gitClientScopes = []string{
	"openid", "profile", "email",
	"read:user", "read:organization",
	"read:repository", "write:repository",
	"read:issue", "write:issue",
}

var (
	// gitClientName has no parenthesis and no slash, so no display name can
	// look like a mark.
	gitClientName    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9 .-]{0,58}[A-Za-z0-9])?$`)
	gitClientLabelRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	gitClientMark    = regexp.MustCompile(`^[A-Za-z0-9 .-]+ \(([a-z0-9-]+)/([a-z0-9-]+)/([a-z0-9-]+)\)$`)
)

// GitClientStore keeps the id and the secret of a Git client in one region's
// secret store (iacbootstrap.GitClientStore).
type GitClientStore interface {
	Has(ctx context.Context, region string, ref iacbootstrap.GitClientRef) (bool, error)
	Put(ctx context.Context, region string, ref iacbootstrap.GitClientRef, clientID, clientSecret string) error
	Delete(ctx context.Context, region string, ref iacbootstrap.GitClientRef) error
}

// GitClientReconciler holds the registrations at every region's Git server
// equal to the declarations.
type GitClientReconciler struct {
	client.Client
	// Git is the writer's client with its followers.
	Git   *gitea.Client
	Store GitClientStore
	// Regions resolves the clusters that can hold declarations.
	Regions func(context.Context) consoleRegionResolution
	Log     logr.Logger

	// peers watches the declarations of the other regions; nil watches none.
	peers *gitClientPeerWatch
}

// NewGitClientReconciler shares the region clients of the Organization
// reconciler.
func NewGitClientReconciler(r *Reconciler, git *gitea.Client, store GitClientStore, log logr.Logger) *GitClientReconciler {
	return &GitClientReconciler{Client: r.Client, Git: git, Store: store, Regions: r.consoleRegionTargets, Log: log}
}

type gitClientID struct{ namespace, name string }

type gitClientSpec struct {
	Name           string   `json:"name"`
	RedirectURI    string   `json:"redirectUri"`
	Scopes         []string `json:"scopes"`
	ServiceAccount string   `json:"serviceAccount"`
}

func (s gitClientSpec) equal(o gitClientSpec) bool {
	return s.Name == o.Name && s.RedirectURI == o.RedirectURI && s.ServiceAccount == o.ServiceAccount && slices.Equal(s.Scopes, o.Scopes)
}

// gitClientDeclaration is one declaration as the regions hold it.
type gitClientDeclaration struct {
	spec    gitClientSpec
	fault   string // why it is refused; "" is a correct declaration
	unread  error  // its Organization could not be read: leave everything
	holders []gitClientHolder
}

type gitClientHolder struct {
	c  client.Client
	cm corev1.ConfigMap
}

// gitClientRegistration is one application at a Git server that carries a mark.
type gitClientRegistration struct {
	app     gitea.OAuthApplication
	account string
}

// SetupWithManager runs one pass at the start, one for each change of a
// declaration in any region and of the set of Organizations. All share one key,
// so two passes never run at the same time. No timer: what could not be read or
// written is an error, and the work queue tries it again with a growing delay.
func (r *GitClientReconciler) SetupWithManager(mgr ctrl.Manager) error {
	pass := reconcile.Request{NamespacedName: types.NamespacedName{Name: "git-clients"}}
	onePass := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{pass}
	})
	declared := predicate.NewPredicateFuncs(func(o client.Object) bool {
		_, ok := o.GetLabels()[GitClientLabel]
		return ok
	})
	cameOrWent := predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}
	r.peers = newGitClientPeerWatch()
	if err := mgr.Add(r.peers); err != nil {
		return fmt.Errorf("add the watch of the peer regions: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gitclient").
		Watches(&corev1.ConfigMap{}, onePass, builder.WithPredicates(declared)).
		Watches(&orgapi.Organization{}, onePass, builder.WithPredicates(cameOrWent)).
		WatchesRawSource(source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
			q.Add(pass)
			return nil
		})).
		WatchesRawSource(source.Channel[client.Object](r.peers.events.ch, onePass)).
		Complete(r)
}

// Reconcile is one pass over all declarations and all Git servers.
func (r *GitClientReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	declared, unreadRegions := r.declarations(ctx)
	var errs []error
	if len(unreadRegions) > 0 {
		errs = append(errs, fmt.Errorf("not every region's declarations could be read, no registration is removed: %s", strings.Join(unreadRegions, "; ")))
	}
	for id, d := range declared {
		if d.fault != "" {
			errs = append(errs, r.refuse(ctx, id, d))
		}
		if d.unread != nil {
			errs = append(errs, fmt.Errorf("the Organization of declaration %s/%s could not be read: %w", id.namespace, id.name, d.unread))
		}
	}
	for _, region := range r.Git.OAuthRegions() {
		if err := r.region(ctx, region, declared, len(unreadRegions) == 0); err != nil {
			errs = append(errs, fmt.Errorf("git server of region %q: %w", region.Region, err))
		}
	}
	return ctrl.Result{}, errors.Join(errs...)
}

// declarations reads every region's declarations. The second result names the
// regions that could not be read.
func (r *GitClientReconciler) declarations(ctx context.Context) (map[gitClientID]*gitClientDeclaration, []string) {
	res := r.Regions(ctx)
	unread := res.unreachedErrors()
	if r.peers != nil {
		if err := r.peers.follow(res.Targets); err != nil {
			unread = append(unread, truncate(err.Error(), 200))
		}
	}
	out := map[gitClientID]*gitClientDeclaration{}
	for _, target := range res.Targets {
		var list corev1.ConfigMapList
		if err := target.Client.List(ctx, &list, client.HasLabels{GitClientLabel}); err != nil {
			unread = append(unread, fmt.Sprintf("region %s: %s", target.Region, truncate(err.Error(), 200)))
			continue
		}
		for i := range list.Items {
			cm := list.Items[i]
			id := gitClientID{cm.Namespace, cm.Name}
			spec, fault := parseGitClient(&cm)
			d, seen := out[id]
			if !seen {
				d = &gitClientDeclaration{spec: spec, fault: fault}
				out[id] = d
			} else if d.fault == "" && (fault != "" || !d.spec.equal(spec)) {
				d.fault = "the regions do not declare the same client"
			}
			d.holders = append(d.holders, gitClientHolder{target.Client, cm})
		}
	}
	for id, d := range out {
		if d.fault != "" {
			continue
		}
		var org orgapi.Organization
		err := r.Get(ctx, types.NamespacedName{Name: id.namespace}, &org)
		switch {
		case apierrors.IsNotFound(err) || err == nil && org.DeletionTimestamp != nil:
			d.fault = "the namespace " + id.namespace + " is not the namespace of an Organization"
		case err != nil:
			d.unread = err
		}
	}
	return out, unread
}

// parseGitClient reads a declaration; the second result says why it is wrong.
func parseGitClient(cm *corev1.ConfigMap) (gitClientSpec, string) {
	var s gitClientSpec
	if !gitClientLabelRE.MatchString(cm.Name) {
		return s, "the name of the ConfigMap is not 1 to 63 of [a-z0-9-]"
	}
	raw, ok := cm.Data[gitClientKey]
	if !ok {
		return s, "the key " + gitClientKey + " is missing"
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, gitClientKey + " cannot be read: " + truncate(err.Error(), 200)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return s, gitClientKey + " holds more than one object"
	}
	if !gitClientName.MatchString(s.Name) {
		return s, "name is not 1 to 60 letters, digits, spaces, dots and hyphens"
	}
	if fault := redirectURIFault(s.RedirectURI); fault != "" {
		return s, "redirectUri " + fault
	}
	if !gitClientLabelRE.MatchString(s.ServiceAccount) || s.ServiceAccount == "default" {
		return s, "serviceAccount is not the product's own account (1 to 63 of [a-z0-9-], not default)"
	}
	if len(s.Scopes) == 0 {
		return s, "scopes names none"
	}
	for i, scope := range s.Scopes {
		if !slices.Contains(gitClientScopes, scope) {
			return s, fmt.Sprintf("scope %q is not one of %s", truncate(scope, 40), strings.Join(gitClientScopes, ", "))
		}
		if slices.Contains(s.Scopes[:i], scope) {
			return s, fmt.Sprintf("scope %q is named twice", scope)
		}
	}
	return s, ""
}

// refuse writes the reason as an Event on each ConfigMap of the declaration.
// The Event's name is derived from the reason: a pass that finds the same
// fault again adds nothing until the cluster has dropped the old Event.
func (r *GitClientReconciler) refuse(ctx context.Context, id gitClientID, d *gitClientDeclaration) error {
	r.Log.Info("git client refused", "namespace", id.namespace, "declaration", id.name, "reason", d.fault)
	var errs []error
	for _, h := range d.holders {
		sum := fnv.New64a()
		_, _ = sum.Write([]byte(string(h.cm.UID) + d.fault))
		now := metav1.Now()
		err := h.c.Create(ctx, &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Namespace: h.cm.Namespace, Name: fmt.Sprintf("%s.%016x", h.cm.Name, sum.Sum64())},
			InvolvedObject: corev1.ObjectReference{
				APIVersion: "v1", Kind: "ConfigMap", Namespace: h.cm.Namespace, Name: h.cm.Name, UID: h.cm.UID, ResourceVersion: h.cm.ResourceVersion,
			},
			Type:           corev1.EventTypeWarning,
			Reason:         GitClientRefused,
			Message:        "The Git client is not registered: " + d.fault + ". An earlier registration stays as it is.",
			Source:         corev1.EventSource{Component: "organization-controller"},
			FirstTimestamp: now,
			LastTimestamp:  now,
			Count:          1,
		})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			errs = append(errs, fmt.Errorf("the reason of the refusal of %s/%s could not be written: %w", id.namespace, id.name, err))
		}
	}
	return errors.Join(errs...)
}

// region brings one Git server to the declarations. A fault of one client does
// not hold the others.
func (r *GitClientReconciler) region(ctx context.Context, region gitea.OAuthRegion, declared map[gitClientID]*gitClientDeclaration, mayRemove bool) error {
	apps, err := region.Client.ListOAuthApplications(ctx)
	if err != nil {
		return err
	}
	registered := map[gitClientID][]gitClientRegistration{}
	for _, app := range apps {
		if m := gitClientMark.FindStringSubmatch(app.Name); m != nil {
			id := gitClientID{m[1], m[2]}
			registered[id] = append(registered[id], gitClientRegistration{app, m[3]})
		}
	}
	var errs []error
	for id, d := range declared {
		if d.fault != "" || d.unread != nil {
			continue
		}
		if err := r.register(ctx, region, id, d.spec, registered[id]); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", id.namespace, id.name, err))
		}
	}
	for id, regs := range registered {
		if _, ok := declared[id]; ok || !mayRemove {
			continue
		}
		for _, reg := range regs {
			if err := r.remove(ctx, region, id, reg); err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", id.namespace, id.name, err))
				continue
			}
			r.Log.Info("git client removed", "namespace", id.namespace, "declaration", id.name, "region", region.Region)
		}
	}
	return errors.Join(errs...)
}

// register makes exactly one application with the declared values exist and
// its secret lie in the region's store.
func (r *GitClientReconciler) register(ctx context.Context, region gitea.OAuthRegion, id gitClientID, spec gitClientSpec, regs []gitClientRegistration) error {
	name := fmt.Sprintf("%s (%s/%s/%s)", spec.Name, id.namespace, id.name, spec.ServiceAccount)
	ref := iacbootstrap.GitClientRef{Namespace: id.namespace, Account: spec.ServiceAccount, Declaration: id.name}
	if len(regs) == 1 {
		app := regs[0].app
		if app.Name == name && app.Confidential && slices.Equal(app.RedirectURIs, []string{spec.RedirectURI}) {
			stored, err := r.Store.Has(ctx, region.Region, ref)
			if err != nil || stored {
				return err
			}
		}
	}
	// From here on the old secret ends: its value goes first, so that no pass
	// can take it for the new one.
	if err := r.Store.Delete(ctx, region.Region, ref); err != nil {
		return err
	}
	sort.Slice(regs, func(i, j int) bool { return regs[i].app.ID < regs[j].app.ID })
	for i, reg := range regs {
		if i > 0 {
			if err := r.remove(ctx, region, id, reg); err != nil {
				return err
			}
			continue
		}
		if reg.account != spec.ServiceAccount {
			old := iacbootstrap.GitClientRef{Namespace: id.namespace, Account: reg.account, Declaration: id.name}
			if err := r.Store.Delete(ctx, region.Region, old); err != nil {
				return err
			}
		}
	}
	var (
		app *gitea.OAuthApplication
		err error
	)
	if len(regs) == 0 {
		app, err = region.Client.CreateOAuthApplication(ctx, name, spec.RedirectURI)
	} else {
		app, err = region.Client.UpdateOAuthApplication(ctx, regs[0].app.ID, name, spec.RedirectURI)
	}
	if err != nil {
		return err
	}
	if err := r.Store.Put(ctx, region.Region, ref, app.ClientID, app.ClientSecret); err != nil {
		return err
	}
	r.Log.Info("git client registered", "namespace", id.namespace, "declaration", id.name, "region", region.Region, "clientId", app.ClientID)
	return nil
}

// remove takes one registration away: the stored value, then the application.
func (r *GitClientReconciler) remove(ctx context.Context, region gitea.OAuthRegion, id gitClientID, reg gitClientRegistration) error {
	ref := iacbootstrap.GitClientRef{Namespace: id.namespace, Account: reg.account, Declaration: id.name}
	if err := r.Store.Delete(ctx, region.Region, ref); err != nil {
		return err
	}
	return region.Client.DeleteOAuthApplication(ctx, reg.app.ID)
}
