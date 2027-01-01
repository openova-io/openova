package gitea

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// regionGitea is one region's Git server for the follower tests: its own
// organisations, repositories, push mirrors and system webhooks (each region
// has its own database), and the one credential it accepts.
type regionGitea struct {
	mu      sync.Mutex
	auth    string          // the exact Authorization header it accepts
	down    bool            // answers 503 to everything
	refused int             // requests answered 503
	taken   map[string]bool // names a user holds: POST /orgs answers 422 for them
	orgs    map[string]Org
	repos   map[string]repoCreate
	empty   map[string]bool // repositories created empty, no commit pushed yet
	mirrors map[string][]pushMirrorCreate
	lastErr map[string]string // by remote address: the last error of a push mirror
	pushErr map[string]string // by remote address: how the next push ends, empty = it goes through
	syncs   map[string]int
	hooks   []hookJSON
	log     *[]string // shared across regions: the order of the writes
	name    string
}

func newRegionGitea(name, auth string, log *[]string) *regionGitea {
	return &regionGitea{name: name, auth: auth, log: log, orgs: map[string]Org{}, repos: map[string]repoCreate{},
		empty: map[string]bool{}, mirrors: map[string][]pushMirrorCreate{}, syncs: map[string]int{}, lastErr: map[string]string{}}
}

