package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Each test here holds one guard of the night: it is red when that guard alone is taken out.

// cli runs ownci night as the workflows and a person do; it returns the exit code and what it said on stderr.
func (l *nightLab) cli(args ...string) (int, string) {
	l.t.Helper()
	var out, errs bytes.Buffer
	rc := runNight(append([]string{args[0], "-dir", l.dir, "-conf", l.conf}, args[1:]...), &out, &errs)
	return rc, errs.String()
}

// answers puts a mothership in front of the lab that says body to every read of path ("" is the list).
func (l *nightLab) answers(path, body string) {
	old := l.api.url
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := strings.TrimPrefix(r.URL.Path, "/d"); p != path {
			http.Redirect(w, r, old+p, http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	l.t.Cleanup(srv.Close)
	l.api.url = srv.URL + "/d"
}

// A record whose mark is not the whole mark of its id is no record: nothing starts, is compared or removed by it.
func TestARecordWithoutItsWholeMarkIsNotRead(t *testing.T) {
	for name, change := range map[string]func(r *nightRecord){
		"no mark":            func(r *nightRecord) { r.Mark = "" },
		"the bare prefix":    func(r *nightRecord) { r.Mark = nightMarkPrefix },
		"half of the mark":   func(r *nightRecord) { r.Mark = r.Mark[:len(r.Mark)-6] },
		"one letter more":    func(r *nightRecord) { r.Mark += "0" },
		"another night's":    func(r *nightRecord) { r.Mark = "nightly-n20270101-ffffffffffff" },
		"a word of a person": func(r *nightRecord) { r.Mark = "Example" },
	} {
		t.Run(name, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.at(nightRemoving)
			id := r.ID
			change(r)
			l.deps[0].Mark = r.Mark // even when the mothership holds the same
			l.ok(l.save(r))
			l.refused(l.mayRemove(id, l.api), "is no record of a night")
			r.State = nightJudged
			r.Verdict = "PASS"
			l.ok(l.save(r))
			if err := l.poll(); err == nil || !strings.Contains(err.Error(), "is no record of a night") || len(l.started) != 0 {
				t.Errorf("poll: %v, started %v", err, l.started)
			}
		})
	}
}

// An answer that is no list says nothing about what stands: it is never read as "nothing stands".
func TestAnAnswerThatIsNoListIsAFault(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"deployments":null}`, `{"error":"try again"}`, `"x"`} {
		t.Run(body, func(t *testing.T) {
			l := newNightLab(t).seeded()
			r := l.at(nightRemoving)
			r.DeploymentID = "" // an empty list would close this night as never installed
			l.ok(l.save(r))
			l.answers("", body)
			l.refused(l.mayRemove(r.ID, l.api), "no list of deployments")
			if l.state() != nightRemoving {
				t.Errorf("the state is %q", l.state())
			}
			r.State, r.FQDN = nightStarted, ""
			l.ok(l.save(r))
			l.refused(l.target(r.ID, l.api), "no list of deployments")
		})
	}
}

// The mark is taken only from an answer about the deployment that was asked for.
func TestTheAnswerForOneDeploymentIsAboutThatOne(t *testing.T) {
	l := newNightLab(t)
	r := l.at(nightRemoving)
	other := l.deps[0]
	other.ID = "cccc3333"
	b, err := json.Marshal(other)
	l.ok(err)
	l.answers("/"+nightNew, string(b))
	l.refused(l.mayRemove(r.ID, l.api), `answers for "cccc3333" when asked for `+nightNew)
}

func TestTheWordOfAnOwnerNamesHim(t *testing.T) {
	l := newNightLab(t).seeded()
	r := l.at(nightReleased)
	r.Released = true
	l.ok(l.save(r))
	for _, by := range []string{"", "  "} {
		if rc, said := l.cli("owner-removed", "-night", r.ID, "-by", by); rc != 2 || !strings.Contains(said, "needs -by") {
			t.Errorf("owner-removed -by %q: exit %d, %s", by, rc, said)
		}
	}
	l.ok(l.poll())
	if l.state() != nightReleased || len(l.started) != 0 {
		t.Errorf("without the word of its owner: state %s, started %v", l.state(), l.started)
	}
}

// Without a name nothing could be removed again when the id of the answer is lost.
func TestNothingFiresWithoutTheNameOfTheInstallation(t *testing.T) {
	l := newNightLab(t)
	r := l.at(nightStarted)
	r.FQDN, r.DeploymentID = "", ""
	l.ok(l.save(r))
	if rc, said := l.cli("firing", "-night", r.ID); rc != 1 || !strings.Contains(said, "target did not run") || l.state() != nightStarted {
		t.Errorf("exit %d, %s, state %s", rc, said, l.state())
	}
}

func TestANightFiresOnlyFromItsStart(t *testing.T) {
	for _, state := range []string{nightFiring, nightInstalling, nightInstalled, nightJudging, nightJudged, nightRemoving, nightReleased, nightFailed} {
		l := newNightLab(t)
		r := l.at(state)
		if rc, said := l.cli("firing", "-night", r.ID); rc != 1 || !strings.Contains(said, "not started") || l.state() != state {
			t.Errorf("firing from %s: exit %d, %s, state %s", state, rc, said, l.state())
		}
	}
}

// Only a word given after the release counts: the parent found then that it cannot wipe.
func TestAReleaseSpendsTheWordOfTheOwner(t *testing.T) {
	l := newNightLab(t).seeded()
	r := l.at(nightRemoving)
	r.OwnerDone = "an earlier word"
	l.ok(l.save(r))
	if rc, said := l.cli("released", "-night", r.ID); rc != 0 {
		t.Fatal(said)
	}
	if got, err := l.current(); err != nil || got.State != nightReleased || !got.Released || got.OwnerDone != "" {
		t.Fatalf("after the release: %+v (%v)", got, err)
	}
	l.ok(l.poll())
	if len(l.started) != 0 {
		t.Errorf("an earlier word starts the sweep: %v", l.started)
	}
}

// With the id lost the list is searched by the whole name: what bears another one is passed over, neither
// removed nor a reason to stop.
func TestALostIdIsFoundAmongOthersByItsName(t *testing.T) {
	l := newNightLab(t)
	r := l.at(nightRemoving)
	r.DeploymentID = ""
	l.ok(l.save(r))
	mine := l.deps[0]
	others := []deployment{{ID: "stand", Status: "ready", FQDN: "hw7.omani.works"}, {ID: "dddd4444", Status: "ready", FQDN: "hw91.omani.works", Mark: r.Mark}}
	l.deps = append(others, mine)
	l.ok(l.mayRemove(r.ID, l.api))
	if !strings.Contains(l.log.String(), "id="+nightNew+"\nfqdn=hw9.omani.works\nhow=wipe\n") {
		t.Errorf("may-remove prints %s", l.log)
	}
}
