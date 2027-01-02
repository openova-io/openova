package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	nightPrev  = "aaaa1111"
	nightNew   = "bbbb2222"
	nightCand  = "20270102T030405Z-abcdef0"
	nightCand0 = "20270101T030405Z-0fedcba"
)

// nightLab is a runner with stand-ins: systemd, git and yq answer from its fields, and the mothership
// is a server of the test that holds deployments and takes reads only.
type nightLab struct {
	*nights
	t        *testing.T
	api      *nightAPI
	deps     []deployment
	units    map[string]string // pattern of list-units, the answer
	started  [][]string
	runFails bool
	git      map[string]string // the end of a git command, the answer
	log      *bytes.Buffer
	clock    time.Time
}

func newNightLab(t *testing.T) *nightLab {
	t.Helper()
	d := t.TempDir()
	l := &nightLab{t: t, units: map[string]string{}, git: map[string]string{}, log: &bytes.Buffer{}, clock: time.Date(2027, 1, 2, 19, 0, 0, 0, time.UTC)}
	l.nights = &nights{dir: filepath.Join(d, "night"), ci: filepath.Join(d, "ci"), conf: filepath.Join(d, "conf"), keys: filepath.Join(d, "keys"),
		runner: "/runner", out: l.log, now: func() time.Time { return l.clock }}
	l.command = func(name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		switch name {
		case "systemctl":
			return []byte(l.units[args[1]]), nil
		case "systemd-run":
			if l.runFails {
				return nil, errors.New("no unit")
			}
			l.started = append(l.started, args)
			return nil, nil
		case "flock":
			return nil, nil
		}
		for k, v := range l.git {
			if strings.HasSuffix(line, k) {
				return []byte(v), nil
			}
		}
		return nil, errors.New("the stand-in has no answer to: " + line)
	}
	l.git["refs/heads/rc/*"] = nightCand0 + "\n" + nightCand + "\nnot-a-candidate\n"
	if err := os.MkdirAll(l.keys, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(l.keys, "mothership-key"), string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	writeFile(t, filepath.Join(l.keys, "parent-kubeconfig"), "x")
	writeFile(t, filepath.Join(l.keys, "owner-mailbox"), "x")
	writeFile(t, l.conf, "# nights\nhour 18\ndomain omani.works\ndomain omantel.biz\nstanding hw7.omani.works\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Count(r.Header.Get("Authorization"), ".") != 2 {
			t.Errorf("the nights sent %s %s: they read only, with a session", r.Method, r.URL.Path)
		}
		id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/sovereign/api/v1/deployments"), "/")
		if id == "" {
			list := slices.Clone(l.deps)
			for i := range list {
				list[i].Mark = "" // the list of the mothership names no orgName
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"deployments": list})
			return
		}
		for _, d := range l.deps {
			if d.ID == id {
				_ = json.NewEncoder(w).Encode(d)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	l.api = &nightAPI{url: srv.URL + "/sovereign/api/v1/deployments", key: filepath.Join(l.keys, "mothership-key"), owner: "owner@example.org", now: l.now}
	if u, err := l.lock(); err != nil {
		t.Fatal(err)
	} else {
		u()
	}
	return l
}

func (l *nightLab) ok(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

// refused fails unless err says want; a refusal prints nothing a workflow could act on.
func (l *nightLab) refused(err error, want string) {
	l.t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		l.t.Fatalf("got the error %v, want one that says %q", err, want)
	}
	if strings.Contains(l.log.String(), "how=") || strings.Contains(l.log.String(), "fqdn=") {
		l.t.Fatalf("a refusal prints an output: %s", l.log)
	}
}

func (l *nightLab) seeded() *nightLab {
	l.t.Helper()
	f := filepath.Join(l.t.TempDir(), "vars")
	writeFile(l.t, f, "sealed")
	l.ok(l.seed(nightPrev, f))
	return l
}

// at lays a record of a night in the state, with its installation at the mothership.
func (l *nightLab) at(state string) *nightRecord {
	l.t.Helper()
	id := "n20270101-0123456789ab"
	r := &nightRecord{ID: id, Mark: nightMarkPrefix + id, State: state, CreatedAt: l.clock.Add(-24 * time.Hour), Candidate: nightCand,
		Previous: nightPrev, FQDN: "hw9.omani.works", DeploymentID: nightNew}
	l.deps = append(l.deps, deployment{ID: nightNew, Status: "ready", FQDN: r.FQDN, Mark: r.Mark})
	l.ok(l.save(r))
	writeFile(l.t, l.path("vars.sealed"), "sealed of the night")
	return r
}

func (l *nightLab) state() string {
	l.t.Helper()
	r, err := l.current()
	l.ok(err)
	if r == nil {
		return ""
	}
	return r.State
}

// lastStart is the workflow line of the unit started last.
func (l *nightLab) lastStart() string {
	if len(l.started) == 0 {
		return ""
	}
	_, line, _ := strings.Cut(strings.Join(l.started[len(l.started)-1], " "), " -dispatch ")
	return line
}

func TestANightFromItsStartToItsRemoval(t *testing.T) {
	l := newNightLab(t).seeded()
	l.deps = []deployment{{ID: nightPrev, Status: "wiped", FQDN: "hw8.omani.works", StartedAt: "2027-01-01T18:00:00Z"}, {ID: "stand", Status: "ready", FQDN: "hw7.omani.works"}}
	l.ok(l.poll())
	r, err := l.current()
	l.ok(err)
	if want := "release-flight.yaml night=" + r.ID + " resume=true wipe_existing=" + nightPrev + " confirm_wipe=" + nightPrev + " candidate_id=" + nightCand; l.lastStart() != want {
		t.Fatalf("started %q, want %q", l.lastStart(), want)
	}
	// While the unit runs, a poll does nothing.
	l.units["ownci-night-*"] = "x.service loaded active running x"
	l.ok(l.poll())
	l.ok(l.target(r.ID, l.api))
	for _, want := range []string{"id=" + nightPrev, "fqdn=hw9.omantel.biz", "mark=nightly-" + r.ID, "protected=hw7.omani.works,hw7-omani-works-\n", "given=" + nightCand} {
		if !strings.Contains(l.log.String(), want+"") {
			t.Errorf("target does not print %q: %s", want, l.log)
		}
	}
	cli := func(args ...string) {
		t.Helper()
		args = append([]string{args[0], "-dir", l.dir, "-conf", l.conf, "-night", r.ID}, args[1:]...)
		var out, errs bytes.Buffer
		if rc := runNight(args, &out, &errs); rc != 0 {
			t.Fatalf("ownci night %v: exit %d, %s", args, rc, errs.String())
		}
	}
	vars := filepath.Join(t.TempDir(), "v")
	writeFile(t, vars, "sealed of the new one")
	cli("firing")
	cli("fired", "-deployment", nightNew)
	cli("keep-vars", "-from", vars)
	cli("ready", "--", "flight_run=f", "env=hw9", "deployment_id="+nightNew)
	l.deps = append(l.deps, deployment{ID: nightNew, Status: "ready", FQDN: "hw9.omantel.biz", Mark: r.Mark})
	l.units["ownci-night-*"] = ""
	l.ok(l.poll())
	if l.lastStart() != "release-gate.yaml flight_run=f env=hw9 deployment_id="+nightNew || l.state() != nightJudging {
		t.Fatalf("after ready: %q, state %s", l.lastStart(), l.state())
	}
	l.git["refs/heads/main docs/ledger/acceptance/"] = "docs/ledger/acceptance/hw9-1.json\n"
	l.git["show refs/heads/main:docs/ledger/acceptance/hw9-1.json"] = `{"deployment_id":"` + nightNew + `","result":"PASS","finished_at":"2027-01-03T00:00:00Z","checks":[{"id":"C1","state_at_run":"required","status":"PASS"}]}`
	l.ok(l.poll())
	if l.lastStart() != "release-night-end.yaml night="+r.ID || l.state() != nightRemoving {
		t.Fatalf("after a green gate: %q, state %s", l.lastStart(), l.state())
	}
	l.log.Reset()
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "id="+nightNew+"\nfqdn=hw9.omantel.biz\nhow=wipe\n") {
		t.Fatalf("may-remove prints %s", l.log)
	}
	report := filepath.Join(t.TempDir(), "sweep.json")
	for _, bad := range []string{`{"leftoverCount":1}`, `{}`, `no report`} {
		writeFile(t, report, bad)
		if err := l.removed(r.ID, report); err == nil || l.state() != nightRemoving {
			t.Fatalf("the sweep report %s closed the night", bad)
		}
	}
	writeFile(t, report, `{"leftoverCount":0}`)
	l.ok(l.removed(r.ID, report))
	if last, err := l.lastRemoved(); err != nil || last != nightNew || l.state() != "" {
		t.Fatalf("after the removal: last %q (%v), state %q", last, err, l.state())
	}
	if b, _ := os.ReadFile(l.path("last", "vars.sealed")); string(b) != "sealed of the new one" {
		t.Errorf("the next sweep would read %q", b)
	}
	// Not twice on one date; the next day again.
	n := len(l.started)
	l.ok(l.poll())
	if len(l.started) != n {
		t.Error("a second night started on the same date")
	}
	l.clock = l.clock.Add(24 * time.Hour)
	l.ok(l.poll())
	if len(l.started) != n+1 {
		t.Error("no night started on the next date")
	}
}

// Whatever is not exactly the deployment this night made stays.
func TestOnlyTheInstallationTheNightMadeMayBeRemoved(t *testing.T) {
	for _, c := range []struct {
		name, want string
		change     func(l *nightLab, r *nightRecord)
	}{
		{"another mark", "not the mark", func(l *nightLab, _ *nightRecord) { l.deps[0].Mark = "nightly-n20270101-ffffffffffff" }},
		{"a mark that only begins as the night's", "not the mark", func(l *nightLab, r *nightRecord) { l.deps[0].Mark = r.Mark + "0" }},
		{"the bare prefix", "not the mark", func(l *nightLab, _ *nightRecord) { l.deps[0].Mark = nightMarkPrefix }},
		{"no mark", "not the mark", func(l *nightLab, _ *nightRecord) { l.deps[0].Mark = "" }},
		{"the id lost and another's mark", "not the mark", func(l *nightLab, r *nightRecord) { r.DeploymentID = ""; l.deps[0].Mark = "Example" }},
		{"the id lost and two of the name", "lists 2 deployments", func(l *nightLab, r *nightRecord) {
			r.DeploymentID = ""
			l.deps = append(l.deps, deployment{ID: "cccc3333", Status: "ready", FQDN: r.FQDN, Mark: r.Mark})
		}},
		{"another name", "not hw9.omani.works", func(l *nightLab, _ *nightRecord) { l.deps[0].FQDN = "hw91.omani.works" }},
		{"a standing one", "standing installation", func(l *nightLab, r *nightRecord) {
			writeFile(l.t, l.conf, "hour 18\ndomain omani.works\nstanding "+r.FQDN+"\n")
		}},
		{"a failed one whose log nobody read", "stays", func(_ *nightLab, r *nightRecord) { r.HasFailed = true }},
		{"a released one its owner did not remove", "stays", func(_ *nightLab, r *nightRecord) { r.Released = true }},
		{"a mothership that does not answer", "HTTP 404", func(l *nightLab, _ *nightRecord) { l.api.url += "/none" }},
		{"another state", "is judged, not removing", func(_ *nightLab, r *nightRecord) { r.State = nightJudged }},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newNightLab(t)
			r := l.at(nightRemoving)
			c.change(l, r)
			l.ok(l.save(r))
			l.refused(l.mayRemove(r.ID, l.api), c.want)
		})
	}
	l := newNightLab(t)
	r := l.at(nightRemoving)
	l.refused(l.mayRemove("n20270101-ffffffffffff", l.api), "there is no night")
	// The id was lost with the answer to the fire: the whole name and the mark find it.
	r.DeploymentID = ""
	l.ok(l.save(r))
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "id="+nightNew+"\n") {
		t.Errorf("a lost id is not found by name and mark: %s", l.log)
	}
	// Another deployment of the same name and mark is not the one the mothership gave the night.
	l.log.Reset()
	l.deps[0].ID = "cccc3333"
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "id="+nightNew+"\nfqdn=hw9.omani.works\nhow=sweep\n") {
		t.Errorf("another id: %s", l.log)
	}
	l.deps[0].ID = nightNew
	// It is gone at the mothership: only the cloud is listed.
	l.log.Reset()
	l.deps[0].Status = "wiped"
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "how=sweep\n") {
		t.Errorf("a wiped installation: %s", l.log)
	}
}

