package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/core/controllers/organization/internal/iacbootstrap"
	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// gitServer answers the four calls of an OAuth2 application the way Gitea
// does: a create and every change issue a new secret, and a list shows none. It
// knows one organization, "acme", with one team.
type gitServer struct {
	// people is the team: id at the sign-in → sign-in source. nil: no organization.
	people  map[string]int64
	name    string
	apps    []gitea.OAuthApplication
	last    int64
	secrets int
	writes  []string
	down    bool   // answers no call about applications
	refuses string // a method that fails
	log     *[]string
}

func (g *gitServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/user/applications/oauth2"
	first := r.URL.Query().Get("page") == "1"
	switch {
	case r.URL.Path == "/api/v1/orgs/acme/teams" && g.people != nil:
		teams := []gitea.Team{}
		if first {
			teams = append(teams, gitea.Team{ID: 7, Name: "developers"})
		}
		_ = json.NewEncoder(w).Encode(teams)
		return
	case r.URL.Path == "/api/v1/teams/7/members":
		members := []gitea.AdminUser{}
		if first {
			for person, source := range g.people {
				members = append(members, gitea.AdminUser{Username: "u-" + person, LoginName: person, SourceID: source})
			}
		}
		_ = json.NewEncoder(w).Encode(members)
		return
	case !strings.HasPrefix(r.URL.Path, path):
		http.Error(w, `{}`, http.StatusNotFound)
		return
	case g.down || r.Method == g.refuses:
		http.Error(w, `{}`, http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == path {
		list := []gitea.OAuthApplication{}
		if first {
			for _, a := range g.apps {
				a.ClientSecret = ""
				list = append(list, a)
			}
		}
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	*g.log = append(*g.log, g.name+" "+r.Method)
	g.writes = append(g.writes, r.Method)
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, path+"/"), 10, 64)
	at := slices.IndexFunc(g.apps, func(a gitea.OAuthApplication) bool { return a.ID == id })
	switch {
	case r.Method == http.MethodPost:
		g.last++
		g.apps = append(g.apps, gitea.OAuthApplication{ID: g.last, ClientID: fmt.Sprintf("%s-client-%d", g.name, g.last)})
		at = len(g.apps) - 1
	case at < 0:
		http.Error(w, `{}`, http.StatusNotFound)
		return
	case r.Method == http.MethodDelete:
		g.apps = slices.Delete(g.apps, at, at+1)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in gitea.OAuthApplication
	_ = json.NewDecoder(r.Body).Decode(&in)
	a := &g.apps[at]
	a.Name, a.Confidential, a.RedirectURIs = in.Name, in.Confidential, in.RedirectURIs
	g.secrets++
	a.ClientSecret = fmt.Sprintf("%s-secret-%d", g.name, g.secrets)
	_ = json.NewEncoder(w).Encode(a)
}

// secretStore is the secret stores of all regions: "<region>/<namespace>/
// <account>/<declaration>/<person>" → "<id> <secret>", and the grant that the
// product wrote beside it ("" is a prepared place).
type secretStore struct {
	values  map[string]string
	grants  map[string]string
	failPut bool
	sealed  map[string]bool // regions whose store deletes nothing
	log     *[]string
}

func placeOf(region string, ref iacbootstrap.GitClientRef) string {
	return region + "/" + ref.Namespace + "/" + ref.Account + "/" + ref.Declaration + "/" + ref.Person
}

func (s *secretStore) Has(_ context.Context, region string, ref iacbootstrap.GitClientRef) (bool, error) {
	_, client := s.values[placeOf(region, ref)]
	_, grant := s.grants[placeOf(region, ref)]
	return client && grant, nil
}

func (s *secretStore) Put(_ context.Context, region string, ref iacbootstrap.GitClientRef, id, secret string) error {
	if s.failPut {
		return errors.New("the store is sealed")
	}
	*s.log = append(*s.log, "put "+placeOf(region, ref))
	s.values[placeOf(region, ref)] = id + " " + secret
	s.grants[placeOf(region, ref)] += ""
	return nil
}

func (s *secretStore) Withdraw(_ context.Context, region string, ref iacbootstrap.GitClientRef) error {
	*s.log = append(*s.log, "withdraw "+placeOf(region, ref))
	delete(s.values, placeOf(region, ref))
	return nil
}

func (s *secretStore) Delete(_ context.Context, region string, ref iacbootstrap.GitClientRef) error {
	if s.sealed[region] {
		return errors.New("the store is sealed")
	}
	*s.log = append(*s.log, "delete "+placeOf(region, ref))
	delete(s.values, placeOf(region, ref))
	delete(s.grants, placeOf(region, ref))
	return nil
}

// gitClientWorld is a Sovereign of two regions: the writer's own ("") and "b".
type gitClientWorld struct {
	t          *testing.T
	own, b     client.Client
	bFails     *bool
	gitA, gitB *gitServer
	store      *secretStore
	steps      *[]string
	regions    *consoleRegionResolution
	r          *GitClientReconciler
}

func newGitClientWorld(t *testing.T, own, b []client.Object) *gitClientWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := orgapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	org := &orgapi.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	steps, fails := &[]string{}, new(bool)
	w := &gitClientWorld{t: t, steps: steps, bFails: fails,
		own: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(own, org)...).Build(),
		b: fake.NewClientBuilder().WithScheme(scheme).WithObjects(b...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, o ...client.ListOption) error {
				if *fails {
					return errors.New("no route")
				}
				return c.List(ctx, l, o...)
			},
		}).Build(),
		gitA:  &gitServer{name: "a", log: steps, people: map[string]int64{ada: testSource}},
		gitB:  &gitServer{name: "b", log: steps},
		store: &secretStore{values: map[string]string{}, grants: map[string]string{}, log: steps},
	}
	srvA, srvB := httptest.NewServer(w.gitA), httptest.NewServer(w.gitB)
	t.Cleanup(srvA.Close)
	t.Cleanup(srvB.Close)
	git := gitea.New(srvA.URL, "t")
	git.Followers = []gitea.Follower{{Region: "b", BaseURL: srvB.URL, Username: "admin", Password: "p"}}
	w.regions = &consoleRegionResolution{Targets: []consoleRegionTarget{{Region: "a", Host: true, Client: w.own}, {Region: "b", Client: w.b}}}
	w.r = &GitClientReconciler{Client: w.own, Git: git, Store: w.store, Log: logr.Discard(),
		source:  func() int64 { return testSource },
		Regions: func(context.Context) consoleRegionResolution { return *w.regions }}
	return w
}

