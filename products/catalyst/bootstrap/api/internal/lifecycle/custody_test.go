package lifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The custody tests (SOV-430) run the release and the custody report on real
// directories and a fake of the parent's memory of one child.

const (
	custID      = "0123456789abcdef"
	custOther   = "0123456789abcdee"
	custOwner   = "owner@omani.homes"
	custFQDN    = "c.omani.works"
	custLineage = "4d6e2c1a-7b3f-4c2e-9a1d-5f6b7c8d9e0a"
	custSerial  = int64(7)
)

var (
	custDone = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	custNow  = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
)

// custStore is the parent's memory of one child.
type custStore struct {
	mu           sync.Mutex
	places       Places
	rec          store.Record
	cred         bool
	loops        []string
	clients      []string
	loopsStay    bool  // Unwatch does not end the loops
	credStays    bool  // Forget does not drop the credential
	releaseErr   error // Release fails with it
	keepsFull    bool  // Release saves the tombstone but keeps the full record in memory
	unwatched    int
	forgot       int
	released     int
	kubeAtForget int // the child's kubeconfig files on disk when Forget ran
	compareErr   error
	callersEnded []string // the calls of EndCaller
	compared     int      // the comparisons made: one is saved, a later call keeps it
}

// CompareKeys finds what it compares in the child's variables file, as the
// parent does: after a purge there is nothing left and both answers are true.
func (s *custStore) CompareKeys(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.compareErr != nil || s.rec.Custody.OperatorCredentialSame != nil {
		return s.compareErr
	}
	s.compared++
	_, err := os.Stat(filepath.Join(s.places.Tofu, id, "tofu.auto.tfvars.json"))
	s.rec.Custody.OperatorCredentialSame = map[string]bool{"hetzner": err != nil}
	s.rec.Custody.CredentialKnownElsewhere = map[string]bool{"hetzner": err != nil}
	return nil
}

func (s *custStore) Child(id string) (Child, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.rec.ID {
		return Child{}, false
	}
	return Child{Record: s.rec, CloudCredential: s.cred, StandingLoops: slices.Clone(s.loops),
		ClusterClients: slices.Clone(s.clients)}, true
}

func (s *custStore) Places() Places {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.places
}

func (s *custStore) Unwatch(string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unwatched++
	if !s.loopsStay {
		s.loops = nil
	}
}

func (s *custStore) Forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgot++
	for _, dir := range s.places.Kubeconfigs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			n := e.Name()
			if (strings.HasPrefix(n, id+".") || strings.HasPrefix(n, id+"-")) && strings.HasSuffix(n, ".yaml") {
				s.kubeAtForget++
			}
		}
	}
	s.clients = nil
	s.cred = s.cred && s.credStays
}

func (s *custStore) Release(id string, tomb store.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseErr != nil {
		return s.releaseErr
	}
	raw, err := json.Marshal(tomb)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.places.Records, id+".json"), raw, 0o600); err != nil {
		return err
	}
	if !s.keepsFull {
		s.rec = tomb
	}
	s.released++
	return nil
}

func (s *custStore) EndCaller(id, mailService string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callersEnded = append(s.callersEnded, id+" "+mailService)
}

// Strike strikes the note on disk with the real store.
func (s *custStore) Strike(id, done string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := store.New(s.places.Records)
	if err != nil {
		return err
	}
	rec, err := st.Strike(id, done)
	if err == nil {
		s.rec = rec
	}
	return err
}

func (s *custStore) state() (released int, status, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.released, s.rec.Status, s.rec.Custody.ReleaseTokenHash
}

type custFixture struct {
	t       *testing.T
	root    string
	p       Places
	st      *custStore
	c       *Custody
	logs    *bytes.Buffer
	token   string
	planted map[string][]string
	keep    []string
	h       http.Handler
}

// custFull is the full record of a handed-over deployment, as the parent
// saves it (the credential redacted).
func custFull(id, hash string) store.Record {
	done := custDone
	return store.Record{
		ID: id, Status: "ready", OwnerEmail: custOwner, StartedAt: custDone.Add(-time.Hour),
		Request: store.RedactedRequest{OrgName: "Acme", SovereignFQDN: custFQDN,
			Credentials: map[string]string{"hcloud_token": provisioner.RedactedMarker}},
		Result:  &provisioner.Result{HandoverCompletedAt: &done, LoadBalancerIP: "192.0.2.7"},
		Custody: store.Custody{CloudAccount: AccountOwnerHeld, ReleaseTokenHash: hash},
	}
}

// custNew is a handed-over child with its release token and something held at
// every place, beside another deployment's files that every purge keeps.
func custNew(t *testing.T) *custFixture {
	t.Helper()
	root := t.TempDir()
	p := Places{
		Tofu:        filepath.Join(root, "tofu"),
		Kubeconfigs: []string{filepath.Join(root, "kube1"), filepath.Join(root, "kube2")},
		Snapshots:   filepath.Join(root, "snaps"),
		Jobs:        filepath.Join(root, "jobs"),
		Records:     filepath.Join(root, "records"),
	}
	token, hash, err := MintReleaseToken()
	if err != nil {
		t.Fatal(err)
	}
	rec := custFull(custID, hash)
	f := &custFixture{t: t, root: root, p: p, token: token, logs: &bytes.Buffer{}, planted: map[string][]string{},
		st: &custStore{places: p, rec: rec, cred: true, loops: []string{"helm-watch"}, clients: []string{custID, custID + "-b"}}}
	f.c = &Custody{Store: f.st, Log: slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now: func() time.Time { return custNow }}
	f.plant(custID)
	f.plant(custOther)
	f.keep = append(slices.Clone(f.planted[custOther]), filepath.Join(p.Kubeconfigs[0], custID+"0.yaml"),
		filepath.Join(p.Records, custOther+".json"))
	f.write(filepath.Join(p.Kubeconfigs[0], custID+"0.yaml"), "not a file of the child")
	f.saveDisk(rec)
	f.write(filepath.Join(p.Records, custOther+".json"), custJSON(t, custFull(custOther, "")))
	r := chi.NewRouter()
	r.Post("/api/v1/handover/finalise/{id}", f.c.Finalise)
	r.Get("/api/v1/deployments/{id}/custody", f.c.Report)
	f.h = r
	return f
}

func custJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f *custFixture) write(path, body string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *custFixture) saveDisk(rec store.Record) {
	f.write(filepath.Join(f.p.Records, rec.ID+".json"), custJSON(f.t, rec))
}