func (g *regionGitea) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.down {
			g.refused++
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != g.auth {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/api/v1")
		parts := strings.Split(strings.Trim(p, "/"), "/")
		write := func(what string) { *g.log = append(*g.log, g.name+" "+what) }
		switch {
		case r.Method == http.MethodDelete && len(parts) == 3 && parts[0] == "repos":
			key := parts[1] + "/" + parts[2]
			delete(g.repos, key)
			delete(g.empty, key)
			delete(g.mirrors, key)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "orgs":
			o, ok := g.orgs[parts[1]]
			if !ok {
				http.Error(w, "no org", http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, o)
		case r.Method == http.MethodPost && p == "/orgs":
			var body orgCreate
			_ = json.NewDecoder(r.Body).Decode(&body)
			if g.taken[body.Username] {
				http.Error(w, `{"message":"user already exists [name: `+body.Username+`]"}`, http.StatusUnprocessableEntity)
				return
			}
			g.orgs[body.Username] = Org{Username: body.Username, Visibility: body.Visibility}
			write("POST org " + body.Username + " " + body.Visibility)
			writeJSON(w, http.StatusCreated, g.orgs[body.Username])
		case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "repos":
			rc, ok := g.repos[parts[1]+"/"+parts[2]]
			if !ok {
				http.Error(w, "no repository", http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, Repo{Name: rc.Name, FullName: parts[1] + "/" + parts[2], Private: rc.Private, Empty: g.empty[parts[1]+"/"+parts[2]]})
		case r.Method == http.MethodGet && p == "/repos/search":
			keys := make([]string, 0, len(g.repos))
			for k := range g.repos {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			type owner struct {
				Login string `json:"login"`
			}
			type found struct {
				Name     string `json:"name"`
				FullName string `json:"full_name"`
				Private  bool   `json:"private"`
				Owner    owner  `json:"owner"`
			}
			data := []found{}
			if r.URL.Query().Get("page") == "1" {
				for _, k := range keys {
					data = append(data, found{Name: g.repos[k].Name, FullName: k, Private: g.repos[k].Private, Owner: owner{Login: strings.SplitN(k, "/", 2)[0]}})
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
		case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "orgs" && parts[2] == "repos":
			if _, ok := g.orgs[parts[1]]; !ok {
				http.Error(w, "no org", http.StatusNotFound)
				return
			}
			var body repoCreate
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.repos[parts[1]+"/"+body.Name] = body
			g.empty[parts[1]+"/"+body.Name] = !body.AutoInit
			write("POST repo " + parts[1] + "/" + body.Name)
			writeJSON(w, http.StatusCreated, Repo{Name: body.Name, FullName: parts[1] + "/" + body.Name, Private: body.Private})
		case len(parts) == 4 && parts[0] == "repos" && parts[3] == "push_mirrors":
			key := parts[1] + "/" + parts[2]
			if r.Method == http.MethodGet {
				out := []pushMirror{}
				for _, m := range g.mirrors[key] {
					out = append(out, pushMirror{RemoteAddress: m.RemoteAddress, LastError: g.lastErr[m.RemoteAddress]})
				}
				writeJSON(w, http.StatusOK, out)
				return
			}
			var body pushMirrorCreate
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.mirrors[key] = append(g.mirrors[key], body)
			write("POST mirror " + key)
			writeJSON(w, http.StatusOK, map[string]string{"remote_address": body.RemoteAddress})
		case r.Method == http.MethodPost && len(parts) == 4 && parts[0] == "repos" && parts[3] == "push_mirrors-sync":
			key := parts[1] + "/" + parts[2]
			g.syncs[key]++
			write("POST sync " + key)
			// As Gitea 1.22.3: the mirrors are pushed one after another inside
			// the request, each stores how its push ended, and the first push
			// that fails ends the request with a 500.
			for _, m := range g.mirrors[key] {
				g.lastErr[m.RemoteAddress] = g.pushErr[m.RemoteAddress]
				if g.lastErr[m.RemoteAddress] != "" {
					http.Error(w, `{"message":"error occurred when syncing push mirror"}`, http.StatusInternalServerError)
					return
				}
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && p == "/admin/hooks":
			writeJSON(w, http.StatusOK, g.hooks)
		case r.Method == http.MethodPost && p == "/admin/hooks":
			var body hookJSON
			_ = json.NewDecoder(r.Body).Decode(&body)
			body.ID = int64(len(g.hooks) + 1)
			g.hooks = append(g.hooks, body)
			write("POST hook " + body.Config["url"])
			writeJSON(w, http.StatusCreated, body)
		default:
			http.Error(w, "unexpected "+r.Method+" "+p, http.StatusTeapot)
		}
	})
}

func (g *regionGitea) set(fn func(*regionGitea)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

// twoRegions starts a writer and one follower region "b" and returns the
// writer's client with that follower, both fakes and the log of writes.
func twoRegions(t *testing.T) (*Client, *regionGitea, *regionGitea, *[]string) {
	t.Helper()
	log := &[]string{}
	writer := newRegionGitea("writer", "token writer-pat", log)
	follower := newRegionGitea("b", "Basic Z2l0ZWFfYWRtaW46YWRtaW4tcGFzc3dvcmQ=", log) // gitea_admin:admin-password
	ws := httptest.NewServer(writer.handler())
	fs := httptest.NewServer(follower.handler())
	t.Cleanup(ws.Close)
	t.Cleanup(fs.Close)
	c := New(ws.URL, "writer-pat")
	c.Followers = []Follower{{Region: "b", BaseURL: fs.URL, Username: "gitea_admin", Password: "admin-password"}}
	return c, writer, follower, log
}

func TestEnsureRepo_CopiesToEveryFollowerThenMirrors_CTL801(t *testing.T) {
	c, writer, follower, log := twoRegions(t)
	writer.set(func(g *regionGitea) { g.orgs["acme"] = Org{Username: "acme", Visibility: "limited"} })

	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "the site", true); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	want := []string{
		"writer POST repo acme/site",
		"b POST org acme limited",
		"b POST repo acme/site",
		"writer POST mirror acme/site",
		"writer POST sync acme/site",
	}
	if strings.Join(*log, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes in this order:\n%s\nwant:\n%s", strings.Join(*log, "\n"), strings.Join(want, "\n"))
	}
	if rc := follower.repos["acme/site"]; !rc.Private || rc.AutoInit {
		t.Errorf("the follower's repository must be private and empty (no auto_init): %+v", rc)
	}
	m := writer.mirrors["acme/site"]
	if len(m) != 1 {
		t.Fatalf("want one push mirror, have %d", len(m))
	}
	wantAddr := c.Followers[0].BaseURL + "/acme/site.git"
	if m[0].RemoteAddress != wantAddr || m[0].RemoteUsername != "gitea_admin" || m[0].RemotePassword != "admin-password" ||
		!m[0].SyncOnCommit || m[0].Interval != "8h0m0s" {
		t.Errorf("push mirror %+v, want address %s, the admin credential, sync on commit, interval 8h0m0s", m[0], wantAddr)
	}

	// A copy in place is not made again by the same client.
	*log = nil
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "the site", true); err != nil {
		t.Fatalf("second EnsureRepo: %v", err)
	}
	if len(*log) != 0 {
		t.Errorf("a second EnsureRepo wrote %v", *log)
	}
}

// A repository deleted and made again under the same name is copied again: the
// memory of the first copy goes with it (ACC-639).
func TestDeleteRepo_ARepositoryMadeAgainIsCopiedAgain(t *testing.T) {
	c, writer, follower, log := twoRegions(t)
	writer.set(func(g *regionGitea) { g.orgs["acme"] = Org{Username: "acme", Visibility: "limited"} })
	ctx := context.Background()
	if _, err := c.EnsureRepo(ctx, "acme", "work", "", true); err != nil {
		t.Fatal(err)
	}
	for _, region := range c.OAuthRegions() {
		if err := region.Client.DeleteRepo(ctx, "acme", "work"); err != nil {
			t.Fatal(err)
		}
	}
	if len(writer.repos)+len(follower.repos) != 0 {
		t.Fatalf("still there: %v, %v", writer.repos, follower.repos)
	}
	*log = nil
	if _, err := c.EnsureRepo(ctx, "acme", "work", "", true); err != nil {
		t.Fatal(err)
	}
	want := "writer POST repo acme/work\nb POST repo acme/work\nwriter POST mirror acme/work\nwriter POST sync acme/work"
	if got := strings.Join(*log, "\n"); got != want {
		t.Errorf("the second repository of the name wrote:\n%s\nwant:\n%s", got, want)
	}
}

func TestEnsureRepo_ALostFollowerNeverFailsTheWriter_CTL801(t *testing.T) {
	c, writer, follower, log := twoRegions(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c.memo.now = func() time.Time { return now }
	writer.set(func(g *regionGitea) { g.orgs["acme"] = Org{Username: "acme", Visibility: "private"} })
	follower.set(func(g *regionGitea) { g.down = true })

	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", true); err != nil {
		t.Fatalf("EnsureRepo with the follower down: %v", err)
	}
	if strings.Join(*log, "|") != "writer POST repo acme/site" || len(writer.mirrors["acme/site"]) != 0 {
		t.Fatalf("with the follower down only the writer's repository is made, have %v and mirrors %v", *log, writer.mirrors)
	}

	// Within a minute the follower is not tried again, even when it is back.
	follower.set(func(g *regionGitea) { g.down = false })
	*log = nil
	now = now.Add(30 * time.Second)
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", true); err != nil {
		t.Fatal(err)
	}
	if len(*log) != 0 {
		t.Fatalf("the follower was tried again within a minute: %v", *log)
	}

	// After it, the next call makes the copy.
	now = now.Add(31 * time.Second)
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", true); err != nil {
		t.Fatal(err)
	}
	want := "b POST org acme private|b POST repo acme/site|writer POST mirror acme/site|writer POST sync acme/site"
	if strings.Join(*log, "|") != want {
		t.Fatalf("writes %v, want %s", *log, want)
	}
}

func TestEnsureRepo_AnExistingMirrorIsPushedNotDuplicated_CTL801(t *testing.T) {
	c, writer, follower, log := twoRegions(t)
	addr := c.Followers[0].BaseURL + "/acme/site.git"
	writer.set(func(g *regionGitea) {
		g.orgs["acme"] = Org{Username: "acme"}
		g.repos["acme/site"] = repoCreate{Name: "site", Private: true}
		g.mirrors["acme/site"] = []pushMirrorCreate{{RemoteAddress: addr}}
	})
	follower.set(func(g *regionGitea) {
		g.orgs["acme"] = Org{Username: "acme"}
		g.repos["acme/site"] = repoCreate{Name: "site", Private: true}
	})
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", true); err != nil {
		t.Fatal(err)
	}
	if strings.Join(*log, "|") != "writer POST sync acme/site" {
		t.Fatalf("writes %v, want only the push", *log)
	}
}

func TestEnsureRepo_NoFollowerNoCopy_CTL801(t *testing.T) {
	c, writer, _, log := twoRegions(t)
	c.Followers = nil
	writer.set(func(g *regionGitea) { g.orgs["acme"] = Org{Username: "acme"} })
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(*log, "|") != "writer POST repo acme/site" {
		t.Fatalf("writes %v", *log)
	}
}

func TestEnsureSystemHook_KeptOnEveryFollower_CTL801(t *testing.T) {
	c, writer, follower, _ := twoRegions(t)
	const hookURL = "http://webhook-receiver.flux-system.svc.cluster.local/hook/abc"
	hook, err := c.EnsureSystemHook(context.Background(), hookURL, "s3cret")
	if err != nil || hook.URL != hookURL {
		t.Fatalf("EnsureSystemHook: %+v %v", hook, err)
	}
	for _, g := range []*regionGitea{writer, follower} {
		if len(g.hooks) != 1 || g.hooks[0].Config["url"] != hookURL || g.hooks[0].Config["secret"] != "s3cret" || g.hooks[0].Config["is_system_webhook"] != "true" {
			t.Errorf("region %s has hooks %+v", g.name, g.hooks)
		}
	}

	// A follower that fails returns an error naming it, after the writer's
	// webhook is in place: the caller retries.
	follower.set(func(g *regionGitea) { g.down = true; g.hooks = nil })
	hook, err = c.EnsureSystemHook(context.Background(), hookURL, "s3cret")
	if err == nil || !strings.Contains(err.Error(), "follower region b") || hook.URL != hookURL {
		t.Fatalf("with the follower down: hook %+v, err %v", hook, err)
	}
}

func TestFollowersFromEnv_CTL801(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	full := map[string]string{"SOVEREIGN_REPLICA_REGION": "hw-b-rtz-prod", "GITEA_ADMIN_USERNAME": "gitea_admin", "GITEA_ADMIN_PASSWORD": "pw"}
	got, err := FollowersFromEnv(env(full))
	want := Follower{Region: "hw-b-rtz-prod", BaseURL: "http://gitea-hw-b-rtz-prod.gitea.svc.cluster.local:3000", Username: "gitea_admin", Password: "pw"}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("FollowersFromEnv = %+v, %v, want [%+v]", got, err, want)
	}
	c, err := NewWithFollowers("http://writer", "pat", env(full))
	if err != nil || len(c.Followers) != 1 || c.Followers[0] != want || c.Token != "pat" || c.memo == nil {
		t.Fatalf("NewWithFollowers = %+v, %v, want the follower %+v, the token and a memo", c, err, want)
	}
	two := map[string]string{"SOVEREIGN_REPLICA_REGION": "b, c", "GITEA_ADMIN_USERNAME": "u", "GITEA_ADMIN_PASSWORD": "p"}
	if got, err := FollowersFromEnv(env(two)); err != nil || len(got) != 2 || got[0].Region != "b" || got[1].Region != "c" {
		t.Fatalf("two regions: %+v, %v", got, err)
	}
	// One region: no follower named, none, whatever the credential.
	for _, m := range []map[string]string{{}, {"GITEA_ADMIN_USERNAME": "u", "GITEA_ADMIN_PASSWORD": "p"}, {"SOVEREIGN_REPLICA_REGION": " "}} {
		if got, err := FollowersFromEnv(env(m)); got != nil || err != nil {
			t.Errorf("no follower named (%v): %+v, %v, want none and no error", m, got, err)
		}
	}
	// A follower named and the credential empty: an error naming the region
	// and the Secret, never a silent nil.
	for _, missing := range []string{"GITEA_ADMIN_USERNAME", "GITEA_ADMIN_PASSWORD"} {
		m := map[string]string{}
		for k, v := range full {
			m[k] = v
		}
		delete(m, missing)
		got, err := FollowersFromEnv(env(m))
		if got != nil || err == nil || !strings.Contains(err.Error(), "hw-b-rtz-prod") || !strings.Contains(err.Error(), "catalyst-gitea-token") {
			t.Errorf("without %s: %+v, %v, want an error naming the region and catalyst-gitea-token", missing, got, err)
		}
		if c, err := NewWithFollowers("http://writer", "pat", env(m)); c != nil || err == nil {
			t.Errorf("NewWithFollowers without %s: %+v, %v, want the error", missing, c, err)
		}
	}
}