func TestAFailedNightStandsUntilItsLogWasRead(t *testing.T) {
	for _, state := range []string{nightFiring, nightInstalling, nightRemoving} {
		t.Run(state, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.at(state)
			r.LogReadBy = "an earlier reader" // of an earlier failure
			l.ok(l.save(r))
			for range 3 {
				l.clock = l.clock.Add(24 * time.Hour)
				l.ok(l.poll())
			}
			if l.state() != nightFailed || len(l.started) != 0 {
				t.Fatalf("the state is %s and %v started: a failed installation stands", l.state(), l.started)
			}
			if !strings.Contains(l.log.String(), "log-read -night "+r.ID) {
				t.Errorf("the record does not say what to do: %s", l.log)
			}
			var out, errs bytes.Buffer
			if rc := runNight([]string{"log-read", "-dir", l.dir, "-night", r.ID, "-by", " "}, &out, &errs); rc != 2 {
				t.Errorf("log-read without a name: exit %d", rc)
			}
			if rc := runNight([]string{"log-read", "-dir", l.dir, "-night", r.ID, "-by", "a reader"}, &out, &errs); rc != 0 {
				t.Fatalf("log-read: exit %d, %s", rc, errs.String())
			}
			l.ok(l.poll())
			if l.lastStart() != "release-night-end.yaml night="+r.ID {
				t.Fatalf("after the log was read: %q", l.lastStart())
			}
			l.ok(l.mayRemove(r.ID, l.api))
		})
	}
}