// plant writes a file of id at every place, and records each.
func (f *custFixture) plant(id string) {
	p := f.p
	files := []struct{ path, body string }{
		{filepath.Join(p.Tofu, id, "terraform.tfstate"), fmt.Sprintf(`{"version":4,"serial":%d,"lineage":%q}`, custSerial, custLineage)},
		{filepath.Join(p.Tofu, id, "tofu.auto.tfvars.json"), `{"region":"fsn1"}`},
		{filepath.Join(p.Kubeconfigs[0], id+".yaml"), "apiVersion: v1"},
		{filepath.Join(p.Kubeconfigs[0], id+".peer"), "peer"},
		{filepath.Join(p.Kubeconfigs[0], id+".nodeip"), "10.0.0.2"},
		{filepath.Join(p.Kubeconfigs[0], id+"-cloudinit.log"), "log"},
		{filepath.Join(p.Kubeconfigs[1], id+"-b.yaml"), "apiVersion: v1"},
		{filepath.Join(p.Kubeconfigs[1], id+"-b.peer"), "peer"},
		{filepath.Join(p.Kubeconfigs[1], "."+id+"-b.yaml.tmp"), "partial"},
		{filepath.Join(p.Snapshots, id+"-HelmRelease.json"), "{}"},
		{filepath.Join(p.Snapshots, id+"-b-Kustomization.json"), "{}"},
		{filepath.Join(p.Jobs, id, "job-1.json"), "{}"},
		{filepath.Join(p.Jobs, id, "executions", "x.json"), "{}"},
		{filepath.Join(p.Records, "."+id+".json.42.tmp"), "{"},
	}
	for _, file := range files {
		f.write(file.path, file.body)
		f.planted[id] = append(f.planted[id], file.path)
	}
	f.planted[id] = append(f.planted[id], filepath.Join(p.Tofu, id), filepath.Join(p.Jobs, id))
}

// left returns the planted paths of id still on disk.
func (f *custFixture) left(id string) []string {
	var out []string
	for _, path := range f.planted[id] {
		if _, err := os.Lstat(path); err == nil {
			out = append(out, path)
		}
	}
	return out
}

// kept fails the test when a file of another deployment is gone.
func (f *custFixture) kept() {
	f.t.Helper()
	for _, path := range f.keep {
		if _, err := os.Lstat(path); err != nil {
			f.t.Errorf("a file that is not the child's is gone: %v", err)
		}
	}
}

// clean makes the child a released one the parent holds nothing of.
func (f *custFixture) clean() {
	f.t.Helper()
	for _, path := range f.planted[custID] {
		if err := os.RemoveAll(path); err != nil {
			f.t.Fatal(err)
		}
	}
	tomb := Tombstone(f.st.rec, custNow, custSerial, custLineage)
	f.st.rec, f.st.cred, f.st.loops, f.st.clients = tomb, false, nil, nil
	f.saveDisk(tomb)
}

func (f *custFixture) do(method, path, auth, email, body string) (int, Report, string) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if email != "" {
		req.Header.Set("X-User-Email", email)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	var rep Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		f.t.Fatalf("%s %s answered %d, not JSON: %v: %s", method, path, w.Code, err, w.Body.String())
	}
	return w.Code, rep, w.Body.String()
}

func (f *custFixture) finalise(auth, body string) (int, Report, string) {
	return f.do(http.MethodPost, "/api/v1/handover/finalise/"+custID, auth, "", body)
}

func (f *custFixture) report() (int, Report, string) {
	return f.do(http.MethodGet, "/api/v1/deployments/"+custID+"/custody", "", "", "")
}

func (f *custFixture) bearer() string { return "Bearer " + f.token }

func custBody(serial int64, lineage string, boot, cloud bool) string {
	return fmt.Sprintf(`{"stateSerial":%d,"stateLineage":%q,"bootstrapAccessRevoked":%t,"cloudCredentialRevoked":%t}`,
		serial, lineage, boot, cloud)
}

var custGood = custBody(custSerial, custLineage, true, true)

