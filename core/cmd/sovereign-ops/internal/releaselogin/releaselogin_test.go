package releaselogin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake values the fake server accepts; none may reach an error, the log
// or the evidence (noLeak).
const (
	fakeAdmin = "ADMINPW"
	fakeJWT   = "THEJWT"
	fakeBao   = "BAOTOKEN"
	entryPath = "flux-system/sa/release-sync/registry-login/e1"
	fullName  = "robot$release-sync-fsn1"
)

var leakWords = []string{"SECRET-", fakeAdmin, fakeJWT, fakeBao, "BODYLEAK"}

// okStatus is the status of each step's success.
var okStatus = map[string]int{"login": 200, "metadata": 200, "list": 200, "create": 201, "update": 200, "rotate": 200, "write": 200}

// fake is OpenBao below /bao and Harbor below /harbor of one server.
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	srv     *httptest.Server
	robots  []robot
	logins  map[int64]string
	nextID  int64
	issued  int
	version int
	entry   map[string]string
	created *robot
	calls   []string
	puts    []string
	n       map[string]int
	fail    map[string]bool   // step or step#n: status 500 with a body
	raw     map[string]string // step or step#n: the success status with this body
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, logins: map[int64]string{}, nextID: 100, n: map[string]int{}, fail: map[string]bool{}, raw: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) add(r robot) { f.robots = append(f.robots, r) }

func (f *fake) answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func strict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	p := r.URL.Path
	robotID := regexp.MustCompile(`^/harbor/api/v2\.0/robots/([0-9]+)$`).FindStringSubmatch(p)
	var step string
	switch {
	case r.Method == http.MethodPost && p == "/bao/v1/auth/kubernetes/login":
		step = "login"
	case r.Method == http.MethodGet && p == "/bao/v1/mounted/metadata/"+entryPath:
		step = "metadata"
	case r.Method == http.MethodGet && p == "/harbor/api/v2.0/robots":
		step = "list"
	case r.Method == http.MethodPost && p == "/harbor/api/v2.0/robots":
		step = "create"
	case r.Method == http.MethodPut && robotID != nil:
		step = "update"
	case r.Method == http.MethodPatch && robotID != nil:
		step = "rotate"
	case r.Method == http.MethodPost && p == "/bao/v1/mounted/data/"+entryPath:
		step = "write"
	default:
		f.t.Errorf("unexpected call %s %s", r.Method, p)
		f.answer(w, 404, nil)
		return
	}
	if r.Method == http.MethodGet && len(body) > 0 {
		f.answer(w, 400, nil)
		return
	}
	if len(body) > 0 && r.Header.Get("Content-Type") != "application/json" {
		f.answer(w, 415, nil)
		return
	}
	_, vault := r.Header["X-Vault-Token"]
	_, basic := r.Header["Authorization"]
	user, pw, _ := r.BasicAuth()
	switch {
	case strings.HasPrefix(p, "/harbor/"):
		if vault || user != "admin" || pw != fakeAdmin {
			f.answer(w, 403, nil)
			return
		}
	case step == "login":
		if vault || basic {
			f.answer(w, 403, nil)
			return
		}
	default:
		if basic || r.Header.Get("X-Vault-Token") != fakeBao {
			f.answer(w, 403, nil)
			return
		}
	}
	f.calls = append(f.calls, step)
	f.n[step]++
	key := step + "#" + strconv.Itoa(f.n[step])
	if f.fail[step] || f.fail[key] {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "BODYLEAK SECRET-x")
		return
	}
	if b, ok := f.raw[key]; ok {
		w.WriteHeader(okStatus[step])
		_, _ = io.WriteString(w, b)
		return
	}
	if b, ok := f.raw[step]; ok {
		w.WriteHeader(okStatus[step])
		_, _ = io.WriteString(w, b)
		return
	}
	switch step {
	case "login":
		var in map[string]string
		if strict(body, &in) != nil || !reflect.DeepEqual(in, map[string]string{"role": "producer-release-sync-login", "jwt": fakeJWT}) {
			f.answer(w, 403, nil)
			return
		}
		f.answer(w, 200, map[string]any{"auth": map[string]string{"client_token": fakeBao}})
	case "metadata":
		if f.version == 0 {
			w.WriteHeader(404) // OpenBao: no entry, no body
			return
		}
		f.answer(w, 200, map[string]any{"data": map[string]int{"current_version": f.version}})
	case "list":
		q := r.URL.Query()
		page, err := strconv.Atoi(q.Get("page"))
		if err != nil || page < 1 || q.Get("page_size") != "100" || (page-1)*100 > len(f.robots) {
			f.answer(w, 400, nil)
			return
		}
		out := []robot{}
		out = append(out, f.robots[(page-1)*100:min(page*100, len(f.robots))]...)
		f.answer(w, 200, out)
	case "create":
		var in robot
		if strict(body, &in) != nil || in.ID != 0 || strings.Contains(in.Name, "$") {
			f.answer(w, 400, nil)
			return
		}
		f.created = &in
		stored := in
		stored.ID, stored.Name = f.nextID, "robot$"+in.Name
		f.nextID++
		f.robots = append(f.robots, stored)
		f.issued++
		f.logins[stored.ID] = fmt.Sprintf("SECRET-%d", f.issued)
		f.answer(w, 201, map[string]any{"id": stored.ID, "name": stored.Name, "secret": f.logins[stored.ID]})
	case "update", "rotate":
		id, _ := strconv.ParseInt(robotID[1], 10, 64)
		i := slicesIndex(f.robots, id)
		if i < 0 {
			f.answer(w, 404, nil)
			return
		}
		if step == "rotate" {
			if string(body) != `{"secret":""}` {
				f.answer(w, 400, nil)
				return
			}
			f.issued++
			f.logins[id] = fmt.Sprintf("SECRET-%d", f.issued)
			f.answer(w, 200, map[string]string{"secret": f.logins[id]})
			return
		}
		var in robot
		if strict(body, &in) != nil || in.ID != id || in.Name != f.robots[i].Name || in.Level != f.robots[i].Level {
			f.answer(w, 400, nil)
			return
		}
		f.robots[i] = in
		f.puts = append(f.puts, in.Description)
		w.WriteHeader(200)
	case "write":
		var in struct {
			Data map[string]string `json:"data"`
		}
		if strict(body, &in) != nil {
			f.answer(w, 400, nil)
			return
		}
		f.version++
		f.entry = in.Data
		f.answer(w, 200, map[string]any{"data": map[string]int{"version": f.version}})
	}
}