// A released installation is its owner's: it blocks the nights until its owner removed it, and even then
// this side only lists the cloud.
func TestAReleasedNightBlocksUntilItsOwnerRemovedIt(t *testing.T) {
	l := newNightLab(t).seeded()
	r := l.at(nightReleased)
	r.Released = true
	l.ok(l.save(r))
	l.ok(l.poll())
	if len(l.started) != 0 || l.state() != nightReleased {
		t.Fatalf("started %v beside a released installation", l.started)
	}
	var out, errs bytes.Buffer
	if rc := runNight([]string{"owner-removed", "-dir", l.dir, "-night", r.ID, "-by", "its owner"}, &out, &errs); rc != 0 {
		t.Fatal(errs.String())
	}
	l.ok(l.poll())
	l.log.Reset()
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "how=sweep\n") || strings.Contains(l.log.String(), "how=wipe") {
		t.Fatalf("a released installation is swept, never wiped: %s", l.log)
	}
	// The sweep found something: it blocks again, and the word of the owner is spent.
	l.ok(l.poll())
	if got, _ := l.current(); got.State != nightReleased || got.OwnerDone != "" {
		t.Fatalf("after a sweep that did not end clean: %+v", got)
	}
	// Once closed, its record at the mothership (it stays as ready) does not stop the next night.
	r, err := l.current()
	l.ok(err)
	r.State = nightRemoving
	l.ok(l.save(r))
	report := filepath.Join(t.TempDir(), "s")
	writeFile(t, report, `{"leftoverCount":0}`)
	l.ok(l.removed(r.ID, report))
	l.ok(l.poll())
	next, err := l.current()
	l.ok(err)
	l.log.Reset()
	l.ok(l.target(next.ID, l.api))
	if !strings.Contains(l.log.String(), "fqdn=hw10.") || !strings.Contains(l.log.String(), "protected=hw7.omani.works,hw9.omani.works,hw7-omani-works-,hw9-omani-works-\n") {
		t.Errorf("target after a released night: %s", l.log)
	}
}