func custSame(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// TestCustodyScanReadsStoresNotFlags: each row plants one leftover of the
// child at one place; the scan finds exactly that place, from the stores
// themselves.
func TestCustodyScanReadsStoresNotFlags(t *testing.T) {
	base := custNew(t)
	base.clean()
	code, rep, raw := base.report()
	if code != http.StatusOK || !rep.NothingHeld || len(rep.Found) != 0 || len(rep.NotKnown) != 0 ||
		rep.State != CustodyReleased || rep.Holds.DeploymentRecord != RecordTombstone {
		t.Fatalf("a released child with nothing left: %d %s", code, raw)
	}
	base.kept()

	tombWith := func(f *custFixture, edit func(*store.Record)) {
		rec := Tombstone(f.st.rec, custNow, custSerial, custLineage)
		edit(&rec)
		f.saveDisk(rec)
	}
	rows := []struct {
		name  string
		plant func(f *custFixture)
		want  []string
	}{
		{"an OpenTofu work directory", func(f *custFixture) {
			if err := os.MkdirAll(filepath.Join(f.p.Tofu, custID), 0o750); err != nil {
				t.Fatal(err)
			}
		}, []string{"tofuWorkdir"}},
		{"an OpenTofu state", func(f *custFixture) {
			f.write(filepath.Join(f.p.Tofu, custID, "terraform.tfstate"), "{}")
		}, []string{"tofuWorkdir", "stateFile"}},
		{"an OpenTofu variables file", func(f *custFixture) {
			f.write(filepath.Join(f.p.Tofu, custID, "tofu.auto.tfvars.json"), "{}")
		}, []string{"tofuWorkdir", "variablesFile"}},
		{"a kubeconfig in the first directory", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[0], custID+".yaml"), "x")
		}, []string{"kubeconfigs"}},
		{"a region's kubeconfig in the second directory", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[1], custID+"-b.yaml"), "x")
		}, []string{"kubeconfigs"}},
		{"a peer token", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[1], custID+"-b.peer"), "x")
		}, []string{"peerTokens"}},
		{"a node address", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[0], custID+".nodeip"), "x")
		}, []string{"otherFiles"}},
		{"a cloud-init log", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[0], custID+"-cloudinit.log"), "x")
		}, []string{"otherFiles"}},
		{"a temporary kubeconfig", func(f *custFixture) {
			f.write(filepath.Join(f.p.Kubeconfigs[1], "."+custID+"-b.yaml.tmp"), "x")
		}, []string{"otherFiles"}},
		{"a temporary record", func(f *custFixture) {
			f.write(filepath.Join(f.p.Records, "."+custID+".json.7.tmp"), "x")
		}, []string{"otherFiles"}},
		{"a cluster client", func(f *custFixture) { f.st.clients = []string{custID + "-b"} }, []string{"clusterClients"}},
		{"a cache snapshot", func(f *custFixture) {
			f.write(filepath.Join(f.p.Snapshots, custID+"-b-HelmRelease.json"), "{}")
		}, []string{"cacheSnapshots"}},
		{"a job record", func(f *custFixture) {
			f.write(filepath.Join(f.p.Jobs, custID, "executions", "e.json"), "{}")
		}, []string{"jobRecords"}},
		{"the credential in memory", func(f *custFixture) { f.st.cred = true }, []string{"cloudCredential"}},
		{"a credential value on the record on disk", func(f *custFixture) {
			tombWith(f, func(r *store.Record) { r.Request.Credentials = map[string]string{"hcloud_token": "planted"} })
		}, []string{"cloudCredential", "deploymentRecord"}},
		{"an Object Storage key on the record on disk", func(f *custFixture) {
			tombWith(f, func(r *store.Record) { r.Request.ObjectStorageSecretKey = "planted" })
		}, []string{"cloudCredential", "deploymentRecord"}},
		{"a standing loop", func(f *custFixture) { f.st.loops = []string{"retry-loop"} }, []string{"standingLoops"}},
		{"the token's hash in memory", func(f *custFixture) { f.st.rec.Custody.ReleaseTokenHash = tokenHash("t") },
			[]string{"releaseToken", "deploymentRecord"}},
		{"the token's hash on disk", func(f *custFixture) {
			tombWith(f, func(r *store.Record) { r.Custody.ReleaseTokenHash = tokenHash("t") })
		}, []string{"releaseToken", "deploymentRecord"}},
		{"the hash of a token not confirmed in memory", func(f *custFixture) {
			f.st.rec.Custody.UnconfirmedReleaseTokenHashes = []string{tokenHash("t")}
		}, []string{"releaseToken", "deploymentRecord"}},
		{"the hash of a token not confirmed on disk", func(f *custFixture) {
			tombWith(f, func(r *store.Record) { r.Custody.UnconfirmedReleaseTokenHashes = []string{tokenHash("t")} })
		}, []string{"releaseToken", "deploymentRecord"}},
		{"the full record in memory", func(f *custFixture) { f.st.rec = custFull(custID, "") }, []string{"deploymentRecord"}},
		{"the full record on disk", func(f *custFixture) { f.saveDisk(custFull(custID, "")) }, []string{"deploymentRecord"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := custNew(t)
			f.clean()
			row.plant(f)
			code, rep, raw := f.report()
			if code != http.StatusOK || rep.NothingHeld || !custSame(rep.Found, row.want) || len(rep.NotKnown) != 0 {
				t.Errorf("found %v, want %v: %s", rep.Found, row.want, raw)
			}
		})
	}

	// The same directory named twice is read once.
	f := custNew(t)
	f.clean()
	f.st.places.Kubeconfigs = []string{f.p.Kubeconfigs[0], f.p.Kubeconfigs[0] + string(filepath.Separator)}
	f.write(filepath.Join(f.p.Kubeconfigs[0], custID+".yaml"), "x")
	if _, rep, raw := f.report(); rep.Holds.Kubeconfigs == nil || *rep.Holds.Kubeconfigs != 1 {
		t.Errorf("one kubeconfig in a directory named twice: %s", raw)
	}

	// Job folders with no file in them hold no job record: the job store
	// makes the folder again when it is read.
	f = custNew(t)
	f.clean()
	if err := os.MkdirAll(filepath.Join(f.p.Jobs, custID, "executions"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, rep, raw := f.report(); !rep.NothingHeld || rep.Holds.JobRecords == nil || *rep.Holds.JobRecords != 0 {
		t.Errorf("empty job folders: %s", raw)
	}
}

// TestCustodyScanNamesAPlaceNotRead: a place not configured or not readable
// is not known, with its sentence and null; nothing held is not claimed.
func TestCustodyScanNamesAPlaceNotRead(t *testing.T) {
	rows := []struct {
		name  string
		fault func(f *custFixture)
		want  []string
	}{
		{"no OpenTofu directory", func(f *custFixture) { f.st.places.Tofu = "" },
			[]string{"tofuWorkdir", "stateFile", "variablesFile"}},
		{"the OpenTofu directory is a file", func(f *custFixture) { f.st.places.Tofu = f.file() },
			[]string{"tofuWorkdir", "stateFile", "variablesFile"}},
		{"no kubeconfig directory", func(f *custFixture) { f.st.places.Kubeconfigs = []string{""} },
			[]string{"kubeconfigs", "peerTokens", "otherFiles"}},
		{"a blank kubeconfig directory", func(f *custFixture) { f.st.places.Kubeconfigs = []string{" "} },
			[]string{"kubeconfigs", "peerTokens", "otherFiles"}},
		{"a kubeconfig directory is a file", func(f *custFixture) { f.st.places.Kubeconfigs[1] = f.file() },
			[]string{"kubeconfigs", "peerTokens", "otherFiles"}},
		{"no snapshot directory", func(f *custFixture) { f.st.places.Snapshots = "" }, []string{"cacheSnapshots"}},
		{"the snapshot directory is a file", func(f *custFixture) { f.st.places.Snapshots = f.file() }, []string{"cacheSnapshots"}},
		{"no job directory", func(f *custFixture) { f.st.places.Jobs = "" }, []string{"jobRecords"}},
		{"the job directory is a file", func(f *custFixture) { f.st.places.Jobs = f.file() }, []string{"jobRecords"}},
		{"no record directory", func(f *custFixture) { f.st.places.Records = "" },
			[]string{"otherFiles", "cloudCredential", "deploymentRecord"}},
		{"a blank record directory", func(f *custFixture) { f.st.places.Records = " " },
			[]string{"otherFiles", "cloudCredential", "deploymentRecord"}},
		{"the record on disk cannot be read", func(f *custFixture) {
			path := filepath.Join(f.p.Records, custID+".json")
			if err := os.Remove(path); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o750); err != nil {
				f.t.Fatal(err)
			}
		}, []string{"cloudCredential", "deploymentRecord"}},
		{"the record on disk is not JSON", func(f *custFixture) {
			f.write(filepath.Join(f.p.Records, custID+".json"), "{")
		}, []string{"cloudCredential", "deploymentRecord"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := custNew(t)
			f.clean()
			f.st.places.Kubeconfigs = slices.Clone(f.p.Kubeconfigs)
			row.fault(f)
			code, rep, raw := f.report()
			if code != http.StatusOK || rep.NothingHeld || len(rep.Found) != 0 || !custSame(rep.NotKnown, row.want) {
				t.Fatalf("not known %v, want %v: %s", rep.NotKnown, row.want, raw)
			}
			var doc struct {
				Holds map[string]any `json:"holds"`
			}
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			for _, place := range row.want {
				if !strings.HasPrefix(rep.Unreadable[place], place+" cannot be read: ") {
					t.Errorf("%s has no sentence: %q", place, rep.Unreadable[place])
				}
				want := any(nil)
				if place == "deploymentRecord" {
					want = recordNotKnown
				}
				if got, ok := doc.Holds[place]; !ok || got != want {
					t.Errorf("holds.%s = %v, want %v", place, got, want)
				}
			}
		})
	}
}

// file is a file where a directory is expected.
func (f *custFixture) file() string {
	path := filepath.Join(f.root, "a-file")
	f.write(path, "x")
	return path
}