func slicesIndex(rs []robot, id int64) int {
	for i := range rs {
		if rs[i].ID == id {
			return i
		}
	}
	return -1
}

var perms = []Permission{{Kind: "project", Namespace: "openova-io", Access: []Access{{"repository", "push"}, {"repository", "pull"}}}}

func (f *fake) config() Config {
	return Config{HarborURL: f.srv.URL + "/harbor", Host: "registry.t1.omani.works", Robot: "release-sync-fsn1", Permissions: perms,
		BaoAddr: f.srv.URL + "/bao", BaoRole: "producer-release-sync-login", JWTPath: "/unused", BaoPath: entryPath}
}

// ours is the robot of the run as Harbor lists it.
func ours(d string) robot {
	return robot{ID: 7, Name: fullName, Description: d, Level: "system", Duration: -1, Permissions: perms}
}

func noLeak(t *testing.T, err error, log string, ev []string) {
	t.Helper()
	all := log + strings.Join(ev, "\n")
	if err != nil {
		all += err.Error()
	}
	for _, w := range leakWords {
		if strings.Contains(all, w) {
			t.Errorf("%q leaks into the error, the log or the evidence: %s", w, all)
		}
	}
}

func ensure(t *testing.T, f *fake, c Config) ([]string, string, error) {
	t.Helper()
	f.calls = nil
	var log bytes.Buffer
	ev, err := Ensure(context.Background(), c, f.srv.Client(), fakeJWT, fakeAdmin, &log)
	noLeak(t, err, log.String(), ev)
	return ev, log.String(), err
}

func held(v int) string {
	return fmt.Sprintf("the robot %s may push and pull the project openova-io of registry.t1.omani.works; its login is at mounted/%s, version %d", fullName, entryPath, v)
}