func TestNoSecondNightWhileTheFirstStands(t *testing.T) {
	for _, state := range []string{nightInstalled, nightJudging, nightPaused, nightJudgingTwo, nightJudged, nightFailed, nightReleased, nightRemoving, "a word nobody knows"} {
		t.Run(state, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.at(state)
			r.Verdict = "PASS"
			l.ok(l.save(r))
			l.git["refs/heads/main docs/ledger/acceptance/"] = ""
			l.clock = l.clock.Add(48 * time.Hour)
			_ = l.poll()
			for _, s := range l.started {
				if strings.Contains(strings.Join(s, " "), "release-flight.yaml") {
					t.Errorf("a flight started beside a night that is %s", state)
				}
			}
			if got, err := l.current(); err != nil || got == nil || got.ID != r.ID {
				t.Errorf("the record of the standing night is gone: %v %v", got, err)
			}
		})
	}
	t.Run("a record that cannot be read", func(t *testing.T) {
		l := newNightLab(t).seeded()
		writeFile(t, l.path("current.json"), "{")
		if err := l.poll(); err == nil || len(l.started) != 0 {
			t.Errorf("error %v, started %v", err, l.started)
		}
	})
	// The record is lost: the mothership still holds the installation, and the step target refuses.
	for name, d := range map[string]deployment{
		"ready":                       {Status: "ready", Mark: "nightly-n20270101-0123456789ab"},
		"installing":                  {Status: "provisioning"},
		"failed, of a night":          {Status: "failed", Mark: "nightly-n20270101-0123456789ab"},
		"of the front of a standing":  {Status: "ready", FQDN: "hw7.omani.works.example.org"},
		"the one said to be removed":  {ID: nightPrev, Status: "ready"},
		"the removed one, wipe broke": {ID: nightPrev, Status: "failed"},
	} {
		t.Run("the record is lost, the mothership holds one: "+name, func(t *testing.T) {
			l := newNightLab(t).seeded()
			if d.ID == "" {
				d.ID = nightNew
			}
			if d.FQDN == "" {
				d.FQDN = "hw9.omani.works"
			}
			l.deps = []deployment{d}
			l.ok(l.poll())
			r, err := l.current()
			l.ok(err)
			if err = l.target(r.ID, l.api); err == nil {
				t.Fatal("a second installation is named beside it")
			}
			l.refused(err, d.ID)
			// The flight ends there, and nothing was installed: the record is closed, not failed.
			l.ok(l.poll())
			if l.state() != "" {
				t.Errorf("the state is %s", l.state())
			}
		})
	}
}