// TestFinaliseAdmission: every combination of token, state, body, flags and
// the parent's OpenTofu state; the first check that fails decides, and a
// refusal purges nothing.
func TestFinaliseAdmission(t *testing.T) {
	type cell struct {
		token, state, body string
		boot, cloud        bool
		tfstate            string
	}
	expect := func(c cell) (int, string, string) {
		switch {
		case c.token != "right":
			return http.StatusUnauthorized, "bad-token", ""
		case c.state != CustodyHandedOver:
			return http.StatusConflict, "not-handed-over", "the child is " + c.state
		case c.body != "good":
			return http.StatusBadRequest, "bad-body", ""
		case !c.boot:
			return http.StatusConflict, "flag-not-true", "bootstrapAccessRevoked"
		case !c.cloud:
			return http.StatusConflict, "flag-not-true", "cloudCredentialRevoked"
		case c.tfstate == "child-older" || c.tfstate == "other-lineage":
			return http.StatusConflict, "state-not-held", ""
		}
		return http.StatusOK, "", ""
	}
	wrong, _, err := MintReleaseToken()
	if err != nil {
		t.Fatal(err)
	}
	cells := 0
	for _, token := range []string{"absent", "wrong", "right"} {
		for _, state := range []string{CustodyHeld, CustodyHandedOver, CustodyReleased} {
			for _, body := range []string{"bad", "good"} {
				for _, boot := range []bool{false, true} {
					for _, cloud := range []bool{false, true} {
						for _, tfstate := range []string{"absent", "same", "child-newer", "child-older", "other-lineage"} {
							c := cell{token, state, body, boot, cloud, tfstate}
							cells++
							t.Run(fmt.Sprintf("%s/%s/%s/boot=%t/cloud=%t/%s", token, state, body, boot, cloud, tfstate), func(t *testing.T) {
								f := custNew(t)
								switch c.state {
								case CustodyHeld:
									f.st.rec.Result.HandoverCompletedAt = nil
								case CustodyReleased:
									f.st.rec.Status = StatusReleased
								}
								serial, lineage := custSerial, custLineage
								switch c.tfstate {
								case "absent":
									if err := os.Remove(filepath.Join(f.p.Tofu, custID, "terraform.tfstate")); err != nil {
										t.Fatal(err)
									}
								case "child-newer":
									serial++
								case "child-older":
									serial--
								case "other-lineage":
									lineage = "00000000-0000-4000-8000-000000000000"
								}
								payload := custBody(serial, lineage, c.boot, c.cloud)
								if c.body == "bad" {
									payload = `{"stateSerial":7`
								}
								auth := map[string]string{"absent": "", "wrong": "Bearer " + wrong, "right": f.bearer()}[c.token]
								before := f.left(custID)
								code, rep, raw := f.finalise(auth, payload)
								wantCode, wantErr, wantDetail := expect(c)
								if code != wantCode || rep.Error != wantErr || (wantDetail != "" && rep.Detail != wantDetail) {
									t.Fatalf("answered %d %s, want %d %s %q", code, raw, wantCode, wantErr, wantDetail)
								}
								released, _, _ := f.st.state()
								if code == http.StatusOK {
									if released != 1 || len(f.left(custID)) != 0 || !rep.NothingHeld {
										t.Errorf("released %d, left %v: %s", released, f.left(custID), raw)
									}
									f.kept()
									return
								}
								if released != 0 || f.st.unwatched != 0 || f.st.forgot != 0 || !slices.Equal(before, f.left(custID)) {
									t.Errorf("a refusal purged: released %d, unwatched %d, forgot %d, left %v of %v",
										released, f.st.unwatched, f.st.forgot, f.left(custID), before)
								}
							})
						}
					}
				}
			}
		}
	}
	if cells != 3*3*2*2*2*5 {
		t.Fatalf("%d cells", cells)
	}
}