func wantEntry(login string) map[string]string {
	a := base64.StdEncoding.EncodeToString([]byte(fullName + ":" + login))
	return map[string]string{"config": `{"auths":{"registry.t1.omani.works":{"auth":"` + a + `","password":"` + login + `","username":"robot$release-sync-fsn1"}}}`}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

func TestEnsureCreatesThenChangesNothing(t *testing.T) {
	f := newFake(t)
	ev, log, err := ensure(t, f, f.config())
	if err != nil {
		t.Fatal(err)
	}
	same(t, "calls", f.calls, []string{"login", "metadata", "list", "create", "write", "update"})
	same(t, "created", *f.created, robot{Name: "release-sync-fsn1", Description: desc(0), Level: "system", Duration: -1, Permissions: perms})
	same(t, "descriptions written", f.puts, []string{desc(1)})
	same(t, "entry", f.entry, wantEntry("SECRET-1"))
	same(t, "evidence", ev, []string{held(1)})
	same(t, "log", log, "release-login: created the robot "+fullName+"\nrelease-login: "+held(1)+"\n")

	ev, log, err = ensure(t, f, f.config())
	if err != nil {
		t.Fatal(err)
	}
	same(t, "second run calls", f.calls, []string{"login", "metadata", "list"})
	same(t, "second run evidence", ev, []string{"nothing to do: " + held(1)})
	same(t, "second run log", log, "release-login: nothing to do: "+held(1)+"\n")
	same(t, "version", f.version, 1)
}

func TestEnsureRotatesALoginTheEntryDoesNotHold(t *testing.T) {
	broken := ours(desc(2))
	broken.Disable, broken.Duration = true, 30
	broken.Permissions = []Permission{{Kind: "project", Namespace: "*", Access: []Access{{"repository", "delete"}}}}
	for _, tc := range []struct {
		name    string
		r       robot
		version int
	}{
		{"the robot names version 0 and there is no entry", ours(desc(0)), 0},
		{"the entry moved past the robot's version", ours(desc(1)), 2},
		{"a robot made by hand", ours("made by hand"), 1},
		{"the entry is gone", ours(desc(3)), 0},
		{"a disabled robot with other rights", broken, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.add(tc.r)
			f.version = tc.version
			ev, log, err := ensure(t, f, f.config())
			if err != nil {
				t.Fatal(err)
			}
			v := tc.version + 1
			same(t, "calls", f.calls, []string{"login", "metadata", "list", "update", "rotate", "write", "update"})
			same(t, "descriptions written", f.puts, []string{desc(0), desc(v)})
			same(t, "entry", f.entry, wantEntry("SECRET-1"))
			same(t, "robot", f.robots, []robot{ours(desc(v))})
			same(t, "evidence", ev, []string{held(v)})
			same(t, "log", log, fmt.Sprintf("release-login: rotated the login of the robot %s: the entry mounted/%s at version %d does not hold it\nrelease-login: %s\n", fullName, entryPath, tc.version, held(v)))
		})
	}
}

func TestEnsureCorrectsTheRightsAndKeepsTheLogin(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*robot)
		line string
	}{
		{"disabled", func(r *robot) { r.Disable = true }, "corrected the rights of the robot: "},
		{"a duration", func(r *robot) { r.Duration = 30 }, "corrected the rights of the robot: "},
		{"every project", func(r *robot) {
			r.Permissions = []Permission{{Kind: "project", Namespace: "*", Access: perms[0].Access}}
		}, "corrected the rights of the robot: "},
		{"delete as well", func(r *robot) {
			r.Permissions = []Permission{{Kind: "project", Namespace: "openova-io", Access: append([]Access{{"repository", "delete"}}, perms[0].Access...)}}
		}, "corrected the rights of the robot: "},
		{"pull listed before push", func(r *robot) {
			r.Permissions = []Permission{{Kind: "project", Namespace: "openova-io", Access: []Access{{"repository", "pull"}, {"repository", "push"}}}}
		}, "nothing to do: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			r := ours(desc(2))
			tc.edit(&r)
			f.add(r)
			f.version = 2
			ev, log, err := ensure(t, f, f.config())
			if err != nil {
				t.Fatal(err)
			}
			calls, puts, robots := []string{"login", "metadata", "list", "update"}, []string{desc(2)}, []robot{ours(desc(2))}
			if tc.line == "nothing to do: " {
				calls, puts, robots = calls[:3], nil, []robot{r}
			}
			same(t, "calls", f.calls, calls)
			same(t, "descriptions written", f.puts, puts)
			same(t, "robot", f.robots, robots)
			same(t, "version", f.version, 2)
			same(t, "entry", f.entry, map[string]string(nil))
			same(t, "evidence", ev, []string{tc.line + held(2)})
			same(t, "log", log, "release-login: "+tc.line+held(2)+"\n")
		})
	}
}