func TestMustNewWithFollowers_AMissingCredentialStopsThePod_CTL801(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	code := -1
	exit = func(c int) { code = c }
	t.Cleanup(func() { exit = os.Exit })
	env := map[string]string{"SOVEREIGN_REPLICA_REGION": "hw-b"}
	getenv := func(k string) string { return env[k] }

	if c := MustNewWithFollowers("http://writer", "pat", getenv); c != nil || code != 2 {
		t.Fatalf("a follower named without the credential: client %+v, exit %d, want no client and exit 2", c, code)
	}
	if out := logged.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "hw-b") || !strings.Contains(out, "catalyst-gitea-token") {
		t.Fatalf("want one error-level line naming the region and the Secret, logged %q", out)
	}

	code = -1
	env["GITEA_ADMIN_USERNAME"], env["GITEA_ADMIN_PASSWORD"] = "gitea_admin", "pw"
	if c := MustNewWithFollowers("http://writer", "pat", getenv); c == nil || len(c.Followers) != 1 || code != -1 {
		t.Fatalf("with the credential: client %+v, exit %d, want the follower and no exit", c, code)
	}
	delete(env, "SOVEREIGN_REPLICA_REGION")
	if c := MustNewWithFollowers("http://writer", "pat", getenv); c == nil || len(c.Followers) != 0 || code != -1 {
		t.Fatalf("one region: client %+v, exit %d, want a client without followers and no exit", c, code)
	}
}

