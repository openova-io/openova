package suite

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/wordpress"
)

// partTwoWorld is the whole outside of part two in memory: the installation's
// console, the parent's console, the gate's mailbox, the regions' API servers
// and the front doors. A test changes one thing of it and looks at one step.
const (
	worldFQDN     = "sovereign.test"
	worldParent   = "https://console.parent.test/sovereign"
	worldOwner    = "gate@mail.test"
	worldPassword = "mailbox-password-of-the-stand-in"
	worldDep      = "dep1"
	worldOldKey   = "key-before"
	worldNewKey   = "key-after"
	worldOtherKey = "key-of-nobody"
)

// worldKeys are the keys a console of the world signs with, by the key id its
// key set gives them.
var worldKeys = sync.OnceValue(func() map[string]*rsa.PrivateKey {
	keys := map[string]*rsa.PrivateKey{}
	for _, kid := range []string{worldOldKey, worldNewKey, worldOtherKey} {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		keys[kid] = k
	}
	return keys
})

// worldSession is a session as the console's API signs it (SignCustomClaims):
// its header names no key.
func worldSession(t *testing.T, kid string, n int) string {
	t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	input := b64([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64(fmt.Appendf(nil, `{"typ":"session","jti":"%d"}`, n))
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(nil, worldKeys()[kid], crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + b64(sig)
}

// worldJWK is the entry of the console's key set for kid.
func worldJWK(kid string) map[string]any {
	return map[string]any{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": kid, "e": "AQAB",
		"n": base64.RawURLEncoding.EncodeToString(worldKeys()[kid].N.Bytes())}
}

type partTwoWorld struct {
	t      *testing.T
	mu     sync.Mutex
	clk    time.Time
	mail   []string          // the codes mailed to the owner, oldest first
	form   string            // how the console words its mail, "" for its own form
	open   map[string]bool   // host + code
	sender map[string]string // code -> host of the console that mailed it; absent: another installation
	who    map[string]string // session -> host it is good at
	kid    string
	signed map[string]string // session -> the key that signed it
	signs  string            // the key sessions are signed with, "" for kid
	noKeys bool              // the key set is not served before the chain ended
	n      int

	raw          map[string]string
	readsToEnd   int // reads of the status before the chain ends
	reads        int
	lying        bool // the old session stays good
	shutOut      bool // the status route ends every session
	noMail       bool
	echo         string        // the console that answers with the code
	foreign      bool          // another installation mails a code beside each of ours
	refuse, busy int           // the next codes refused, the next calls for a code answered 503
	heardIn      time.Duration // after this long the Nodes speak
	silent       bool
	person       map[string]any
	regions      []string
	rows         map[string][]map[string]any
	clusters     []string
	custody      map[string]any
	custodyCode  int
	record       map[string]any
	regionDown   map[string]bool // by address
	installed    bool
	app          string
	createStatus int
	deletes      int
	apiStatus    int // the answer of the regions' API servers
	apiBody      string
	dropped      map[string]int // by kind: the next lists of the console that get no answer
	lists        map[string]int // by kind: the lists asked for
	secrets      []string
	cfg          Config
	access       func(map[string]any) // changes the report about the parent's access
}

func at(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func newPartTwoWorld(t *testing.T) *partTwoWorld {
	t.Helper()
	t.Setenv("SUITE_GIT_SHA", "0123456789abcdef0123456789abcdef01234567")
	now := time.Now().UTC().Truncate(time.Second)
	run := "7"
	raw := map[string]string{
		"phase": "Independent", "cutoverComplete": "true", "cutoverFinishedAt": at(now.Add(-5 * time.Minute)),
		"step.parent-release.startedAt": at(now.Add(-30 * time.Minute)), "step.parent-release.finishedAt": at(now.Add(-6 * time.Minute)),
		"custodyHolder": "self", sessionKeyInUse: worldNewKey, sessionKeyReplaced: worldOldKey,
		cloudGroupsKey: `[{"group":"one","provider":"p1"}]`, releasedCloudsKey: "one=p1",
		independenceRunRecord: run, independenceResultRecord: run + ":success", independenceRecord + "freshPull": run + ":pass",
	}
	for _, s := range zeroTouchHandoverSteps {
		raw["step."+s+".result"] = "success"
	}
	for _, s := range parentReleaseSteps {
		raw["release."+s] = "done"
	}
	for _, k := range independenceProbes {
		raw[k] = run + ":pass"
	}
	for _, r := range []string{"ra", "rb"} {
		raw[zeroTouchHandoverRegionKey(r)] = "success"
		raw[independenceRecord+"region."+r+".holdStart"] = run + ":" + at(now.Add(-20*time.Minute))
		raw[independenceRecord+"region."+r+".holdSeconds"] = run + ":" + strconv.Itoa(independenceHoldFloor)
		raw[independenceRecord+"region."+r+".policyReadBack"] = run + ":true"
	}
	w := &partTwoWorld{t: t, clk: now, open: map[string]bool{}, sender: map[string]string{}, who: map[string]string{}, signed: map[string]string{}, kid: worldOldKey, raw: raw, readsToEnd: 2,
		person:  map[string]any{"email": worldOwner, "tier": "owner", "deploymentId": worldDep, "sovereignFQDN": worldFQDN, "mode": "sovereign"},
		regions: []string{"ra", "rb"}, clusters: []string{"home", worldDep + "-rb"}, rows: map[string][]map[string]any{},
		custody: map[string]any{"deploymentId": worldDep, "state": "released", "cloudAccount": "account-of-the-owner", "nothingHeld": true,
			"holds":               map[string]any{"standingLoops": 0, "cloudCredential": false, "deploymentRecord": "tombstone"},
			"handoverCompletedAt": at(now.Add(-2 * time.Hour)), "releasedAt": at(now.Add(-25 * time.Minute)), "generatedAt": at(now.Add(-4 * time.Minute)),
			"found": []string{}, "notKnown": []string{}, "failed": []string{}},
		custodyCode: http.StatusOK,
		record:      map[string]any{"id": worldDep, "startedAt": at(now.Add(-3 * time.Hour)), "retryCalls": []any{}},
		dropped:     map[string]int{}, lists: map[string]int{},
		regionDown: map[string]bool{}, createStatus: http.StatusCreated, apiStatus: http.StatusUnauthorized,
		apiBody: `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Unauthorized","code":401}`,
		secrets: []string{worldPassword},
	}
	for _, c := range w.clusters {
		meta := func(ns, name string) map[string]any { return map[string]any{"namespace": ns, "name": name} }
		w.rows["helmrelease"] = append(w.rows["helmrelease"], map[string]any{"cluster": c, "metadata": meta("flux-system", "one"),
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
				"history": []any{map[string]any{"status": "deployed", "chartVersion": "1.2.3"}}}})
		w.rows["node"] = append(w.rows["node"], map[string]any{"cluster": c, "metadata": meta("", "n1"), "status": nodeStatus("True", now.Add(-time.Minute))})
		w.rows["namespace"] = append(w.rows["namespace"], map[string]any{"cluster": c, "metadata": meta("", "catalyst")})
		w.rows["pod"] = append(w.rows["pod"], map[string]any{"cluster": c, "metadata": meta("catalyst", "p1"),
			"status": map[string]any{"phase": "Running", "containerStatuses": []any{map[string]any{"name": "c", "restartCount": 0, "state": map[string]any{"running": map[string]any{}}}}}})
	}

	dir := t.TempDir()
	logins := filepath.Join(dir, "logins")
	records := filepath.Join(dir, "records")
	api := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer old-login-of-") {
			w.t.Error("the old login was not shown to the region")
		}
		rw.WriteHeader(w.apiStatus)
		_, _ = rw.Write([]byte(w.apiBody))
	}))
	t.Cleanup(api.Close)
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}))
	if err := os.MkdirAll(logins, 0o700); err != nil {
		t.Fatal(err)
	}
	login := func(name, token string) string {
		w.secrets = append(w.secrets, token)
		file := filepath.Join(logins, name)
		text := "apiVersion: v1\nkind: Config\nclusters:\n- name: x\n  cluster:\n    certificate-authority-data: " + ca +
			"\n    server: " + api.URL + "\nusers:\n- name: x\n  user:\n    token: " + token + "\n"
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	var regions []kube.Region
	for _, id := range w.regions {
		regions = append(regions, kube.Region{ID: id, Kubeconfig: login(id+".kubeconfig", "old-login-of-"+id)})
	}
	w.cfg = Config{Env: "stand-in", Console: "https://console." + worldFQDN, Part: PartTwo, RunIn: string(RunInCloud), ParentConsole: worldParent,
		CandidateID: "candidate-1", OldLogins: logins, Record: true, RecordDir: records, Blueprint: "bp-wordpress", Environment: "env",
		InstallTimeout: 5 * time.Minute, DeleteTimeout: 5 * time.Minute, ChainWait: time.Hour,
		OwnerMailbox: filepath.Join(dir, "mailbox"), Manifest: filepath.Join(dir, "manifest.json")}
	w.file(w.cfg.OwnerMailbox, map[string]any{"address": worldOwner, "imap": "imap.test:993", "password": worldPassword, "folder": "Codes"})
	checks := []any{}
	for _, id := range []string{zeroTouchHandoverID, parentHoldsNothingID, independenceProofID, parentSilentID, "FND-G04", frontDoorsID} {
		checks = append(checks, map[string]any{"id": id, "state": StateRequired, "runs_in": []string{"cloud"}, "part": "two",
			"implementation": "tests/acceptance/sovereign/internal/suite/x.go"})
	}
	w.file(w.cfg.Manifest, map[string]any{"schema": ManifestSchema, "checks": checks})

	one := &Run{Schema: SchemaVersion, RunID: "run-1", Env: w.cfg.Env, Console: w.cfg.Console, Mode: "run", RunIn: string(RunInCloud),
		StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-40 * time.Minute), DeploymentID: worldDep, SuiteGitSHA: gitSHA(),
		Candidate: Candidate{ID: w.cfg.CandidateID, Commit: headCommit("")}, Producer: producerFromEnv(os.Getenv),
		Checks: []CheckResult{{ID: "SOV-G01", Status: Pass, StateAtRun: StateRequired}},
		Steps:  []*Step{{Journey: "D0", ID: "D0.1", Status: Pass, Evidence: Evidence{"sovereignFQDN": worldFQDN}}},
		Artifacts: &Artifacts{Charts: []ChartArtifact{{Region: "ra", Namespace: "flux-system", Release: "one", Version: "1.2.3"},
			{Region: "rb", Namespace: "flux-system", Release: "one", Version: "1.2.3"}}}}
	one.Finalize(nil)
	path, err := writePartial(filepath.Join(dir, "partial"), one, regions, map[string][]string{"ra": {"198.51.100.1"}, "rb": {"198.51.100.2"}},
		partialFacts{OrganizationNamespaces: map[string][]string{"ra": {"own"}, "rb": {"own"}}})
	if err != nil {
		t.Fatal(err)
	}
	w.cfg.Partial = path
	w.seal()
	return w
}