func others(n int) []robot {
	out := make([]robot, n)
	for i := range out {
		out[i] = robot{ID: int64(1000 + i), Name: fmt.Sprintf("robot$other-%d", i), Level: "system", Duration: -1}
	}
	return out
}

func TestEnsureFindsOnlyItsSystemRobot(t *testing.T) {
	mine := ours(desc(1))
	bare := mine
	bare.Name = "bot$release-sync-fsn1"
	project := mine
	project.Level = "project"
	other := mine
	other.Name = "robot$release-sync-dmm2"
	created := []string{"login", "metadata", "list", "create", "write", "update"}
	for _, tc := range []struct {
		name   string
		robots []robot
		calls  []string
	}{
		{"a project robot of the same name is not it", []robot{project}, created},
		{"the robot of another region is not it", []robot{other}, created},
		{"the last $ segment names it", []robot{bare}, []string{"login", "metadata", "list"}},
		{"on the second page", append(others(120), append([]robot{mine}, others(29)...)...), []string{"login", "metadata", "list", "list"}},
		{"a full first page and an empty second", others(100), append([]string{"login", "metadata", "list", "list"}, created[3:]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.robots = tc.robots
			f.version = 1
			if _, _, err := ensure(t, f, f.config()); err != nil {
				t.Fatal(err)
			}
			same(t, "calls", f.calls, tc.calls)
		})
	}
}

func TestEnsureNamesTheStepThatFailed(t *testing.T) {
	login := "log in to OpenBao as role producer-release-sync-login: "
	meta := "read the version of mounted/" + entryPath + ": "
	list := "list the robots of Harbor: "
	create := "create the robot release-sync-fsn1: "
	update := "update the robot " + fullName + ": "
	rotate := "rotate the login of the robot 7: "
	write := "write mounted/" + entryPath + ": "
	status := "the answer is status 500"
	notJSON := "the answer is not the expected JSON"
	fresh := func(*fake) {}
	v1 := func(f *fake) { f.version = 1 }
	stale := func(f *fake) { f.add(ours(desc(0))) }
	disabled := func(f *fake) {
		r := ours(desc(1))
		r.Disable = true
		f.add(r)
		f.version = 1
	}
	full := func(f *fake) { f.robots = others(100) }
	c := []string{"login", "metadata", "list", "create", "write", "update"}
	s := []string{"login", "metadata", "list", "update", "rotate", "write", "update"}
	for _, tc := range []struct {
		name  string
		setup func(*fake)
		fail  string
		raw   map[string]string
		want  string
		calls []string
	}{
		{"login refused", fresh, "login", nil, login + status, c[:1]},
		{"login without a token", fresh, "", map[string]string{"login": `{"auth":{}}`}, login + "the answer holds no client token", c[:1]},
		{"login not JSON", fresh, "", map[string]string{"login": `{`}, login + notJSON, c[:1]},
		{"metadata refused", v1, "metadata", nil, meta + status, c[:2]},
		{"metadata not JSON", v1, "", map[string]string{"metadata": `[`}, meta + notJSON, c[:2]},
		{"list refused", fresh, "list", nil, list + status, c[:3]},
		{"second page refused", full, "list#2", nil, list + status, []string{"login", "metadata", "list", "list"}},
		{"list not JSON", fresh, "", map[string]string{"list": `{}`}, list + notJSON, c[:3]},
		{"create refused", fresh, "create", nil, create + status, c[:4]},
		{"create without an id", fresh, "", map[string]string{"create": `{"name":"robot$x","secret":"SECRET-9"}`}, create + "the answer holds no id, name or login", c[:4]},
		{"create without a name", fresh, "", map[string]string{"create": `{"id":5,"secret":"SECRET-9"}`}, create + "the answer holds no id, name or login", c[:4]},
		{"create without a login", fresh, "", map[string]string{"create": `{"id":5,"name":"robot$x"}`}, create + "the answer holds no id, name or login", c[:4]},
		{"write refused", fresh, "write", nil, write + status, c[:5]},
		{"write without a version", fresh, "", map[string]string{"write": `{"data":{"version":0}}`}, write + "the answer holds no version", c[:5]},
		{"the last update refused after a create", fresh, "update#1", nil, update + status, c},
		{"the first update refused before a rotation", stale, "update#1", nil, update + status, s[:4]},
		{"rotation refused", stale, "rotate", nil, rotate + status, s[:5]},
		{"rotation without a login", stale, "", map[string]string{"rotate": `{}`}, rotate + "the answer holds no login", s[:5]},
		{"the last update refused after a rotation", stale, "update#2", nil, update + status, s},
		{"the correction refused", disabled, "update#1", nil, update + status, s[:4]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			tc.setup(f)
			if tc.fail != "" {
				f.fail[tc.fail] = true
			}
			for k, v := range tc.raw {
				f.raw[k] = v
			}
			ev, _, err := ensure(t, f, f.config())
			if err == nil || err.Error() != tc.want {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			same(t, "evidence", ev, []string(nil))
			same(t, "calls", f.calls, tc.calls)
		})
	}
}