func TestFollowerReconcile_ARepositoryMissedWhileTheFollowerWasDownIsCopiedAtTheNextInterval_CTL801(t *testing.T) {
	c, writer, follower, log := twoRegions(t)
	writer.set(func(g *regionGitea) {
		g.orgs["acme"] = Org{Username: "acme", Visibility: "private"}
		g.orgs["openova"] = Org{Username: "openova", Visibility: "public"}
		g.repos["openova/openova"] = repoCreate{Name: "openova"} // the cutover's own copy: never mirrored
		g.repos["alice/notes"] = repoCreate{Name: "notes"}       // owned by a user: never mirrored
	})
	follower.set(func(g *regionGitea) { g.down = true })
	if _, err := c.EnsureRepo(context.Background(), "acme", "site", "", true); err != nil {
		t.Fatalf("EnsureRepo with the follower down: %v", err)
	}
	follower.set(func(g *regionGitea) { g.refused = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.RunFollowerReconcile(ctx, 50*time.Millisecond); close(done) }()
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if cond() {
				return
			}
		}
		cancel()
		t.Fatalf("timed out waiting for %s; writes %v", what, *log)
	}
	refused := func() (n int) { follower.set(func(g *regionGitea) { n = g.refused }); return n }
	waitFor("a pass that meets the follower down", func() bool { return refused() > 0 })
	follower.set(func(g *regionGitea) { g.down = false })
	copied := func() (ok bool) {
		writer.set(func(g *regionGitea) { ok = len(g.mirrors["acme/site"]) == 1 && g.syncs["acme/site"] > 0 })
		return ok
	}
	waitFor("the copy at a later pass", copied)
	cancel()
	<-done

	follower.set(func(g *regionGitea) {
		if g.orgs["acme"].Visibility != "private" || g.repos["acme/site"].Name != "site" || !g.repos["acme/site"].Private || g.repos["acme/site"].AutoInit {
			t.Errorf("the follower holds %+v and %+v, want the private organisation and an empty private repository", g.orgs, g.repos)
		}
		if _, ok := g.repos["openova/openova"]; ok {
			t.Errorf("openova/openova was copied: the cutover copies it into each region itself")
		}
		if _, ok := g.repos["alice/notes"]; ok {
			t.Errorf("a repository owned by a user was copied")
		}
	})
	writer.set(func(g *regionGitea) {
		if m := g.mirrors["acme/site"]; m[0].RemoteAddress != c.Followers[0].BaseURL+"/acme/site.git" || !m[0].SyncOnCommit || m[0].Interval != "8h0m0s" {
			t.Errorf("push mirror %+v", m[0])
		}
		if len(g.mirrors["openova/openova"]) != 0 || len(g.mirrors["alice/notes"]) != 0 {
			t.Errorf("mirrors of repositories that are never mirrored: %v", g.mirrors)
		}
	})

	// A copy in place that holds commits: a pass writes nothing and pushes nothing.
	follower.set(func(g *regionGitea) { g.empty["acme/site"] = false })
	writer.set(func(g *regionGitea) { *g.log = nil })
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*log) != 0 {
		t.Fatalf("a pass over a copy in place wrote %v", *log)
	}
	// A copy in place still empty (the first push was missed): a pass pushes.
	follower.set(func(g *regionGitea) { g.empty["acme/site"] = true })
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(*log, "|") != "writer POST sync acme/site" {
		t.Fatalf("a pass over an empty copy wrote %v, want only the push", *log)
	}
	if d, err := FollowerReconcileIntervalFromEnv(func(string) string { return "" }); err != nil || d != 10*time.Minute {
		t.Errorf("default interval %v %v, want 10m0s", d, err)
	}
	if _, err := FollowerReconcileIntervalFromEnv(func(string) string { return "soon" }); err == nil {
		t.Errorf("an interval that is not a duration must be an error")
	}
}