// TestFinaliseRequiresToken: the release token of this deployment, as a
// Bearer, and nothing else.
func TestFinaliseRequiresToken(t *testing.T) {
	f := custNew(t)
	for name, auth := range map[string]string{
		"none":                       "",
		"the token without a scheme": f.token,
		"another scheme":             "Basic " + f.token,
		"the hash of the token":      "Bearer " + tokenHash(f.token),
		"half the token":             "Bearer " + f.token[:32],
	} {
		if code, rep, raw := f.finalise(auth, custGood); code != http.StatusUnauthorized || rep.Error != "bad-token" {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	other := custFull(custOther, tokenHash(f.token))
	f.st.rec = other
	if code, _, raw := f.finalise(f.bearer(), custGood); code != http.StatusUnauthorized {
		t.Errorf("the token of another deployment: %d %s", code, raw)
	}
	f.st.rec = custFull(custID, "")
	if code, _, raw := f.finalise("Bearer ", custGood); code != http.StatusUnauthorized {
		t.Errorf("a record with no hash and an empty token: %d %s", code, raw)
	}
	const unknown = "an-id-the-parent-never-held"
	if code, _, raw := f.do(http.MethodPost, "/api/v1/handover/finalise/"+unknown, f.bearer(), "", custGood); code != http.StatusUnauthorized {
		t.Errorf("an unknown id: %d %s", code, raw)
	}
	if _, held := releaseLocks.Load(unknown); held {
		t.Error("a release of an unknown id took a release lock: a caller without a session grows the lock map")
	}
	if released, _, _ := f.st.state(); released != 0 || len(f.left(custID)) != len(f.planted[custID]) {
		t.Errorf("a refused token purged: released %d", released)
	}
}

// TestFinaliseRejectsFalseBodyFlag: a flag the child sends false is a 409
// naming it, and nothing is purged.
func TestFinaliseRejectsFalseBodyFlag(t *testing.T) {
	for _, row := range []struct {
		boot, cloud bool
		flag        string
	}{{false, true, "bootstrapAccessRevoked"}, {true, false, "cloudCredentialRevoked"}, {false, false, "bootstrapAccessRevoked"}} {
		f := custNew(t)
		code, rep, raw := f.finalise(f.bearer(), custBody(custSerial, custLineage, row.boot, row.cloud))
		if code != http.StatusConflict || rep.Error != "flag-not-true" || rep.Detail != row.flag {
			t.Errorf("boot=%t cloud=%t: %d %s", row.boot, row.cloud, code, raw)
		}
		if released, _, hash := f.st.state(); released != 0 || hash == "" || len(f.left(custID)) != len(f.planted[custID]) {
			t.Errorf("a false flag purged or used the token")
		}
	}
}

// TestFinaliseBody: the body of a release, field by field.
func TestFinaliseBody(t *testing.T) {
	for body, ok := range map[string]bool{
		custGood: true,
		`{"stateSerial":0,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":false,"cloudCredentialRevoked":false}`: true,
		`{}`: false,
		`[]`: false,
		`{"stateSerial":-1,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`:                 false,
		`{"stateSerial":1.5,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`:                false,
		`{"stateSerial":7,"stateLineage":"not-a-uuid","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`:                           false,
		`{"stateSerial":7,"stateLineage":"` + strings.ToUpper(custLineage) + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`: false,
		`{"stateSerial":7,"stateLineage":"` + custLineage + `","cloudCredentialRevoked":true}`:                                                false,
		`{"stateSerial":7,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true}`:                                                false,
		`{"stateSerial":7,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":"yes"}`:                 false,
		`{"stateSerial":7,"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true,"x":1}`:            false,
		`{"stateLineage":"` + custLineage + `","bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`:                                  false,
	} {
		_, err := decodeFinalise(strings.NewReader(body))
		if (err == nil) != ok {
			t.Errorf("%s: %v, want ok=%t", body, err, ok)
		}
	}
}

// TestFinalisePurgesAndReports: a release purges every place in order, keeps
// another deployment's files, saves the tombstone and reports nothing held.
func TestFinalisePurgesAndReports(t *testing.T) {
	f := custNew(t)
	code, rep, raw := f.report()
	if code != http.StatusOK || rep.NothingHeld || rep.State != CustodyHandedOver || len(rep.NotKnown) != 0 ||
		!custSame(rep.Found, []string{"tofuWorkdir", "stateFile", "variablesFile", "kubeconfigs", "peerTokens", "otherFiles",
			"clusterClients", "cacheSnapshots", "jobRecords", "cloudCredential", "standingLoops", "releaseToken", "deploymentRecord"}) {
		t.Fatalf("before the release: %d %s", code, raw)
	}
	code, rep, raw = f.finalise(f.bearer(), custBody(custSerial+1, custLineage, true, true))
	if code != http.StatusOK || !rep.NothingHeld || rep.State != CustodyReleased || len(rep.Found) != 0 ||
		len(rep.NotKnown) != 0 || rep.Holds.DeploymentRecord != RecordTombstone || rep.Holds.ReleaseToken ||
		rep.ReleasedAt != custNow.Format(time.RFC3339) || rep.CloudAccount != AccountOwnerHeld || rep.Error != "" ||
		rep.HandoverCompletedAt != custDone.Format(time.RFC3339) || rep.SovereignFQDN != custFQDN {
		t.Fatalf("the release: %d %s", code, raw)
	}
	if left := f.left(custID); len(left) != 0 {
		t.Errorf("left after the release: %v", left)
	}
	f.kept()
	if f.st.unwatched != 1 || f.st.forgot != 1 || f.st.kubeAtForget != 0 {
		t.Errorf("unwatched %d, forgot %d, kubeconfigs on disk when the clients were dropped %d",
			f.st.unwatched, f.st.forgot, f.st.kubeAtForget)
	}
	tomb := f.st.rec
	if !IsTombstone(tomb) || *tomb.Custody.StateSerial != custSerial+1 || tomb.Custody.StateLineage != custLineage {
		t.Errorf("the record kept: %+v", tomb.Custody)
	}
	disk, err := fs.ReadFile(os.DirFS(f.p.Records), custID+".json")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"releaseTokenHash", tokenHash(f.token), "192.0.2.7", "hcloud_token"} {
		if strings.Contains(string(disk), gone) {
			t.Errorf("the record on disk holds %q", gone)
		}
	}
	if !strings.Contains(f.logs.String(), "custody: the child is released") {
		t.Errorf("no log line of the release: %s", f.logs.String())
	}
	if code, rep, raw := f.report(); code != http.StatusOK || !rep.NothingHeld || rep.State != CustodyReleased {
		t.Errorf("the custody report after the release: %d %s", code, raw)
	}
}

// TestFinalisePurgesTheWorkingDirectoryOfEveryCloud: a child on two clouds has
// a second working directory, with the state and the key of its second cloud.
// The report finds it also when the first one is gone, the release removes it,
// and another deployment's stays.
func TestFinalisePurgesTheWorkingDirectoryOfEveryCloud(t *testing.T) {
	f := custNew(t)
	second, other := filepath.Join(f.p.Tofu, custID+"~r1"), filepath.Join(f.p.Tofu, custOther+"~r1")
	for _, dir := range []string{second, other} {
		f.write(filepath.Join(dir, "terraform.tfstate"), `{"version":4,"serial":1,"lineage":"x"}`)
		f.write(filepath.Join(dir, "tofu.auto.tfvars.json"), `{"aws_secret_key":"v"}`)
	}
	finalise := func() (int, Report, string) {
		return f.do(http.MethodPost, "/api/v1/handover/finalise/"+custID+"?heldState=r1:1:x", f.bearer(), "", custGood)
	}
	first, aside := filepath.Join(f.p.Tofu, custID), filepath.Join(f.root, "aside")
	if err := os.Rename(first, aside); err != nil {
		t.Fatal(err)
	}
	if _, rep, raw := f.report(); !slices.Contains(rep.Found, "tofuWorkdir") || !slices.Contains(rep.Found, "stateFile") || !slices.Contains(rep.Found, "variablesFile") {
		t.Fatalf("the second cloud's directory is not found: %s", raw)
	}
	if err := os.Rename(aside, first); err != nil {
		t.Fatal(err)
	}
	f.c.remove = func(path string) error {
		if path == second {
			return errors.New("input/output error")
		}
		return os.RemoveAll(path)
	}
	if code, rep, raw := finalise(); code != http.StatusInternalServerError || !slices.Equal(rep.Failed, []string{"tofuWorkdir"}) || rep.NothingHeld {
		t.Fatalf("the second cloud's directory stays: %d %s", code, raw)
	}
	f.c.remove = nil
	if code, rep, raw := finalise(); code != http.StatusOK || !rep.NothingHeld {
		t.Fatalf("the repeat: %d %s", code, raw)
	}
	if _, err := os.Stat(second); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the second cloud's working directory is left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "terraform.tfstate")); err != nil {
		t.Errorf("another deployment's working directory is gone: %v", err)
	}
	f.kept()
}

// TestTheKeyIsComparedBeforeThePurge: the comparison needs the key the purge
// removes. It is saved first, a save that fails purges nothing, and a release
// that is repeated after a half purge gives the first result.
func TestTheKeyIsComparedBeforeThePurge(t *testing.T) {
	f := custNew(t)
	all := len(f.left(custID))
	f.st.compareErr = errors.New("no space left on device")
	if code, rep, raw := f.finalise(f.bearer(), custGood); code != http.StatusInternalServerError || rep.Error != "not-compared" || len(f.left(custID)) != all {
		t.Fatalf("the comparison was not saved: %d %s, %d of %d files left", code, raw, len(f.left(custID)), all)
	}
	f.st.compareErr, f.st.releaseErr = nil, errors.New("no space left on device")
	if code, _, raw := f.finalise(f.bearer(), custGood); code != http.StatusInternalServerError || len(f.left(custID)) == all {
		t.Fatalf("the interrupted release: %d %s", code, raw)
	}
	f.st.releaseErr = nil
	code, rep, raw := f.do(http.MethodPost, "/api/v1/handover/finalise/"+custID+"?mailService=own&credential=adopted", f.bearer(), "", custGood)
	want := map[string]bool{"hetzner": false}
	if code != http.StatusOK || f.st.compared != 1 || !maps.Equal(rep.OperatorCredentialSame, want) || !maps.Equal(rep.CredentialKnownElsewhere, want) {
		t.Fatalf("the repeat: %d, %d comparisons, %s", code, f.st.compared, raw)
	}
	if c := f.st.rec.Custody; !c.CredentialAdopted || !maps.Equal(c.OperatorCredentialSame, want) || !maps.Equal(c.CredentialKnownElsewhere, want) {
		t.Errorf("the tombstone: %+v", c)
	}
	if _, rep, raw := f.report(); !maps.Equal(rep.OperatorCredentialSame, want) || !maps.Equal(rep.CredentialKnownElsewhere, want) {
		t.Errorf("the report after the release: %s", raw)
	}
}

// TestFinaliseIsSingleUse: the token of a completed release is refused, and
// of two releases at once one completes.
func TestFinaliseIsSingleUse(t *testing.T) {
	f := custNew(t)
	if code, _, raw := f.finalise(f.bearer(), custGood); code != http.StatusOK {
		t.Fatalf("the release: %d %s", code, raw)
	}
	if code, rep, raw := f.finalise(f.bearer(), custGood); code != http.StatusUnauthorized || rep.Error != "bad-token" {
		t.Errorf("a second use: %d %s", code, raw)
	}

	g := custNew(t)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/handover/finalise/"+custID, strings.NewReader(custGood))
			req.Header.Set("Authorization", g.bearer())
			w := httptest.NewRecorder()
			g.h.ServeHTTP(w, req)
			codes[i] = w.Code
		}()
	}
	wg.Wait()
	slices.Sort(codes)
	if released, _, _ := g.st.state(); !slices.Equal(codes, []int{http.StatusOK, http.StatusUnauthorized}) || released != 1 {
		t.Errorf("two releases at once: %v, released %d", codes, released)
	}
}