func TestEnsureTransportErrorsNameTheStep(t *testing.T) {
	f := newFake(t)
	c := f.config()
	f.srv.Close()
	_, _, err := ensure(t, f, c)
	if err == nil || !strings.HasPrefix(err.Error(), "log in to OpenBao as role producer-release-sync-login: ") || strings.Contains(err.Error(), "the answer") {
		t.Errorf("closed server: error = %v", err)
	}
	g := newFake(t)
	c = g.config()
	c.BaoAddr = "http://\x7f"
	_, _, err = ensure(t, g, c)
	if err == nil || !strings.HasPrefix(err.Error(), "log in to OpenBao as role producer-release-sync-login: ") || len(g.calls) != 0 {
		t.Errorf("bad address: error = %v, calls %v", err, g.calls)
	}
}

func env() map[string]string {
	return map[string]string{
		"HARBOR_CORE_URL":     "http://harbor-core.harbor.svc.cluster.local/",
		"LOCAL_REGISTRY_HOST": "registry.t1.omani.works",
		"ROBOT_NAME":          "release-sync-fsn1",
		"ROBOT_PERMISSIONS":   `[{"kind":"project","namespace":"openova-io","access":[{"resource":"repository","action":"push"},{"resource":"repository","action":"pull"}]}]`,
		"OPENBAO_ADDR":        " http://openbao.openbao.svc.cluster.local:8200/ ",
		"OPENBAO_ROLE":        "producer-release-sync-login",
		"OPENBAO_JWT_PATH":    "/var/run/secrets/openbao/token",
		"OPENBAO_PATH":        entryPath,
	}
}