// A repository the follower refuses (a user there holds its organisation's
// name, so the organisation cannot be made) is skipped and the pass goes on
// with the repositories after it; a follower that does not answer is given up
// for the rest of the pass after its first request.
func TestFollowerReconcile_ARepositoryTheFollowerRefusesDoesNotStopTheOthers_CTL801(t *testing.T) {
	c, writer, follower, _ := twoRegions(t)
	writer.set(func(g *regionGitea) {
		g.orgs["aaa"] = Org{Username: "aaa", Visibility: "private"}
		g.orgs["bbb"] = Org{Username: "bbb", Visibility: "private"}
		g.repos["aaa/one"] = repoCreate{Name: "one", Private: true}
		g.repos["bbb/two"] = repoCreate{Name: "two", Private: true}
	})
	follower.set(func(g *regionGitea) { g.taken = map[string]bool{"aaa": true} })
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatalf("a pass with one refused repository: %v", err)
	}
	follower.set(func(g *regionGitea) {
		if _, ok := g.repos["bbb/two"]; !ok {
			t.Errorf("bbb/two, sorted after the refused aaa/one, was not copied: the follower holds %v", g.repos)
		}
	})
	writer.set(func(g *regionGitea) {
		if len(g.mirrors["bbb/two"]) != 1 || len(g.mirrors["aaa/one"]) != 0 {
			t.Errorf("push mirrors %v, want one for bbb/two and none for aaa/one", g.mirrors)
		}
	})
	follower.set(func(g *regionGitea) { g.down, g.refused = true, 0 })
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatalf("a pass with the follower down: %v", err)
	}
	follower.set(func(g *regionGitea) {
		if g.refused != 1 {
			t.Errorf("a follower that answers 503 got %d requests in one pass, want 1", g.refused)
		}
	})
}