func TestANightStartsOnlyWithEverythingItNeeds(t *testing.T) {
	for name, change := range map[string]func(l *nightLab){
		"before its hour":        func(l *nightLab) { l.clock = l.clock.Add(-2 * time.Hour) },
		"no configuration":       func(l *nightLab) { l.ok(os.Remove(l.conf)) },
		"nothing removed before": func(l *nightLab) { l.ok(os.RemoveAll(l.path("last"))) },
		"no mothership key":      func(l *nightLab) { l.ok(os.Remove(filepath.Join(l.keys, "mothership-key"))) },
		"an empty mailbox file":  func(l *nightLab) { writeFile(l.t, filepath.Join(l.keys, "owner-mailbox"), "") },
		"another flight's store": func(l *nightLab) { l.ok(os.Mkdir(filepath.Join(l.keys, "flight"), 0o700)) },
		"a release chain runs":   func(l *nightLab) { l.units["ownci-push-*"] = "x active" },
		"no candidate":           func(l *nightLab) { l.git["refs/heads/rc/*"] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			l := newNightLab(t).seeded()
			change(l)
			l.ok(l.poll())
			if len(l.started) != 0 || l.state() != "" {
				t.Errorf("started %v, state %q", l.started, l.state())
			}
		})
	}
	l := newNightLab(t).seeded()
	l.runFails = true
	if err := l.poll(); err == nil || l.state() != "" {
		t.Errorf("a unit that did not start leaves the state %q (%v)", l.state(), err)
	}
	for _, bad := range []string{"hour 24\ndomain a.b", "hour 1", "domain a.b", "hour 1\ndomain a.b\nstanding hw7*", "hour 1\ndomain a.b\nstandng hw7.a.b"} {
		writeFile(t, l.conf, bad)
		if err := l.poll(); err == nil {
			t.Errorf("the configuration %q is taken", bad)
		}
	}
}