func (w *gitClientWorld) pass() (ctrl.Result, error) {
	w.t.Helper()
	*w.steps, w.gitA.writes, w.gitB.writes = nil, nil, nil
	return w.r.Reconcile(context.Background(), ctrl.Request{})
}

func (w *gitClientWorld) mustPass() {
	w.t.Helper()
	if _, err := w.pass(); err != nil {
		w.t.Fatalf("pass: %v", err)
	}
}

// want holds the applications (name → redirect) of BOTH Git servers, and that
// the store of each region holds exactly the ids and live secrets of its own.
func (w *gitClientWorld) want(apps map[string]string) {
	w.t.Helper()
	live := map[string]string{}
	for region, g := range map[string]*gitServer{"": w.gitA, "b": w.gitB} {
		got := map[string]string{}
		for _, a := range g.apps {
			got[a.Name] = strings.Join(a.RedirectURIs, " ")
			if m := gitClientMark.FindStringSubmatch(a.Name); m != nil {
				live[region+"/"+m[1]+"/"+m[3]+"/"+m[2]+"/"+m[4]] = a.ClientID + " " + a.ClientSecret
				if !a.Confidential {
					w.t.Errorf("%s: %s is a public client", g.name, a.Name)
				}
			}
		}
		if !reflect.DeepEqual(got, apps) {
			w.t.Errorf("git server %s\n got %v\nwant %v", g.name, got, apps)
		}
	}
	if !reflect.DeepEqual(w.store.values, live) {
		w.t.Errorf("stored values\n got %v\nwant %v", w.store.values, live)
	}
	if got, want := slices.Sorted(maps.Keys(w.store.grants)), slices.Sorted(maps.Keys(live)); !slices.Equal(got, want) {
		w.t.Errorf("places of grants\n got %v\nwant %v", got, want)
	}
}