// refusedAhead is the last error of a push mirror as Gitea stores it: git's
// error output with the reason of the hook pre-push in it. The phrase is
// written out: platform/gitea/chart/tests/mirror-hooks.sh asserts the same one
// on what the hook prints.
const refusedAhead = "gitea-mirror: the follower region is ahead of the writer: it holds refs/heads/main at 0123456789abcdef0123456789abcdef01234567, which this Git server lacks. Nothing was pushed.\nerror: failed to push some refs\n"

// aheadFixture: acme/held and acme/other are on both regions with their push
// mirrors; the last push of acme/held ended with lastErr and so does the next.
func aheadFixture(t *testing.T, lastErr string) (*Client, *regionGitea, *regionGitea, *bytes.Buffer) {
	t.Helper()
	c, writer, follower, _ := twoRegions(t)
	addr := c.Followers[0].BaseURL + "/acme/"
	for _, g := range []*regionGitea{writer, follower} {
		g.set(func(g *regionGitea) {
			g.orgs["acme"] = Org{Username: "acme"}
			g.repos["acme/held"] = repoCreate{Name: "held", Private: true}
			g.repos["acme/other"] = repoCreate{Name: "other", Private: true}
		})
	}
	writer.set(func(g *regionGitea) {
		g.mirrors["acme/held"] = []pushMirrorCreate{{RemoteAddress: addr + "held.git"}}
		g.mirrors["acme/other"] = []pushMirrorCreate{{RemoteAddress: addr + "other.git"}}
		g.lastErr[addr+"held.git"] = lastErr
		g.pushErr = map[string]string{addr + "held.git": lastErr}
	})
	logs := &bytes.Buffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return c, writer, follower, logs
}