func TestADomainHasFourFiresInSevenDays(t *testing.T) {
	l := newNightLab(t).seeded()
	l.ok(l.poll())
	r, err := l.current()
	l.ok(err)
	for i, d := range []string{"omani.works", "omani.works", "omani.works", "omantel.biz", "omantel.biz", "omantel.biz", "omantel.biz"} {
		l.deps = append(l.deps, deployment{ID: "d" + string(rune('0'+i)), Status: "wiped", FQDN: "hw2" + string(rune('0'+i)) + "." + d, StartedAt: "2027-01-01T18:00:00Z"})
	}
	l.ok(l.target(r.ID, l.api))
	if !strings.Contains(l.log.String(), "fqdn=hw27.omani.works\n") {
		t.Errorf("target prints %s", l.log)
	}
	l.log.Reset()
	l.deps = append(l.deps, deployment{ID: "x", Status: "wiped", FQDN: "hw27.omani.works", StartedAt: "2027-01-01T18:00:00Z"})
	l.refused(l.target(r.ID, l.api), "4 fires")
}

// The count of a night: which red tests a round of a pull request of the release had left out.
func TestTheNightCountsTheRedTestsARoundLeftOut(t *testing.T) {
	l := newNightLab(t).seeded()
	l.git["show refs/heads/main:docs/ledger/gates.yaml"] = "checks"
	l.git[".checks "+l.path("gates.yaml")] = `[{"id":"C1","runs_in":["cloud"]},{"id":"L1","runs_in":["local","cloud"]},{"id":"L2","runs_in":["local"]}]`
	l.git["show refs/heads/main:docs/ledger/acceptance/hw9-1.json"] = `{"deployment_id":"another","result":"FAIL","finished_at":"2027-01-09","checks":[{"id":"X","state_at_run":"required","status":"FAIL"}]}`
	l.git["show refs/heads/main:docs/ledger/acceptance/hw9-2.json"] = `{"deployment_id":"` + nightNew + `","result":"FAIL","finished_at":"2027-01-02","checks":[
		{"id":"L1","state_at_run":"required","status":"FAIL"},{"id":"C1","state_at_run":"required","status":"FAIL"},
		{"id":"L2","state_at_run":"required","status":"PASS"},{"id":"P","state_at_run":"pending","status":"FAIL"},{"id":"S","state_at_run":"required","status":"SKIP"}]}`
	l.git["refs/heads/main docs/ledger/acceptance/"] = "docs/ledger/acceptance/hw9-1.json\ndocs/ledger/acceptance/hw9-2.json\ndocs/ledger/acceptance/hw90-3.json\n"
	judge := func() *nightCount {
		t.Helper()
		l.deps = nil
		night := l.at(nightJudging)
		night.CreatedAt = l.clock
		l.ok(l.save(night))
		l.ok(l.poll())
		r, err := l.current()
		l.ok(err)
		if r.State != nightJudged || r.Verdict != "FAIL" || !slices.Equal(r.Count.Red, []string{"C1", "L1"}) || !slices.Equal(r.Count.NotRun, []string{"S"}) {
			t.Fatalf("the record is %+v, its count %+v", r, r.Count)
		}
		return r.Count
	}
	// No earlier night: only what no round ever runs is counted, the rest is said to be not known.
	if c := judge(); !slices.Equal(c.names(), []string{"C1"}) || !slices.Equal(c.Unknown, []string{"L1"}) {
		t.Errorf("without an earlier night: %+v", c)
	}
	id := "n20261231-0123456789ab"
	l.ok(writeNight(l.path("history", id+".json"), &nightRecord{ID: id, Mark: nightMarkPrefix + id, State: nightRemoved, Candidate: nightCand0,
		CreatedAt: l.clock.Add(-48 * time.Hour), Count: &nightCount{Ran: 1}}))
	l.git["log --format=%s 0fedcba..abcdef0"] = "fix(a): one (#11)\nMerge pull request #12 from x\nfix: reverts (#9) in words\n"
	head := func(pr, sha, workflow, desc string) {
		t.Helper()
		l.ok(os.MkdirAll(filepath.Join(l.ci, pr, sha), 0o750))
		l.ok(os.MkdirAll(filepath.Join(l.ci, "ledger"), 0o750))
		writeFile(t, filepath.Join(l.ci, "ledger", sha+".tsv"), share{Context: "c", Workflow: workflow, Start: 1, State: "success", Desc: desc}.line())
	}
	head("11", "aaaaaaaaaaaa", "conformance-local.yaml", "")
	if c := judge(); !slices.Equal(c.names(), []string{"C1"}) || !slices.Equal(c.Unknown, []string{"L1"}) {
		t.Errorf("the round of 12 cannot be read: %+v", c)
	}
	head("12", "bbbbbbbbbbbb", "conformance-local.yaml", "")
	if c := judge(); !slices.Equal(c.names(), []string{"C1"}) || len(c.Unknown) != 0 {
		t.Errorf("both rounds ran the local pack: %+v", c)
	}
	head("12", "bbbbbbbbbbbb", "conformance-local.yaml", "skipped: the install is judged on main after merges, not on a pull request")
	if c := judge(); !slices.Equal(c.names(), []string{"C1", "L1"}) || !slices.Equal(c.LeftOut["L1"], []int{12}) || !slices.Equal(c.LeftOut["C1"], []int{11, 12}) {
		t.Errorf("the round of 12 left the local pack out: %+v", c)
	}
	l.log.Reset()
	l.ok(l.counts())
	if !strings.HasSuffix(l.log.String(), "FAIL\tred=2\tleft-out=2\tunknown=0\tnot-run=1\tC1 L1\tS\n") {
		t.Errorf("counts prints %q", l.log)
	}
	// A red night stays for whoever repairs what is red, until the next one is due.
	r, err := l.current()
	l.ok(err)
	r.CreatedAt = l.clock
	l.ok(l.save(r))
	l.ok(l.poll())
	if len(l.started) != 0 {
		t.Errorf("a red night is removed at once: %v", l.started)
	}
	l.clock = l.clock.Add(24 * time.Hour)
	l.ok(l.poll())
	if l.lastStart() != "release-night-end.yaml night="+r.ID {
		t.Errorf("when the next night is due: %q", l.lastStart())
	}
}