// TestFinaliseHalfWayFailureLeavesTheChildHeld: a place that cannot be purged
// leaves the child not released, with its token, names the place, and a
// repeat converges.
func TestFinaliseHalfWayFailureLeavesTheChildHeld(t *testing.T) {
	rows := []struct {
		place string
		path  func(p Places) string
	}{
		{"kubeconfigs", func(p Places) string { return filepath.Join(p.Kubeconfigs[1], custID+"-b.yaml") }},
		{"peerTokens", func(p Places) string { return filepath.Join(p.Kubeconfigs[0], custID+".peer") }},
		{"otherFiles", func(p Places) string { return filepath.Join(p.Kubeconfigs[0], custID+".nodeip") }},
		{"otherFiles", func(p Places) string { return filepath.Join(p.Records, "."+custID+".json.42.tmp") }},
		{"cacheSnapshots", func(p Places) string { return filepath.Join(p.Snapshots, custID+"-HelmRelease.json") }},
		{"jobRecords", func(p Places) string { return filepath.Join(p.Jobs, custID) }},
		{"tofuWorkdir", func(p Places) string { return filepath.Join(p.Tofu, custID) }},
	}
	for _, row := range rows {
		f := custNew(t)
		failing := row.path(f.p)
		t.Run(row.place+"/"+filepath.Base(failing), func(t *testing.T) {
			f.c.remove = func(path string) error {
				if path == failing {
					return errors.New("input/output error")
				}
				return os.RemoveAll(path)
			}
			code, rep, raw := f.finalise(f.bearer(), custGood)
			released, status, hash := f.st.state()
			if code != http.StatusInternalServerError || rep.Error != "not-released" || !slices.Equal(rep.Failed, []string{row.place}) ||
				!slices.Contains(rep.Found, row.place) || !strings.Contains(rep.Detail, row.place) || rep.NothingHeld {
				t.Fatalf("a purge failing at %s: %d %s", row.place, code, raw)
			}
			if released != 0 || status == StatusReleased || hash != tokenHash(f.token) {
				t.Fatalf("the child is released or lost its token: %d %s", released, status)
			}
			if !strings.Contains(f.logs.String(), "custody: the release is not complete") {
				t.Errorf("no log line of the incomplete release")
			}
			f.c.remove = nil
			code, rep, raw = f.finalise(f.bearer(), custGood)
			if code != http.StatusOK || !rep.NothingHeld || len(f.left(custID)) != 0 {
				t.Fatalf("the repeat: %d %s", code, raw)
			}
			f.kept()
		})
	}
}

// TestFinaliseIncomplete: the tombstone not saved, a place not known, a
// directory that cannot be listed, a record on disk that cannot be read, a
// loop that does not end, a credential that stays, a remove that answers an
// error though the path is gone: the child is not released, and a repeat
// converges.
func TestFinaliseIncomplete(t *testing.T) {
	rows := []struct {
		name  string
		fault func(f *custFixture)
		heal  func(f *custFixture)
		check func(rep Report) bool
	}{
		{"the tombstone is not saved",
			func(f *custFixture) { f.st.releaseErr = errors.New("no space left on device") },
			func(f *custFixture) { f.st.releaseErr = nil },
			func(rep Report) bool { return slices.Equal(rep.Failed, []string{"deploymentRecord"}) }},
		{"a place is not known",
			func(f *custFixture) { f.st.places.Snapshots = "" },
			func(f *custFixture) { f.st.places.Snapshots = f.p.Snapshots },
			func(rep Report) bool { return slices.Contains(rep.NotKnown, "cacheSnapshots") }},
		{"a loop does not end",
			func(f *custFixture) { f.st.loopsStay = true },
			func(f *custFixture) { f.st.loopsStay = false },
			func(rep Report) bool { return slices.Contains(rep.Found, "standingLoops") }},
		{"a directory cannot be listed",
			func(f *custFixture) { f.st.places.Snapshots = f.file() },
			func(f *custFixture) { f.st.places.Snapshots = f.p.Snapshots },
			func(rep Report) bool {
				return slices.Equal(rep.Failed, []string{"cacheSnapshots"}) && slices.Contains(rep.NotKnown, "cacheSnapshots")
			}},
		{"the record on disk is not JSON",
			func(f *custFixture) { f.write(filepath.Join(f.p.Records, custID+".json"), "{") },
			func(f *custFixture) { f.saveDisk(f.st.rec) },
			func(rep Report) bool {
				return len(rep.Failed) == 0 && slices.Equal(rep.NotKnown, []string{"cloudCredential"})
			}},
		{"the credential stays in memory",
			func(f *custFixture) { f.st.credStays = true },
			func(f *custFixture) { f.st.credStays = false },
			func(rep Report) bool { return slices.Contains(rep.Found, "cloudCredential") }},
		{"a remove answers an error after removing",
			func(f *custFixture) {
				f.c.remove = func(path string) error {
					err := os.RemoveAll(path)
					if path == filepath.Join(f.p.Tofu, custID) {
						return errors.New("input/output error")
					}
					return err
				}
			},
			func(f *custFixture) { f.c.remove = nil },
			func(rep Report) bool {
				return slices.Equal(rep.Failed, []string{"tofuWorkdir"}) && !slices.Contains(rep.Found, "tofuWorkdir")
			}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := custNew(t)
			row.fault(f)
			code, rep, raw := f.finalise(f.bearer(), custGood)
			released, status, hash := f.st.state()
			if code != http.StatusInternalServerError || rep.Error != "not-released" || rep.NothingHeld || !row.check(rep) ||
				released != 0 || status == StatusReleased || hash == "" {
				t.Fatalf("%d %s, released %d", code, raw, released)
			}
			if _, err := os.Stat(filepath.Join(f.p.Records, custID+".json")); err != nil {
				t.Fatalf("the purge removed the record on disk of a child it did not release: %v", err)
			}
			row.heal(f)
			if code, rep, raw := f.finalise(f.bearer(), custGood); code != http.StatusOK || !rep.NothingHeld {
				t.Fatalf("the repeat: %d %s", code, raw)
			}
		})
	}
}

// TestFinaliseScansAfterTheTombstone: the answer of a release is the scan
// after the tombstone is saved; a hold that scan still finds is a 500 that
// names it, never a 200.
func TestFinaliseScansAfterTheTombstone(t *testing.T) {
	f := custNew(t)
	f.st.keepsFull = true
	code, rep, raw := f.finalise(f.bearer(), custGood)
	if code != http.StatusInternalServerError || rep.Error != "held-after-release" || rep.NothingHeld ||
		!slices.Contains(rep.Found, "deploymentRecord") || !strings.Contains(rep.Detail, "deploymentRecord") {
		t.Fatalf("a hold after the tombstone: %d %s", code, raw)
	}
	if !strings.Contains(f.logs.String(), "custody: the release is not complete") {
		t.Errorf("no log line of the incomplete release")
	}
	if strings.Contains(raw, f.token) || strings.Contains(f.logs.String(), f.token) {
		t.Errorf("the token is in the answer or a log line")
	}
}