// The writer's Git server refuses a push to a follower that is ahead; each
// pass of the follower reconcile asks for the push again, names the repository,
// the ref and the commit as a fault while it is refused, and goes on with the
// other repositories: acme/later, sorted after it, is copied in the same pass.
// Once the push goes through, that pass names no fault.
func TestFollowerReconcile_AFollowerThatIsAheadIsNamed_CTL615(t *testing.T) {
	c, writer, follower, logs := aheadFixture(t, refusedAhead)
	writer.set(func(g *regionGitea) { g.repos["acme/later"] = repoCreate{Name: "later", Private: true} })
	pass := func(n int, summary string) {
		t.Helper()
		logs.Reset()
		if err := c.ReconcileFollowers(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), summary) {
			t.Errorf("pass %d does not log %q:\n%s", n, summary, logs)
		}
		writer.set(func(g *regionGitea) {
			if g.syncs["acme/held"] != n || g.syncs["acme/other"] != 0 || g.syncs["acme/later"] != 1 {
				t.Errorf("after pass %d the pushes asked for are %v, want one for each pass for acme/held, none for acme/other and the first one for acme/later", n, g.syncs)
			}
		})
	}
	for n, summary := range []string{"copiesMade=1 copiesInPlace=1 copiesRefused=1 followersLost=0", "copiesMade=0 copiesInPlace=2 copiesRefused=1 followersLost=0"} {
		pass(n+1, summary)
		follower.set(func(g *regionGitea) { g.empty["acme/later"] = false }) // its first push filled it
		for _, want := range []string{"level=WARN", "repository=acme/held", "region=b", "refs/heads/main at 0123456789abcdef0123456789abcdef01234567"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("pass %d does not log %q:\n%s", n+1, want, logs)
			}
		}
		if strings.Contains(logs.String(), "failed to push some refs") {
			t.Errorf("pass %d logs more than the reason of the refusal:\n%s", n+1, logs)
		}
	}
	// The commit is on the writer, or gone from the follower: nothing else
	// asks for a push, the next pass does and the mirror resumes.
	writer.set(func(g *regionGitea) { g.pushErr = nil })
	pass(3, "copiesMade=0 copiesInPlace=3 copiesRefused=0 followersLost=0")
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("the fault is still named by the pass whose push went through:\n%s", logs)
	}
	pass(3, "copiesMade=0 copiesInPlace=3 copiesRefused=0 followersLost=0") // in step: no further push
}