func (w *gitClientWorld) idle() {
	w.t.Helper()
	w.mustPass()
	if len(*w.steps) != 0 {
		w.t.Errorf("a pass without a change did %v", *w.steps)
	}
}

func gitClientCM(namespace, body string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "board", UID: "u-1", Labels: map[string]string{GitClientLabel: "true"}},
		Data:       map[string]string{gitClientKey: body},
	}
}

const (
	goodGitClient = `{"name":"Board","redirectUri":"https://board.example/cb","scopes":["read:user","write:repository"],"serviceAccount":"board"}`
	boardURI      = "https://board.example/cb"

	testSource = int64(3)
	ada        = "5b0f7c1e-0000-4000-8000-00000000000a"
	bob        = "5b0f7c1e-0000-4000-8000-00000000000b"
	boardApp   = "Board (acme/board/board/" + ada + ")"
	bobsApp    = "Board (acme/board/board/" + bob + ")"
	adasPlace  = "/acme/board/board/" + ada
	bobsPlace  = "/acme/board/board/" + bob
)

func registered(t *testing.T) *gitClientWorld {
	t.Helper()
	w := newGitClientWorld(t, []client.Object{gitClientCM("acme", goodGitClient)}, []client.Object{gitClientCM("acme", goodGitClient)})
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	return w
}

func (w *gitClientWorld) declare(cs []client.Client, body string) {
	w.t.Helper()
	for _, c := range cs {
		var cm corev1.ConfigMap
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "acme", Name: "board"}, &cm); err != nil {
			w.t.Fatal(err)
		}
		cm.Data[gitClientKey] = body
		if err := c.Update(context.Background(), &cm); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *gitClientWorld) undeclare(c client.Client) {
	w.t.Helper()
	if err := c.Delete(context.Background(), gitClientCM("acme", "")); err != nil {
		w.t.Fatal(err)
	}
}

func reasons(t *testing.T, c client.Client) []string {
	t.Helper()
	var l corev1.EventList
	if err := c.List(context.Background(), &l); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range l.Items {
		if e.Reason != GitClientRefused || e.InvolvedObject.Name != "board" || e.Type != corev1.EventTypeWarning {
			t.Errorf("event %+v", e)
		}
		out = append(out, e.Message)
	}
	return out
}

// TestGitClient_New: one application in each region, each with its own secret
// in its own region's store, and a second pass that writes nothing.
func TestGitClient_New(t *testing.T) {
	w := registered(t)
	if a, b := w.store.values[adasPlace], w.store.values["b"+adasPlace]; a == b || a == "" {
		t.Errorf("values %q and %q", a, b)
	}
	w.idle()
}

// TestGitClient_DeclaredInOneRegionOnly: a product that runs in region b only
// still finds its client at the Git server of every region.
func TestGitClient_DeclaredInOneRegionOnly(t *testing.T) {
	w := newGitClientWorld(t, nil, []client.Object{gitClientCM("acme", goodGitClient)})
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
}