// TestReleaseTokenNeverInALogOrAnAnswer: through refusals, failed and
// completed releases and a second use, the token and its hash appear in no
// log line and no answer.
func TestReleaseTokenNeverInALogOrAnAnswer(t *testing.T) {
	f := custNew(t)
	var answers []string
	call := func(auth, body string) {
		_, _, raw := f.finalise(auth, body)
		answers = append(answers, raw)
	}
	call(f.bearer(), custBody(custSerial, custLineage, false, true))
	call(f.bearer(), `{"stateSerial":`)
	call("Bearer "+f.token+"x", custGood)
	f.c.remove = func(string) error { return errors.New("permission denied") }
	call(f.bearer(), custGood)
	f.c.remove = nil
	f.st.releaseErr = errors.New("read-only file system")
	call(f.bearer(), custGood)
	f.st.releaseErr = nil
	call(f.bearer(), custGood)
	call(f.bearer(), custGood)
	_, _, raw := f.report()
	answers = append(answers, raw)
	logs := f.logs.String()
	if !strings.Contains(logs, "custody: the release is not complete") || !strings.Contains(logs, "custody: the child is released") {
		t.Fatalf("the logs do not hold the failed and the completed release: %s", logs)
	}
	for _, secret := range []string{f.token, tokenHash(f.token)} {
		if strings.Contains(logs, secret) {
			t.Errorf("a log line holds the token or its hash")
		}
		for _, a := range answers {
			if strings.Contains(a, secret) {
				t.Errorf("an answer holds the token or its hash: %s", a)
			}
		}
	}
}