func from(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigFrom(t *testing.T) {
	got, err := ConfigFrom(from(env()))
	if err != nil {
		t.Fatal(err)
	}
	same(t, "config", got, Config{HarborURL: "http://harbor-core.harbor.svc.cluster.local", Host: "registry.t1.omani.works", Robot: "release-sync-fsn1",
		Permissions: perms, BaoAddr: "http://openbao.openbao.svc.cluster.local:8200", BaoRole: "producer-release-sync-login",
		JWTPath: "/var/run/secrets/openbao/token", BaoPath: entryPath})
	m := env()
	m["ROBOT_PERMISSIONS"] = `[{"kind":"project","namespace":"openova-io","access":[{"resource":"repository","action":"pull"},{"resource":"repository","action":"push"}]}]`
	if _, err := ConfigFrom(from(m)); err != nil {
		t.Errorf("pull before push: %v", err)
	}
	m["ROBOT_PERMISSIONS"] = strings.Replace(m["ROBOT_PERMISSIONS"], `"openova-io"`, `"*"`, 1)
	if c, err := ConfigFrom(from(m)); err != nil || !strings.Contains((&run{c: c}).held("robot$x", 1), "push and pull every project of ") {
		t.Errorf("every project: %v", err)
	}
	if _, err := ConfigFrom(from(nil)); err == nil || err.Error() != "the variables "+strings.Join(envNames, ", ")+" are empty" {
		t.Errorf("no variables: %v", err)
	}
	for _, n := range envNames {
		for _, blank := range []string{"", "  "} {
			m := env()
			m[n] = blank
			if _, err := ConfigFrom(from(m)); err == nil || err.Error() != "the variables "+n+" are empty" {
				t.Errorf("%s=%q: %v", n, blank, err)
			}
		}
	}
	for _, p := range []string{"/x", "Flux/x", "a//b", "a/b/", "a b", "../x", "mounted/data/x/"} {
		m := env()
		m["OPENBAO_PATH"] = p
		if _, err := ConfigFrom(from(m)); err == nil || err.Error() != fmt.Sprintf("OPENBAO_PATH is %q; it must be the path below the mount mounted, segments of a to z, 0 to 9 and -", p) {
			t.Errorf("path %q: %v", p, err)
		}
	}
	for _, p := range []string{`not json`, `[{"kind":"project","namespace":"openova-io","access":[],"effect":"allow"}]`} {
		m := env()
		m["ROBOT_PERMISSIONS"] = p
		if _, err := ConfigFrom(from(m)); err == nil || !strings.HasPrefix(err.Error(), "ROBOT_PERMISSIONS is not a list of robot permissions: ") {
			t.Errorf("permissions %s: %v", p, err)
		}
	}
	pp := `{"resource":"repository","action":"push"},{"resource":"repository","action":"pull"}`
	for _, p := range []string{
		`[]`,
		`[{"kind":"project","namespace":"openova-io","access":[` + pp + `]},{"kind":"project","namespace":"other","access":[` + pp + `]}]`,
		`[{"kind":"system","namespace":"openova-io","access":[` + pp + `]}]`,
		`[{"kind":"project","namespace":"","access":[` + pp + `]}]`,
		`[{"kind":"project","namespace":"openova-io","access":[{"resource":"repository","action":"pull"}]}]`,
		`[{"kind":"project","namespace":"openova-io","access":[` + pp + `,{"resource":"repository","action":"delete"}]}]`,
		`[{"kind":"project","namespace":"openova-io","access":[{"resource":"artifact","action":"push"},{"resource":"artifact","action":"pull"}]}]`,
	} {
		m := env()
		m["ROBOT_PERMISSIONS"] = p
		if _, err := ConfigFrom(from(m)); err == nil || err.Error() != "ROBOT_PERMISSIONS must be one permission of kind project on one named project, or on *, with the access repository push and repository pull, and nothing else" {
			t.Errorf("permissions %s: %v", p, err)
		}
	}
}

func TestMainReadsTheMountedFiles(t *testing.T) {
	dir := t.TempDir()
	jwt, admin := filepath.Join(dir, "token"), filepath.Join(dir, "admin")
	write := func(path, s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake(t)
	m := env()
	m["HARBOR_CORE_URL"], m["OPENBAO_ADDR"], m["OPENBAO_JWT_PATH"] = f.srv.URL+"/harbor", f.srv.URL+"/bao", jwt
	w := wiring{getenv: from(m), client: f.srv.Client(), adminFile: admin}
	run := func(args ...string) ([]string, error) {
		var log bytes.Buffer
		ev, err := w.main(context.Background(), args, &log)
		noLeak(t, err, log.String(), ev)
		return ev, err
	}
	if _, err := run("x"); err == nil || err.Error() != "usage: release-login" {
		t.Errorf("an argument: %v", err)
	}
	if _, err := (wiring{getenv: from(nil)}).main(context.Background(), nil, io.Discard); err == nil || !strings.HasPrefix(err.Error(), "the variables ") {
		t.Errorf("no environment: %v", err)
	}
	if _, err := run(); !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "read the service account token: ") {
		t.Errorf("no token file: %v", err)
	}
	write(jwt, "\n")
	if _, err := run(); err == nil || err.Error() != "the service account token in "+jwt+" is empty" {
		t.Errorf("empty token file: %v", err)
	}
	write(jwt, fakeJWT+"\n")
	if _, err := run(); !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "read the admin password of Harbor: ") {
		t.Errorf("no admin file: %v", err)
	}
	write(admin, " \n")
	if _, err := run(); err == nil || err.Error() != "the admin password of Harbor in "+admin+" is empty" {
		t.Errorf("empty admin file: %v", err)
	}
	same(t, "calls before the files are read", f.calls, []string(nil))
	write(admin, fakeAdmin+"\n")
	ev, err := run()
	if err != nil {
		t.Fatal(err)
	}
	same(t, "evidence", ev, []string{held(1)})
	same(t, "entry", f.entry, wantEntry("SECRET-1"))
}