// TestGitClient_Changed: the same application takes the new values and the
// stored secret is the new one; the old value goes before the change. What the
// person allowed stays.
func TestGitClient_Changed(t *testing.T) {
	w := registered(t)
	id := w.gitA.apps[0].ClientID
	w.store.grants[adasPlace] = "ada's grant"
	w.declare([]client.Client{w.own, w.b}, strings.Replace(goodGitClient, "/cb", "/new", 1))
	w.mustPass()
	w.want(map[string]string{boardApp: "https://board.example/new"})
	if w.gitA.apps[0].ClientID != id {
		t.Error("the client id changed: every consent is lost")
	}
	if w.store.grants[adasPlace] != "ada's grant" {
		t.Error("the grant is gone")
	}
	if want := []string{"withdraw " + adasPlace, "a PATCH", "put " + adasPlace, "withdraw b" + adasPlace, "b PATCH", "put b" + adasPlace}; !reflect.DeepEqual(*w.steps, want) {
		t.Errorf("order\n got %v\nwant %v", *w.steps, want)
	}
	w.idle()
}

// TestGitClient_ChangedAccount: the account that read the value before reads
// nothing any more.
func TestGitClient_ChangedAccount(t *testing.T) {
	w := registered(t)
	w.declare([]client.Client{w.own, w.b}, strings.Replace(goodGitClient, `"serviceAccount":"board"`, `"serviceAccount":"other"`, 1))
	w.mustPass()
	w.want(map[string]string{"Board (acme/board/other/" + ada + ")": boardURI})
	w.idle()
}

// TestGitClient_Removed: the application and the value go in every region, an
// application that somebody else made stays.
func TestGitClient_Removed(t *testing.T) {
	w := registered(t)
	foreign := gitea.OAuthApplication{ID: 90, Name: "Made by hand", RedirectURIs: []string{"https://x.example/"}}
	w.gitA.apps = append(w.gitA.apps, foreign)
	w.gitB.apps = append(w.gitB.apps, foreign)
	w.undeclare(w.own)
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI, "Made by hand": "https://x.example/"})
	w.undeclare(w.b)
	w.mustPass()
	w.want(map[string]string{"Made by hand": "https://x.example/"})
}

// TestGitClient_AnUnreadRegionRemovesNothing: a region that does not answer
// may still hold the declaration.
func TestGitClient_AnUnreadRegionRemovesNothing(t *testing.T) {
	for name, cut := range map[string]func(*gitClientWorld){
		"the list fails": func(w *gitClientWorld) { *w.bFails = true },
		"no client for it": func(w *gitClientWorld) {
			w.regions.Targets = w.regions.Targets[:1]
			w.regions.Unreachable = []string{"b"}
		},
		"no wiring for it": func(w *gitClientWorld) { w.regions.Targets = w.regions.Targets[:1]; w.regions.Unwired = []string{"b"} },
		"the set is unsure": func(w *gitClientWorld) {
			w.regions.Targets = w.regions.Targets[:1]
			w.regions.Undecidable = []string{"b"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := registered(t)
			w.undeclare(w.own)
			w.undeclare(w.b)
			cut(w)
			if _, err := w.pass(); err == nil || !strings.Contains(err.Error(), "no registration is removed") {
				t.Errorf("the pass did not ask for another one: %v", err)
			}
			w.want(map[string]string{boardApp: boardURI})
		})
	}
}

// TestGitClient_Wrong: each wrong declaration registers nothing and says why.
func TestGitClient_Wrong(t *testing.T) {
	with := func(old, new string) string {
		if !strings.Contains(goodGitClient, old) {
			t.Fatalf("no %q in the declaration", old)
		}
		return strings.Replace(goodGitClient, old, new, 1)
	}
	for name, c := range map[string]struct{ namespace, body, reason string }{
		"a wildcard redirect":       {"acme", with("/cb", "/*"), "redirectUri holds a wildcard"},
		"a redirect without TLS":    {"acme", with("https:", "http:"), "redirectUri is not https"},
		"no redirect":               {"acme", with(`"redirectUri":"https://board.example/cb",`, ""), "redirectUri is not https"},
		"a list of redirects":       {"acme", with(`"https://board.example/cb"`, `["https://board.example/cb"]`), "client.json cannot be read"},
		"no scope":                  {"acme", with(`["read:user","write:repository"]`, "[]"), "scopes names none"},
		"a scope of administration": {"acme", with("read:user", "write:admin"), `scope "write:admin" is not one of`},
		"a scope twice":             {"acme", with("write:repository", "read:user"), `scope "read:user" is named twice`},
		"an unknown field":          {"acme", with(`"name"`, `"public":true,"name"`), "unknown field"},
		"the default account":       {"acme", with(`"serviceAccount":"board"`, `"serviceAccount":"default"`), "serviceAccount is not the product's own account"},
		"a name that is a mark":     {"acme", with("Board", "X (globex/board/board)"), "name is not 1 to 60 letters"},
		"another Organization":      {"kube-system", goodGitClient, "is not the namespace of an Organization"},
		"two objects":               {"acme", goodGitClient + "{}", "more than one object"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newGitClientWorld(t, []client.Object{gitClientCM(c.namespace, c.body)}, nil)
			w.mustPass()
			w.want(map[string]string{})
			w.mustPass()
			if got := reasons(t, w.own); len(got) != 1 || !strings.Contains(got[0], c.reason) {
				t.Errorf("reasons after two passes: %q, want one with %q", got, c.reason)
			}
		})
	}
}