// seal is the last step of part one: the digest of the record as it is now.
func (w *partTwoWorld) seal() {
	w.t.Helper()
	sum, err := fileDigest(w.cfg.Partial)
	if err != nil {
		w.t.Fatal(err)
	}
	w.cfg.PartialSHA256 = strings.TrimPrefix(sum, "sha256:")
}

// editPartial changes the partial record; its seal stays as it was.
func (w *partTwoWorld) editPartial(change func(map[string]any)) {
	w.t.Helper()
	raw, err := os.ReadFile(w.cfg.Partial)
	if err != nil {
		w.t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		w.t.Fatal(err)
	}
	change(doc)
	w.file(w.cfg.Partial, doc)
}

// accessReport is what the installation says about its parent's access: out by
// every way, the requests once its log covers ten minutes after the release. Its
// second region runs no API of its own, as the kit installs it.
func (w *partTwoWorld) accessReport() map[string]any {
	read := at(w.clk)
	since := w.raw["step.parent-release.finishedAt"]
	requests := map[string]any{"state": "out", "readAt": read, "since": since, "released": true, "coveredFrom": since, "coveredTo": read, "count": 0, "accepted": 0,
		"proof": map[string]any{"since": since, "until": read, "count": 0}}
	if t, err := time.Parse(time.RFC3339, since); err != nil || w.clk.Sub(t) < parentSilentWindow {
		requests["state"], requests["why"] = "not-read", "the log is too short"
		delete(requests, "proof")
	}
	regions := []any{}
	for _, id := range []string{"ra", "rb"} {
		r := map[string]any{"region": id, "account": map[string]any{"state": "out", "readAt": read},
			"pullSecrets": map[string]any{"state": "out", "readAt": read, "count": 0, "names": []string{}}, "requests": maps.Clone(requests)}
		if id == "ra" {
			r["addresses"] = map[string]any{"state": "out", "readAt": read, "units": map[string]int{"provisioner-access": 0}}
		} else {
			r["handoverAccount"] = map[string]any{"state": "out", "readAt": read}
			r["requests"] = map[string]any{"state": "no-api", "why": "this region runs no API of its own", "readAt": read, "since": since, "released": true, "count": 0, "accepted": 0}
		}
		regions = append(regions, r)
	}
	rep := map[string]any{"state": "out", "readAt": read, "ageSeconds": 0, "notRead": []string{}, "regions": regions,
		"egressHold": map[string]any{"seconds": independenceHoldFloor, "readAt": read}}
	if w.access != nil {
		w.access(rep)
	}
	if len(rep) == 0 {
		return nil
	}
	return rep
}