func TestProductionWiring(t *testing.T) {
	if reflect.ValueOf(production.getenv).Pointer() != reflect.ValueOf(os.Getenv).Pointer() {
		t.Error("the Job's environment is not os.Getenv")
	}
	if production.client == nil || production.client.Timeout != 30*time.Second {
		t.Errorf("client = %+v, want a timeout of 30s", production.client)
	}
	same(t, "admin file", production.adminFile, AdminLoginFile)
	if _, err := Main(context.Background(), []string{"x"}, io.Discard); err == nil || err.Error() != "usage: release-login" {
		t.Errorf("Main with an argument: %v", err)
	}
}

// TestTheJobMountsWhatTheCommandReads holds the Job of bp-harbor to the
// command: the variables it sets are envNames, the token and the admin
// password are files of its mounts, and the class of the CronJob reads the
// entry's field.
func TestTheJobMountsWhatTheCommandReads(t *testing.T) {
	b, err := os.ReadFile("../../../../../platform/harbor/chart/templates/release-sync-login-job.yaml")
	if err != nil {
		t.Fatal(err)
	}
	job := string(b)
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^ +- name: ([A-Z_]+)$`).FindAllStringSubmatch(job, -1) {
		names = append(names, m[1])
	}
	// OPENBAO_CA_FILE is read by the production wiring, not by ConfigFrom.
	want := append(append([]string{}, envNames...), "OPENBAO_CA_FILE")
	sort.Strings(names)
	sort.Strings(want)
	same(t, "variables of the Job", names, want)
	mount := func(name string) string {
		m := regexp.MustCompile(`- name: ` + name + `\n +mountPath: (\S+)\n`).FindStringSubmatch(job)
		if m == nil {
			t.Fatalf("no mount %s", name)
		}
		return m[1]
	}
	jwt := regexp.MustCompile(`- name: OPENBAO_JWT_PATH\n +value: (\S+)\n`).FindStringSubmatch(job)
	if jwt == nil || filepath.Dir(jwt[1]) != mount("openbao-token") || !strings.Contains(job, "path: "+filepath.Base(jwt[1])+"\n") {
		t.Errorf("OPENBAO_JWT_PATH %v is not the projected token of volume openbao-token", jwt)
	}
	if filepath.Dir(AdminLoginFile) != mount("harbor-admin") || filepath.Base(AdminLoginFile) != "HARBOR_ADMIN_PASSWORD" {
		t.Errorf("%s is not the file HARBOR_ADMIN_PASSWORD of the mount harbor-admin", AdminLoginFile)
	}
	if !strings.Contains(job, `args: ["release-login"]`) || !strings.Contains(job, "value: producer-release-sync-login\n") {
		t.Error("the Job does not run release-login as the producer release-sync-login")
	}
	spc, err := os.ReadFile("../../../../../clusters/_template/release-sync/secretproviderclass.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spc), "secretKey: "+entryField+"\n") {
		t.Errorf("the SecretProviderClass of release-sync does not read the field %s", entryField)
	}
}