// TestGitClient_WrongAfterCorrect: a declaration that became wrong, or that
// the regions hold differently, leaves the earlier registration alone.
func TestGitClient_WrongAfterCorrect(t *testing.T) {
	w := registered(t)
	w.declare([]client.Client{w.b}, strings.Replace(goodGitClient, "/cb", "/new", 1))
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	for _, c := range []client.Client{w.own, w.b} {
		if got := reasons(t, c); len(got) != 1 || !strings.Contains(got[0], "the regions do not declare the same client") {
			t.Errorf("reasons: %q", got)
		}
	}
	w.declare([]client.Client{w.own, w.b}, "{")
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	if len(*w.steps) != 0 {
		t.Errorf("a refused declaration did %v", *w.steps)
	}
}

// TestGitClient_AStoppedPassIsRepaired: the store refused after the Git server
// had issued the secret, or lost it later: the next pass issues a new one.
func TestGitClient_AStoppedPassIsRepaired(t *testing.T) {
	w := newGitClientWorld(t, []client.Object{gitClientCM("acme", goodGitClient)}, nil)
	w.store.failPut = true
	if _, err := w.pass(); err == nil {
		t.Fatal("a secret that is not stored is no error")
	}
	if len(w.store.values) != 0 {
		t.Fatalf("stored: %v", w.store.values)
	}
	w.store.failPut = false
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	delete(w.store.values, "b"+adasPlace)
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	if len(w.gitA.writes) != 0 {
		t.Errorf("the healthy region was written: %v", w.gitA.writes)
	}
	w.idle()
}

// TestGitClient_OneOfTwo: which of two applications of one person the stored
// secret belongs to is not known, so both go and a new one comes.
func TestGitClient_OneOfTwo(t *testing.T) {
	w := registered(t)
	extra := w.gitA.apps[0]
	extra.ID, extra.ClientID = 77, "extra"
	w.gitA.apps, w.gitA.last = append(w.gitA.apps, extra), 77
	w.mustPass()
	if len(w.gitA.apps) != 1 || w.gitA.apps[0].ID != 78 {
		t.Errorf("applications: %+v", w.gitA.apps)
	}
	w.want(map[string]string{boardApp: boardURI})
	w.idle()
}

// TestGitClient_ARegionThatIsDownHoldsNoOther: the pass reports the fault and
// the other region is served.
func TestGitClient_ARegionThatIsDownHoldsNoOther(t *testing.T) {
	w := newGitClientWorld(t, []client.Object{gitClientCM("acme", goodGitClient)}, nil)
	w.gitA.down = true
	if _, err := w.pass(); err == nil || !strings.Contains(err.Error(), "git server of region") {
		t.Errorf("error: %v", err)
	}
	if len(w.gitB.apps) != 1 || w.store.values["b"+adasPlace] == "" {
		t.Errorf("region b: %+v, %v", w.gitB.apps, w.store.values)
	}
	w.gitA.down = false
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
}