// A repository held for one follower region is that region's fault only: a
// second region whose push the same request did not reach is neither named as
// ahead nor given up for the pass or put into back-off.
func TestFollowers_OneThatIsAheadIsNotTheFaultOfAnother_CTL615(t *testing.T) {
	c, writer, _, logs := aheadFixture(t, refusedAhead)
	third := newRegionGitea("c", "Basic Z2l0ZWFfYWRtaW46YWRtaW4tcGFzc3dvcmQ=", &[]string{})
	ts := httptest.NewServer(third.handler())
	t.Cleanup(ts.Close)
	c.Followers = append(c.Followers, Follower{Region: "c", BaseURL: ts.URL, Username: "gitea_admin", Password: "admin-password"})

	if _, err := c.EnsureRepo(context.Background(), "acme", "held", "", true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "region=c repository=acme/held err=\"gitea: the follower region is ahead") {
		t.Errorf("region c is named as ahead, region b is:\n%s", logs)
	}
	if _, err := c.EnsureRepo(context.Background(), "acme", "other", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := third.repos["acme/other"]; !ok {
		t.Errorf("region c was put into back-off for a push region b refused:\n%s", logs)
	}

	third.set(func(g *regionGitea) { g.repos, g.empty = map[string]repoCreate{}, map[string]bool{} })
	writer.set(func(g *regionGitea) { g.repos["acme/later"] = repoCreate{Name: "later", Private: true} })
	logs.Reset()
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"acme/held", "acme/other", "acme/later"} {
		if _, ok := third.repos[repo]; !ok {
			t.Errorf("the pass did not copy %s to region c:\n%s", repo, logs)
		}
	}
	if !strings.Contains(logs.String(), "followersLost=0") {
		t.Errorf("a region was given up for the pass:\n%s", logs)
	}
}

// Any other last error is not a fault here: decision record 0027 does not
// take it as a health signal.
func TestFollowerReconcile_AnotherLastErrorIsNotAFault_CTL615(t *testing.T) {
	c, _, _, logs := aheadFixture(t, "fatal: unable to access the remote: time-out")
	if err := c.ReconcileFollowers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "copiesInPlace=2 copiesRefused=0") {
		t.Errorf("a last error that names no follower ahead was judged:\n%s", logs)
	}
}

// EnsureRepo names the fault too, still asks for the push (the writer may hold
// the commits by now), and the repository that is held does not delay the
// copies of the others.
func TestEnsureRepo_AFollowerThatIsAheadDoesNotDelayTheOthers_CTL615(t *testing.T) {
	c, writer, _, logs := aheadFixture(t, refusedAhead)
	for _, repo := range []string{"held", "other"} {
		if _, err := c.EnsureRepo(context.Background(), "acme", repo, "", true); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(logs.String(), "repository=acme/held") {
		t.Errorf("the follower that is ahead is not named:\n%s", logs)
	}
	writer.set(func(g *regionGitea) {
		if g.syncs["acme/held"] != 1 || g.syncs["acme/other"] != 1 { // acme/other: the region is not in back-off
			t.Errorf("pushes %v, want one for each repository", g.syncs)
		}
	})
}