// nodeStatus is the status of a Node whose kubelet spoke last at heard.
func nodeStatus(ready string, heard time.Time) map[string]any {
	return map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready, "lastHeartbeatTime": at(heard)}}}
}

func (w *partTwoWorld) file(path string, v any) {
	w.t.Helper()
	raw, err := json.Marshal(v)
	if err == nil {
		err = os.WriteFile(path, raw, 0o600)
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

type worldTransport struct {
	w  *partTwoWorld
	ip string
}

func (c worldTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	if c.w.regionDown[c.ip] {
		return nil, fmt.Errorf("no route to %s", r.URL.Host)
	}
	if _, kind, ok := strings.Cut(r.URL.Path, "/k8s/"); ok {
		c.w.lists[kind]++
		if c.w.dropped[kind] > 0 {
			c.w.dropped[kind]--
			return nil, fmt.Errorf("the connection to %s was closed", r.URL.Host)
		}
	}
	rec := httptest.NewRecorder()
	c.w.serve(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func (w *partTwoWorld) deps() partTwoDeps {
	return partTwoDeps{
		http:  &http.Client{Transport: worldTransport{w: w}},
		viaIP: func(ip string) *http.Client { return &http.Client{Transport: worldTransport{w: w, ip: ip}} },
		site: func(host string) *wordpress.Site {
			s := wordpress.New(host, false)
			s.HTTP = &http.Client{Transport: worldTransport{w: w}}
			return s
		},
		dial: func(context.Context, string) (net.Conn, error) {
			client, server := net.Pipe()
			go w.imap(server)
			return client, nil
		},
		sleep: func(ctx context.Context, d time.Duration) error {
			w.mu.Lock()
			w.clk = w.clk.Add(d)
			if w.heardIn > 0 {
				if w.heardIn -= d; w.heardIn <= 0 {
					for _, n := range w.rows["node"] {
						n["status"] = nodeStatus("True", w.clk)
					}
				}
			}
			w.mu.Unlock()
			return ctx.Err()
		},
		now: func() time.Time {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.clk
		},
	}
}

func worldAnswer(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(v)
}

// serve answers for every host of the world.
func (w *partTwoWorld) serve(rw http.ResponseWriter, r *http.Request) {
	host := r.URL.Hostname()
	path := r.URL.Path
	if host == "console.parent.test" {
		path = strings.TrimPrefix(path, "/sovereign")
	}
	if host == "site.test" {
		w.serveSite(rw, r)
		return
	}
	var in map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch path {
	case "/", "/healthz":
		rw.WriteHeader(http.StatusOK)
		return
	case "/api/v1/auth/pin/issue":
		if w.busy > 0 {
			w.busy--
			worldAnswer(rw, http.StatusServiceUnavailable, map[string]any{})
			return
		}
		w.n++
		code := strconv.Itoa(730000 + w.n)
		w.open[host+code] = true
		w.sender[code] = host
		w.secrets = append(w.secrets, code)
		if !w.noMail && in["email"] == worldOwner {
			w.mail = append(w.mail, code)
			if w.foreign {
				w.mail = append(w.mail, "999999")
			}
		}
		answer := map[string]any{"ok": true, "requestId": "r" + code}
		if w.echo == host {
			answer["pin"] = code
		}
		worldAnswer(rw, http.StatusOK, answer)
		return
	case "/api/v1/auth/pin/verify":
		key := fmt.Sprint(host, in["pin"])
		if w.refuse > 0 {
			w.refuse--
			delete(w.open, key)
		}
		if !w.open[key] || in["requestId"] != fmt.Sprint("r", in["pin"]) {
			worldAnswer(rw, http.StatusUnauthorized, map[string]any{"error": "wrong code"})
			return
		}
		delete(w.open, key)
		session := worldSession(w.t, nonEmpty(w.signs, w.kid), w.n)
		w.who[session], w.signed[session] = host, w.kid
		w.secrets = append(w.secrets, session)
		http.SetCookie(rw, &http.Cookie{Name: "catalyst_session", Value: session})
		worldAnswer(rw, http.StatusOK, map[string]any{"ok": true})
		return
	}
	k, err := r.Cookie("catalyst_session")
	if err != nil || w.who[k.Value] != host || !w.lying && host != "console.parent.test" && w.signed[k.Value] != w.kid {
		worldAnswer(rw, http.StatusUnauthorized, map[string]any{"error": "no session"})
		return
	}
	dep := "/api/v1/sovereigns/" + worldDep
	switch {
	case path == "/api/v1/whoami":
		worldAnswer(rw, http.StatusOK, w.person)
	case path == cutoverStatusAPI:
		w.reads++
		if w.shutOut {
			worldAnswer(rw, http.StatusUnauthorized, map[string]any{})
			return
		}
		if w.reads <= w.readsToEnd {
			worldAnswer(rw, http.StatusOK, map[string]any{"state": "tethered", "raw": map[string]string{"phase": "Running", "currentStep": "parent-release"}})
			return
		}
		if w.kid == worldOldKey && w.raw["phase"] == "Independent" {
			w.kid = worldNewKey // the parent release renewed the key: this very session ends
			if !w.lying {
				worldAnswer(rw, http.StatusUnauthorized, map[string]any{})
				return
			}
		}
		worldAnswer(rw, http.StatusOK, map[string]any{"state": "sovereign", "cutoverComplete": true, "raw": w.raw, "parentAccess": w.accessReport()})
	case path == "/api/v1/auth/signers.jwks":
		if w.noKeys && w.reads == 0 {
			worldAnswer(rw, http.StatusServiceUnavailable, map[string]any{})
			return
		}
		keys := []any{worldJWK(w.kid)}
		if w.lying {
			keys = append(keys, worldJWK(worldOldKey))
		}
		worldAnswer(rw, http.StatusOK, map[string]any{"keys": keys})
	case path == "/api/v1/deployments/"+worldDep:
		worldAnswer(rw, http.StatusOK, w.record)
	case path == "/api/v1/deployments/"+worldDep+"/custody" && host == "console.parent.test":
		worldAnswer(rw, w.custodyCode, w.custody)
	case path == dep+"/regions":
		worldAnswer(rw, http.StatusOK, w.regions)
	case strings.HasPrefix(path, dep+"/k8s/"):
		kind := strings.TrimPrefix(path, dep+"/k8s/")
		worldAnswer(rw, http.StatusOK, map[string]any{"kind": kind, "items": w.rows[kind], "clusters": w.clusters, "ageSeconds": 3})
	case path == "/api/v1/organizations":
		worldAnswer(rw, http.StatusOK, map[string]any{"items": []any{map[string]any{"subdomain": "own", "kind": "internal"}}})
	case path == dep+"/environments":
		worldAnswer(rw, http.StatusOK, map[string]any{"items": []any{map[string]any{"name": "env", "organization": "own", "regionIds": w.regions}}})
	case path == "/catalyst/v1/apps/instances":
		if w.createStatus < 300 {
			w.app = fmt.Sprint(in["name"])
		}
		worldAnswer(rw, w.createStatus, map[string]any{})
	case path == dep+"/applications":
		items := []any{}
		if w.app != "" {
			items = append(items, map[string]any{"name": w.app, "namespace": "own"})
		}
		worldAnswer(rw, http.StatusOK, map[string]any{"items": items})
	case w.app != "" && path == dep+"/applications/"+w.app:
		if r.Method == http.MethodDelete {
			w.app = ""
			w.deletes++
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		worldAnswer(rw, http.StatusOK, map[string]any{"name": w.app, "namespace": "own", "uid": "u1", "phase": "Ready",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}})
	case path == "/catalyst/v1/apps/u1/endpoints":
		worldAnswer(rw, http.StatusOK, map[string]any{"items": []any{map[string]any{"hostname": "site.test", "launchDefault": true}}})
	default:
		worldAnswer(rw, http.StatusNotFound, map[string]any{})
	}
}

func (w *partTwoWorld) serveSite(rw http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost:
		_ = r.ParseForm()
		w.secrets = append(w.secrets, r.PostForm.Get("admin_password"))
		w.installed = true
		_, _ = rw.Write([]byte("Success"))
	case w.installed:
		_, _ = rw.Write([]byte("<link href=/wp-content/x>"))
	default:
		_, _ = rw.Write([]byte(`<form id="setup" action="install.php">`))
	}
}

// imap answers one session of the gate's mailbox.
func (w *partTwoWorld) imap(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = fmt.Fprint(conn, "* OK ready\r\n")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		tag, cmd, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		w.mu.Lock()
		out := ""
		switch {
		case strings.HasPrefix(cmd, "LOGIN ") && !strings.HasSuffix(cmd, `"`+worldPassword+`"`):
			out = tag + " NO " + cmd + "\r\n"
		case strings.HasPrefix(cmd, "UID SEARCH "):
			ids := ""
			for i := range w.mail {
				ids += " " + strconv.Itoa(i+1)
			}
			out = "* SEARCH" + ids + "\r\n"
		case strings.HasPrefix(cmd, "UID FETCH "):
			var uid int
			_, _ = fmt.Sscanf(cmd, "UID FETCH %d", &uid)
			text := w.mailText(w.mail[uid-1])
			out = fmt.Sprintf("* 1 FETCH (UID %d BODY[TEXT] {%d}\r\n%s)\r\n", uid, len(text), text)
		case !strings.HasPrefix(cmd, "LOGIN ") && cmd != `EXAMINE "Codes"` && cmd != "LOGOUT":
			w.t.Errorf("the mailbox got a command that is not read-only: %s", strings.Fields(cmd)[0])
		}
		w.mu.Unlock()
		if !strings.Contains(out, " NO ") {
			out += tag + " OK done\r\n"
		}
		if _, err := fmt.Fprint(conn, out); err != nil || cmd == "LOGOUT" {
			return
		}
	}
}

// mailText is the mail with a code, worded as its console words it.
func (w *partTwoWorld) mailText(code string) string {
	host := w.sender[code]
	if host == "" {
		host = "console.another.test"
	}
	if w.form == "notice" {
		return "Someone asked to sign in to " + strings.TrimPrefix(host, "console.") + " with this mail address.\r\n\r\nYour sign-in code: " + code + "\r\n"
	}
	page := "https://" + host + "/login"
	if host == "console.parent.test" {
		page = worldParent + "/login"
	}
	return "Your OpenOva sign-in code is:\r\n\r\n  " + code + "\r\n\r\nEnter it at " + page + "\r\n"
}

// run runs part two in the world and returns the record, what it printed and
// the error. No secret of the world may be in the output, the error or a file.
func (w *partTwoWorld) run() (*Run, string, error) {
	w.t.Helper()
	var out bytes.Buffer
	run, err := executePartTwo(context.Background(), w.cfg, &out, w.deps())
	text := out.String()
	if err != nil {
		text += err.Error()
	}
	files, _ := filepath.Glob(filepath.Join(w.cfg.RecordDir, "*"))
	for _, f := range files {
		raw, rerr := os.ReadFile(f) // #nosec G304 -- a file of this test's own folder
		if rerr != nil {
			w.t.Fatal(rerr)
		}
		text += string(raw)
	}
	// The six digits of a made-up code may also be those of a fraction of a second.
	text = regexp.MustCompile(`\.[0-9]+Z`).ReplaceAllString(text, "Z")
	// And those of the random number in the name of the test's own folder.
	text = strings.ReplaceAll(text, filepath.Dir(w.cfg.RecordDir), "")
	for _, s := range w.secrets {
		if s != "" && strings.Contains(text, s) {
			i := strings.Index(text, s) // the world's secrets are made up: show where
			w.t.Errorf("a secret of the run is in its output or its files: %q", text[max(0, i-60):min(len(text), i+60)])
		}
	}
	if left, _ := filepath.Glob(filepath.Join(w.cfg.OldLogins, "*")); len(left) > 0 {
		w.t.Errorf("%d old logins are left after the run", len(left))
	}
	return run, out.String(), err
}

// step finds the one step of the record whose name holds words.
func (w *partTwoWorld) step(run *Run, words string) *Step {
	w.t.Helper()
	if run == nil {
		w.t.Fatalf("no record, so no step %q", words)
	}
	for _, s := range run.Steps {
		if strings.Contains(s.Name, words) {
			return s
		}
	}
	w.t.Fatalf("no step whose name holds %q", words)
	return nil
}

func (w *partTwoWorld) records() []string {
	files, _ := filepath.Glob(filepath.Join(w.cfg.RecordDir, "*.json"))
	return files
}

func (w *partTwoWorld) chain() string {
	raw, _ := os.ReadFile(filepath.Join(w.cfg.RecordDir, chainFile))
	return strings.TrimSpace(string(raw))
}
