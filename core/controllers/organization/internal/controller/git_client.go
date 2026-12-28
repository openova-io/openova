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
// This reconciler registers it at the Git server of every region as confidential
// applications (authorization code flow; the product sends the PKCE challenge):
// one for each person of the Organization (ACC-640). The Git server ends a
// person's grant through its interface only together with the application it was
// given to, so an application that all people shared could not end one of them.
// The id and the secret go into the secret store of the same region, at a place
// that ServiceAccount alone reads, and next to it an empty place is made for the
// person's grant, the only one the product may write (iacbootstrap/
// git_client_store.go).
//
// The Git server is the record. A registration carries its owner in its name,
// "<name> (<namespace>/<declaration>/<account>/<person>)": people see it on the
// consent page, and an application without such a mark is never touched. So
// one pass compares all declarations and people with all marks and needs no
// finalizer:
//
//   - new: the application is created, its id and secret stored, the place of
//     the grant made.
//   - changed, or a stored value is missing (the Git server never shows a
//     secret again): the old secret goes first, then the application is changed,
//     which gives it a new secret, then that is stored. The person's grant
//     stays: it holds with the new secret. A pass that stops in between leaves
//     the place empty, which is what the next pass repairs.
//   - ended: the grant and the client leave the store, then the application goes
//     and with it every token of the grant. The application goes last because it
//     is the record: a pass that stops in between is repeated.
//   - wrong: refused with an Event on the ConfigMap that names the reason; what
//     an earlier, correct declaration registered stays.
//
// What ends a registration:
//
//   - The person is no longer a member of the Organization at the writer's Git
//     server, or the Organization is gone. This holds for a wrong declaration
//     too. An Organization without any member there, whose people were never
//     brought, ends nobody (GitMembersReady says so, git_members.go).
//   - The person pressed "Disconnect". The product writes on its own declaration
//     the annotation "end-grant.git.openova.io/<person>" with the id of the
//     client to end (several are separated by spaces). It knows only the client
//     of the region it runs in, but the person means the product: one id that is
//     theirs ends their registrations of this declaration in EVERY region. They
//     get new clients under other ids, so the request is carried out once and
//     the person can connect again. One annotation for each person: two requests
//     at the same time never overwrite each other.
//     The named registration goes last: until then its id is the record of the
//     request. A region that does not answer does not hold it back: first an
//     application "Disconnected: <namespace>/<declaration>/<person>" is made
//     beside it, which nobody can use and which keeps the request for the other
//     regions until each has carried it out (disconnected, below).
//   - The declaration names another account, or is gone. The second counts only
//     when the declarations of EVERY region were read: a region that does not
//     answer says nothing about what it declares.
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
	"maps"
	"regexp"
	"slices"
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
	// GitClientEndGrant is the prefix of the annotation by which a product asks
	// to end the grant of the person named behind it.
	GitClientEndGrant = "end-grant.git.openova.io/"

	// gitApplicationName is what the Git server keeps of an application's name.
	gitApplicationName = 255
	// personLength is the length of a person's id at the sign-in (a UUID).
	personLength = 36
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
	gitClientPerson  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,35}$`)
	// A mark without a person is the shared application of SVC-638: nobody
	// holds it any more, so it is ended.
	gitClientMark = regexp.MustCompile(`^[A-Za-z0-9 .-]+ \(([a-z0-9-]+)/([a-z0-9-]+)/([a-z0-9-]+)(?:/([a-z0-9-]+))?\)$`)
	// The colon keeps it apart from every display name and every mark.
	gitClientDisconnected = regexp.MustCompile(`^Disconnected: ([a-z0-9-]+)/([a-z0-9-]+)/([a-z0-9-]+)$`)
)

// gitClientNowhere is the redirect of an application that only keeps a request:
// a name that never resolves (RFC 2606).
const gitClientNowhere = "https://ended.invalid/"

// GitClientStore keeps a person's Git client and the place of the grant in one
// region's secret store (iacbootstrap.GitClientStore).
type GitClientStore interface {
	Has(ctx context.Context, region string, ref iacbootstrap.GitClientRef) (bool, error)
	Put(ctx context.Context, region string, ref iacbootstrap.GitClientRef, clientID, clientSecret string) error
	Withdraw(ctx context.Context, region string, ref iacbootstrap.GitClientRef) error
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

	// source is the sign-in source of the people at the Git server.
	source func() int64
	// members says that people came to or left an Organization.
	members *offerEvents
	// peers watches the declarations of the other regions; nil watches none.
	peers *gitClientPeerWatch
}

// NewGitClientReconciler shares the region clients of the Organization
// reconciler, which from now on says when it changed who is a member.
func NewGitClientReconciler(r *Reconciler, git *gitea.Client, store GitClientStore, log logr.Logger) *GitClientReconciler {
	r.gitMembersChanged = newOfferEvents()
	return &GitClientReconciler{
		Client: r.Client, Git: git, Store: store, Regions: r.consoleRegionTargets, Log: log,
		source: r.gitSignInSource, members: r.gitMembersChanged,
	}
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
	unread  error  // its Organization or its people could not be read: leave everything
	holders []gitClientHolder
	// people are the members of its Organization; nil is not known, which adds
	// and ends nobody.
	people map[string]bool
}

// ended says whether the product asked to end the grant of person that was
// given to the client.
func (d *gitClientDeclaration) ended(person, clientID string) bool {
	return slices.ContainsFunc(d.holders, func(h gitClientHolder) bool {
		return slices.Contains(strings.Fields(h.cm.Annotations[GitClientEndGrant+person]), clientID)
	})
}

type gitClientHolder struct {
	c  client.Client
	cm corev1.ConfigMap
}

// gitClientSeat is one person at one declaration: at most one registration in
// each region.
type gitClientSeat struct {
	id     gitClientID
	person string // "" is the shared application of SVC-638
}

// gitClientServer is one region's Git server as this pass found it.
type gitClientServer struct {
	gitea.OAuthRegion
	regs map[gitClientSeat][]gitClientRegistration
	// disconnected are the applications that keep a request to disconnect for
	// the other regions.
	disconnected map[gitClientSeat][]gitea.OAuthApplication
	// closed are the seats that get nothing new in this pass.
	closed map[gitClientSeat]bool
	unread bool // its applications could not be listed
	errs   []error
}

func (s *gitClientServer) fail(id gitClientID, err error) {
	s.errs = append(s.errs, fmt.Errorf("%s/%s: %w", id.namespace, id.name, err))
}

// gitClientRegistration is one application at a Git server that carries a mark.
type gitClientRegistration struct {
	app     gitea.OAuthApplication
	account string
}

// SetupWithManager runs one pass at the start, one for each change of a
// declaration in any region, of the set of Organizations and of the people of
// one. All share one key,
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
	cameOrWent := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*orgapi.Organization)
		after, ok2 := e.ObjectNew.(*orgapi.Organization)
		return ok1 && ok2 && !gitMembersBrought(before) && gitMembersBrought(after)
	}}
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
		WatchesRawSource(source.Channel[client.Object](r.members.ch, onePass)).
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
			errs = append(errs, fmt.Errorf("the Organization of declaration %s/%s or its people could not be read: %w", id.namespace, id.name, d.unread))
		}
	}
	servers := r.servers(ctx)
	// The endings of every declaration come before the first registration.
	r.end(ctx, servers, declared, len(unreadRegions) == 0)
	for _, s := range servers {
		r.registerAll(ctx, s, declared)
		if err := errors.Join(s.errs...); err != nil {
			errs = append(errs, fmt.Errorf("git server of region %q: %w", s.Region, err))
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
	type roster struct {
		people map[string]bool
		fault  string
		err    error
	}
	rosters := map[string]roster{}
	for id, d := range out {
		o, seen := rosters[id.namespace]
		if !seen {
			o.people, o.fault, o.err = r.people(ctx, id.namespace)
			rosters[id.namespace] = o
		}
		d.people, d.unread = o.people, o.err
		if d.fault == "" {
			d.fault = o.fault
		}
	}
	return out, unread
}

// people returns the members of the Organization whose namespace is given, by
// their id at the sign-in. An Organization that is not there or is being deleted
// has none, and the second result says so. nil: nobody was brought to the Git
// server yet.
func (r *GitClientReconciler) people(ctx context.Context, namespace string) (map[string]bool, string, error) {
	var org orgapi.Organization
	err := r.Get(ctx, types.NamespacedName{Name: namespace}, &org)
	if apierrors.IsNotFound(err) || err == nil && org.DeletionTimestamp != nil {
		return map[string]bool{}, "the namespace " + namespace + " is not the namespace of an Organization", nil
	}
	if err != nil {
		return nil, "", err
	}
	teams, err := r.Git.ListTeams(ctx, namespace)
	if errors.Is(err, gitea.ErrOrgNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var people map[string]bool
	if gitMembersBrought(&org) {
		people = map[string]bool{}
	}
	for _, t := range teams {
		members, err := r.Git.ListTeamMembers(ctx, t.ID)
		if err != nil {
			return nil, "", err
		}
		for _, m := range members {
			if !m.IsPerson() || m.SourceID != r.source() || !gitClientPerson.MatchString(m.LoginName) {
				continue
			}
			if people == nil {
				people = map[string]bool{}
			}
			people[m.LoginName] = true
		}
	}
	return people, "", nil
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
	if len(applicationName(gitClientID{cm.Namespace, cm.Name}, s, strings.Repeat("0", personLength))) > gitApplicationName {
		return s, "name, namespace, name of the ConfigMap and serviceAccount are together longer than the Git server keeps"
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
			Message:        "The Git client is not registered: " + d.fault + ". An earlier registration of a member stays as it is.",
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

// servers lists the applications of every region's Git server.
func (r *GitClientReconciler) servers(ctx context.Context) []*gitClientServer {
	var out []*gitClientServer
	for _, region := range r.Git.OAuthRegions() {
		s := &gitClientServer{
			OAuthRegion:  region,
			regs:         map[gitClientSeat][]gitClientRegistration{},
			disconnected: map[gitClientSeat][]gitea.OAuthApplication{},
			closed:       map[gitClientSeat]bool{},
		}
		out = append(out, s)
		apps, err := region.Client.ListOAuthApplications(ctx)
		if err != nil {
			s.unread, s.errs = true, []error{err}
			continue
		}
		for _, app := range apps {
			if m := gitClientMark.FindStringSubmatch(app.Name); m != nil {
				seat := gitClientSeat{gitClientID{m[1], m[2]}, m[4]}
				s.regs[seat] = append(s.regs[seat], gitClientRegistration{app, m[3]})
			} else if m := gitClientDisconnected.FindStringSubmatch(app.Name); m != nil {
				seat := gitClientSeat{gitClientID{m[1], m[2]}, m[3]}
				s.disconnected[seat] = append(s.disconnected[seat], app)
			}
		}
	}
	return out
}

// end ends in every region what the declarations do not keep. A fault of one
// client or one region does not hold the others.
func (r *GitClientReconciler) end(ctx context.Context, servers []*gitClientServer, declared map[gitClientID]*gitClientDeclaration, mayRemove bool) {
	seats := map[gitClientSeat]bool{}
	for _, s := range servers {
		for seat := range s.regs {
			seats[seat] = true
		}
		for seat := range s.disconnected {
			seats[seat] = true
		}
	}
	for seat := range seats {
		d := declared[seat.id]
		if d == nil && !mayRemove || d != nil && d.unread != nil {
			continue
		}
		r.endSeat(ctx, servers, d, seat)
	}
}

// endSeat ends the registrations of one person at one declaration; d is nil when
// the declaration is gone.
func (r *GitClientReconciler) endSeat(ctx context.Context, servers []*gitClientServer, d *gitClientDeclaration, seat gitClientSeat) {
	named := func(reg gitClientRegistration) bool { return d != nil && d.ended(seat.person, reg.app.ClientID) }
	order := slices.ContainsFunc(servers, func(s *gitClientServer) bool { return slices.ContainsFunc(s.regs[seat], named) })
	// elsewhere says whether another region than s is as asked.
	elsewhere := func(s *gitClientServer, is func(*gitClientServer) bool) bool {
		return slices.ContainsFunc(servers, func(o *gitClientServer) bool { return o != s && is(o) })
	}
	keepsRequest := func(s *gitClientServer) bool { return len(s.disconnected[seat]) > 0 }
	left := func(s *gitClientServer) bool { return s.unread || s.closed[seat] }

	// First everything but the registration that the request names.
	for _, s := range servers {
		// A request that lies in this region was carried out here: what stands
		// here now came after it.
		all := order || elsewhere(s, keepsRequest)
		var stay []gitClientRegistration
		for _, reg := range s.regs[seat] {
			if named(reg) || !all && d != nil && d.keeps(seat.person, reg) {
				stay = append(stay, reg)
			} else if !r.remove(ctx, s, seat, reg) {
				stay = append(stay, reg)
			}
		}
		s.regs[seat] = stay
	}
	// Then the named one, with the request kept beside it when a region is left.
	for _, s := range servers {
		if s.closed[seat] || !slices.ContainsFunc(s.regs[seat], named) {
			continue
		}
		if elsewhere(s, left) && !keepsRequest(s) {
			app, err := s.Client.CreateOAuthApplication(ctx, fmt.Sprintf("Disconnected: %s/%s/%s", seat.id.namespace, seat.id.name, seat.person), gitClientNowhere)
			if err != nil {
				s.fail(seat.id, fmt.Errorf("the request to disconnect could not be kept for the other regions: %w", err))
				s.closed[seat] = true
				continue
			}
			s.disconnected[seat] = append(s.disconnected[seat], *app)
		}
		s.regs[seat] = slices.DeleteFunc(s.regs[seat], func(reg gitClientRegistration) bool { return r.remove(ctx, s, seat, reg) })
	}
	// A request is done when no region is left.
	if !slices.ContainsFunc(servers, left) {
		for _, s := range servers {
			s.disconnected[seat] = slices.DeleteFunc(s.disconnected[seat], func(app gitea.OAuthApplication) bool {
				err := s.Client.DeleteOAuthApplication(ctx, app.ID)
				if err != nil {
					s.fail(seat.id, err)
				}
				return err == nil
			})
		}
	}
	// While another region still holds the request, the next pass ends what
	// stands here: nothing new until then.
	stillNamed := func(s *gitClientServer) bool { return slices.ContainsFunc(s.regs[seat], named) }
	for _, s := range servers {
		if elsewhere(s, keepsRequest) || elsewhere(s, stillNamed) {
			s.closed[seat] = true
		}
	}
}

// registerAll brings one Git server to the declarations. A fault of one client
// does not hold the others.
func (r *GitClientReconciler) registerAll(ctx context.Context, s *gitClientServer, declared map[gitClientID]*gitClientDeclaration) {
	if s.unread {
		return
	}
	for id, d := range declared {
		if d.fault != "" || d.unread != nil {
			continue
		}
		for _, person := range slices.Sorted(maps.Keys(d.people)) {
			seat := gitClientSeat{id, person}
			if s.closed[seat] {
				continue
			}
			if err := r.register(ctx, s.OAuthRegion, id, d.spec, person, s.regs[seat]); err != nil {
				s.fail(id, err)
			}
		}
	}
}

// keeps says whether a registration goes on. A wrong declaration says nothing
// about its account; who is a member is known all the same.
func (d *gitClientDeclaration) keeps(person string, reg gitClientRegistration) bool {
	switch {
	case person == "":
		return false
	case d.people != nil && !d.people[person]:
		return false
	default:
		return d.fault != "" || reg.account == d.spec.ServiceAccount
	}
}

func applicationName(id gitClientID, spec gitClientSpec, person string) string {
	return fmt.Sprintf("%s (%s/%s/%s/%s)", spec.Name, id.namespace, id.name, spec.ServiceAccount, person)
}

// register makes exactly one application with the declared values exist for the
// person, its secret lie in the region's store and the place of the grant be
// there.
func (r *GitClientReconciler) register(ctx context.Context, region gitea.OAuthRegion, id gitClientID, spec gitClientSpec, person string, regs []gitClientRegistration) error {
	name := applicationName(id, spec, person)
	ref := iacbootstrap.GitClientRef{Namespace: id.namespace, Account: spec.ServiceAccount, Declaration: id.name, Person: person}
	if len(regs) > 1 {
		// Which of them the stored values belong to is not known.
		for _, reg := range regs {
			if err := r.drop(ctx, region, gitClientSeat{id, person}, reg); err != nil {
				return err
			}
		}
		regs = nil
	}
	var (
		app *gitea.OAuthApplication
		err error
	)
	if len(regs) == 0 {
		// A grant without its application is worth nothing.
		if err := r.Store.Delete(ctx, region.Region, ref); err != nil {
			return err
		}
		app, err = region.Client.CreateOAuthApplication(ctx, name, spec.RedirectURI)
	} else {
		old := regs[0].app
		if old.Name == name && old.Confidential && slices.Equal(old.RedirectURIs, []string{spec.RedirectURI}) {
			stored, err := r.Store.Has(ctx, region.Region, ref)
			if err != nil || stored {
				return err
			}
		}
		// From here on the old secret ends: its value goes first, so that no
		// pass can take it for the new one.
		if err := r.Store.Withdraw(ctx, region.Region, ref); err != nil {
			return err
		}
		app, err = region.Client.UpdateOAuthApplication(ctx, old.ID, name, spec.RedirectURI)
	}
	if err != nil {
		return err
	}
	if err := r.Store.Put(ctx, region.Region, ref, app.ClientID, app.ClientSecret); err != nil {
		return err
	}
	r.Log.Info("git client registered", "namespace", id.namespace, "declaration", id.name, "person", person, "region", region.Region, "clientId", app.ClientID)
	return nil
}

// remove ends one registration and says whether it is gone. Where it is not,
// nothing new comes beside it.
func (r *GitClientReconciler) remove(ctx context.Context, s *gitClientServer, seat gitClientSeat, reg gitClientRegistration) bool {
	if err := r.drop(ctx, s.OAuthRegion, seat, reg); err != nil {
		s.fail(seat.id, err)
		s.closed[seat] = true
		return false
	}
	r.Log.Info("git client ended", "namespace", seat.id.namespace, "declaration", seat.id.name, "person", seat.person, "region", s.Region, "clientId", reg.app.ClientID)
	return true
}

// drop deletes the stored grant and client, then the application, with which the
// Git server drops every token given to it.
func (r *GitClientReconciler) drop(ctx context.Context, region gitea.OAuthRegion, seat gitClientSeat, reg gitClientRegistration) error {
	ref := iacbootstrap.GitClientRef{Namespace: seat.id.namespace, Account: reg.account, Declaration: seat.id.name, Person: seat.person}
	if err := r.Store.Delete(ctx, region.Region, ref); err != nil {
		return err
	}
	return region.Client.DeleteOAuthApplication(ctx, reg.app.ID)
}