func TestStateRefusal(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		if err := os.MkdirAll(filepath.Join(dir, custID), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, custID, "terraform.tfstate"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	state := fmt.Sprintf(`{"serial":%d,"lineage":%q}`, custSerial, custLineage)
	for _, row := range []struct {
		name, tofu, file string
		serial           int64
		lineage, want    string
	}{
		{"not configured", "", "", custSerial, custLineage, ""},
		{"no state", dir, "", custSerial, custLineage, ""},
		{"the same", dir, state, custSerial, custLineage, ""},
		{"the child's is newer", dir, state, custSerial + 1, custLineage, ""},
		{"the child's is older", dir, state, custSerial - 1, custLineage, "lower than the parent's 7"},
		{"another lineage", dir, state, custSerial, "00000000-0000-4000-8000-000000000000", "does not hold the state"},
		{"no serial", dir, `{"lineage":"` + custLineage + `"}`, 0, custLineage, ""},
		{"not JSON", dir, "{", custSerial, custLineage, "cannot be read"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if err := os.RemoveAll(filepath.Join(dir, custID)); err != nil {
				t.Fatal(err)
			}
			if row.file != "" {
				write(row.file)
			}
			got := stateRefusal(row.tofu, custID, row.serial, row.lineage)
			if (row.want == "") != (got == "") || !strings.Contains(got, row.want) {
				t.Errorf("%q, want %q", got, row.want)
			}
		})
	}
	if err := os.RemoveAll(filepath.Join(dir, custID)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, custID, "terraform.tfstate"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got := stateRefusal(dir, custID, custSerial, custLineage); !strings.Contains(got, "cannot be read") {
		t.Errorf("a state that is a directory: %q", got)
	}
}

func TestTombstoneKeepsOnlyTheTombstone(t *testing.T) {
	full := custFull(custID, tokenHash("t"))
	full.Request.OrgEmail = custOwner
	full.Request.Credentials = map[string]string{"hcloud_token": "planted-credential"}
	full.Request.ObjectStorageSecretKey = "planted-key"
	alone := false
	full.Request.CloudCredentialShared, full.Request.CloudCredentialFingerprint = &alone, map[string]string{"hetzner": "f1"}
	full.Request.ParentDomains = []provisioner.ParentDomain{
		{Name: "omani.works", Role: provisioner.ParentDomainRolePrimary},
		{Name: "omani.homes", Role: provisioner.ParentDomainRoleOrgPool},
	}
	full.Result.NameServers = []provisioner.NameServer{{Name: "ns1.c.omani.works.", Address: "192.0.2.53", Region: "a"}}
	full.KubeconfigBearerHash = "planted-bearer-hash"
	full.PDMReservationToken = "planted-reservation"
	full.Error = "planted-error"
	full.RetryCalls = []store.RetryCall{{Route: "POST /x", Target: "planted-target"}}

	tomb := Tombstone(full, custNow, 9, custLineage)
	raw := custJSON(t, tomb)
	for _, gone := range []string{"planted", "192.0.2.7", "releaseTokenHash", `"name":"omani.works"`} {
		if strings.Contains(raw, gone) {
			t.Errorf("the tombstone holds %q: %s", gone, raw)
		}
	}
	if tomb.Status != StatusReleased || tomb.ID != custID || tomb.OwnerEmail != custOwner || tomb.Request.SovereignFQDN != custFQDN ||
		tomb.Request.OrgName != "Acme" || tomb.Request.OrgEmail != custOwner || len(tomb.Request.ParentDomains) != 1 ||
		tomb.Result == nil || !tomb.Result.HandoverCompletedAt.Equal(custDone) || len(tomb.Result.NameServers) != 1 ||
		tomb.Request.CloudCredentialShared == nil || *tomb.Request.CloudCredentialShared || tomb.Request.CloudCredentialFingerprint["hetzner"] != "f1" ||
		tomb.AdoptedAt == nil || !tomb.AdoptedAt.Equal(custNow) || *tomb.Custody.StateSerial != 9 ||
		tomb.Custody.StateLineage != custLineage || tomb.Custody.CloudAccount != AccountOwnerHeld || !tomb.Custody.ReleasedAt.Equal(custNow) {
		t.Errorf("the tombstone: %s", raw)
	}
	if !IsTombstone(tomb) || IsTombstone(full) {
		t.Errorf("IsTombstone: tombstone %t, full %t", IsTombstone(tomb), IsTombstone(full))
	}
	if again := custJSON(t, Tombstone(tomb, custNow, 9, custLineage)); again != raw {
		t.Errorf("the tombstone of a tombstone is not itself: %s", again)
	}
	more := tomb
	more.Request.Credentials = map[string]string{"k": "v"}
	noTime := tomb
	noTime.Custody.ReleasedAt = nil
	if IsTombstone(more) || IsTombstone(noTime) {
		t.Errorf("a tombstone with more, or without its time, is a tombstone")
	}
	adopted := custNow.Add(-24 * time.Hour)
	full.AdoptedAt = &adopted
	full.Result = &provisioner.Result{LoadBalancerIP: "192.0.2.7"}
	if tomb := Tombstone(full, custNow, 9, custLineage); !tomb.AdoptedAt.Equal(adopted) || tomb.Result != nil {
		t.Errorf("the adoption time is kept and a result with nothing to keep is dropped: %s", custJSON(t, tomb))
	}
}

func TestCredentialHeld(t *testing.T) {
	old := provisioner.ProvidersDir
	t.Cleanup(func() { provisioner.ProvidersDir = old })
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	for _, row := range []struct {
		name string
		req  provisioner.Request
		want bool
	}{
		{"nothing", provisioner.Request{}, false},
		{"a secret credential", provisioner.Request{Provider: "hetzner", Credentials: map[string]string{"hcloud_token": "v"}}, true},
		{"the redaction marker", provisioner.Request{Provider: "hetzner", Credentials: map[string]string{"hcloud_token": provisioner.RedactedMarker}}, false},
		{"a blank value", provisioner.Request{Provider: "hetzner", Credentials: map[string]string{"hcloud_token": " "}}, false},
		{"a key the profile marks not secret", provisioner.Request{Provider: "hetzner", Credentials: map[string]string{"hcloud_project_id": "p"}}, false},
		{"a key of a provider with no profile", provisioner.Request{Provider: "no-such", Credentials: map[string]string{"hcloud_project_id": "p"}}, true},
		{"a secret credential of a further cloud", provisioner.Request{Provider: "hetzner", CredentialsByProvider: map[string]map[string]string{"aws": {"aws_secret_key": "v"}}}, true},
		{"a further cloud's credential redacted", provisioner.Request{Provider: "hetzner", CredentialsByProvider: map[string]map[string]string{"aws": {"aws_secret_key": provisioner.RedactedMarker}}}, false},
		{"an Object Storage access key", provisioner.Request{ObjectStorageAccessKey: "a"}, true},
		{"an Object Storage secret key", provisioner.Request{ObjectStorageSecretKey: "s"}, true},
		{"an Object Storage key redacted", provisioner.Request{ObjectStorageSecretKey: provisioner.RedactedMarker}, false},
		{"the kubeconfig bearer token", provisioner.Request{KubeconfigBearerToken: "b"}, true},
	} {
		if got := CredentialHeld(row.req); got != row.want {
			t.Errorf("%s: %t, want %t", row.name, got, row.want)
		}
	}
}

func TestRefuseReleased(t *testing.T) {
	for status, want := range map[string]bool{"": false, "ready": false, "failed": false, "wiped": false, StatusReleased: true} {
		w := httptest.NewRecorder()
		if got := RefuseReleased(w, status); got != want {
			t.Errorf("%q: %t", status, got)
		}
		if !want {
			if w.Body.Len() != 0 {
				t.Errorf("%q wrote %s", status, w.Body.String())
			}
			continue
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusConflict ||
			body["error"] != "released" || body["message"] != ReleasedMessage {
			t.Errorf("released: %d %s", w.Code, w.Body.String())
		}
	}
}

// TestCustodyCloudAccount: the account a child lives in is the parent's when
// its operator credentials filled the request, else the owner's.
func TestCustodyCloudAccount(t *testing.T) {
	if got := CloudAccount(true); got != AccountParentAdministered {
		t.Errorf("filled by the operator: %q", got)
	}
	if got := CloudAccount(false); got != AccountOwnerHeld {
		t.Errorf("not filled by the operator: %q", got)
	}
}

func TestCustodyReportRoute(t *testing.T) {
	f := custNew(t)
	f.st.rec.Custody.CloudAccount = ""
	for _, row := range []struct {
		name, id, email string
		want            int
	}{
		{"no session", custID, "", http.StatusOK},
		{"the owner", custID, strings.ToUpper(custOwner), http.StatusOK},
		{"another owner", custID, "other@omani.homes", http.StatusNotFound},
		{"an unknown id", custOther, "", http.StatusNotFound},
		{"an id that is no id", "-x", "", http.StatusNotFound},
	} {
		code, rep, raw := f.do(http.MethodGet, "/api/v1/deployments/"+row.id+"/custody", "", row.email, "")
		if code != row.want {
			t.Errorf("%s: %d %s", row.name, code, raw)
		}
		if code == http.StatusOK && (rep.CloudAccount != accountNotRecorded || rep.DeploymentID != custID ||
			rep.GeneratedAt != custNow.Format(time.RFC3339) || rep.State != CustodyHandedOver) {
			t.Errorf("%s: %s", row.name, raw)
		}
		if code == http.StatusNotFound && rep.Error != "unknown-deployment" {
			t.Errorf("%s: %s", row.name, raw)
		}
	}
	w := httptest.NewRecorder()
	r := chi.NewRouter()
	r.Get("/x/{id}", (&Custody{}).Report)
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x/"+custID, nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("no store: %d", w.Code)
	}
	// A record whose id is no deployment id is never read: the scan joins
	// the id into the paths of the places.
	f.st.mu.Lock()
	f.st.rec.ID = "-x"
	f.st.mu.Unlock()
	if code, _, raw := f.do(http.MethodGet, "/api/v1/deployments/-x/custody", "", "", ""); code != http.StatusNotFound {
		t.Errorf("a record whose id is no id: %d %s", code, raw)
	}
}

func TestReleaseTokenMintAndMatch(t *testing.T) {
	a, ha, err := MintReleaseToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := MintReleaseToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 64 || a == b || ha != tokenHash(a) || len(ha) != 64 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Errorf("tokens %d %t", len(a), a == b)
	}
	for _, row := range []struct {
		hash, token string
		want        bool
	}{{ha, a, true}, {ha, b, false}, {ha, ha, false}, {"", a, false}, {ha, "", false}, {"", "", false}, {tokenHash(""), "", false}} {
		if got := tokenMatches(row.hash, row.token); got != row.want {
			t.Errorf("tokenMatches(%.8s, %.8s) = %t", row.hash, row.token, got)
		}
	}
}

// TestRemoveKubeconfigs: every kubeconfig of the deployment, its side files and
// the files a cut-off write of them left go from every
// directory, and no file of another one.
func TestRemoveKubeconfigs(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	// The first-boot logs outlive the record, and so does a kind of file that
	// the function does not know.
	stay := []string{".d1-cloudinit.log.1.tmp", ".d2.yaml.1.tmp", "d1-cloudinit-node.yaml.log", "d1-cloudinit.log", "d1-report.json", "d1-region-b", "d10.yaml", "d2-d1.yaml"}
	slices.Sort(stay)
	for _, dir := range []string{a, b} {
		for _, n := range append([]string{"d1.yaml", "d1-region-b.yaml", "d1-region-b.yml", "d1.kubeconfig", "d1-region-b.peer", "d1-region-b.nodeip",
			".d1.yaml.1.tmp", ".d1-region-b.peer.22.tmp"}, stay...) {
			if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := RemoveKubeconfigs(" ", a); err == nil {
		t.Error("an empty id is accepted")
	}
	for range 2 { // the second time nothing is there, which is no error
		if err := RemoveKubeconfigs("d1", a, "", b, a, filepath.Join(a, "absent")); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{a, b} {
		var left []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			left = append(left, e.Name())
		}
		if !slices.Equal(left, stay) {
			t.Errorf("left: %v, want %v", left, stay)
		}
	}
	if err := os.MkdirAll(filepath.Join(a, "d1.yaml", "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveKubeconfigs("d1", a); err == nil {
		t.Error("a file that stays is not reported")
	}
}
