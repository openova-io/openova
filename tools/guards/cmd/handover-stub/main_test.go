package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const lineage = "0b6f6a39-5d1e-4c8e-9a51-6c3e2f1d0a77"

// seeded is a store with one deployment "dep1" in the given state; it returns the store, the
// release token and the owner session.
func seeded(t *testing.T, state string) (string, string, string) {
	t.Helper()
	store, out := t.TempDir(), t.TempDir()
	tokFile, sesFile := filepath.Join(out, "token"), filepath.Join(out, "session")
	seedState := state
	if state == stateReleased {
		seedState = stateHandedOver
	}
	if err := seed(store, "dep1", "alpha.example.test", seedState, 2, tokFile, sesFile); err != nil {
		t.Fatal(err)
	}
	if state == stateReleased {
		// A record that says released while every hold is still there: the state alone must refuse.
		dir := stub{store: store}.depDir("dep1")
		rec, err := readRecord(dir)
		if err != nil {
			t.Fatal(err)
		}
		rec.State = stateReleased
		if err := writeRecord(dir, rec); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	return store, read(tokFile), read(sesFile)
}

func call(t *testing.T, h http.Handler, method, path, body string, header map[string]string) (int, report) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var rep report
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	return rec.Code, rep
}

func bodyOf(serial string, lin string, boot, cloud string) string {
	return `{"stateSerial":` + serial + `,"stateLineage":"` + lin + `","bootstrapAccessRevoked":` + boot + `,"cloudCredentialRevoked":` + cloud + `}`
}

// allHeld is the report of a seeded deployment of two regions.
var allHeld = holds{TofuWorkdir: true, StateFile: true, VariablesFile: true, Kubeconfigs: 2, PeerTokens: 2,
	CloudCredential: true, ReleaseToken: true, StandingLoops: 1, DeploymentRecord: "full"}

var nothingHeld = holds{DeploymentRecord: "tombstone"}

// TestFinaliseEveryCombination: every combination of the token (the release token of the id,
// another value, none), the state of the child (held, handed over, released) and the body
// (valid, either flag false, a field missing). Only the release token on a handed-over child with
// a valid body releases it; every other cell answers its refusal and changes nothing.
func TestFinaliseEveryCombination(t *testing.T) {
	const table = `
good  held        valid       409
good  held        boot-false  409
good  held        cloud-false 409
good  held        missing     409
good  handed-over valid       200
good  handed-over boot-false  409
good  handed-over cloud-false 409
good  handed-over missing     400
good  released    valid       409
good  released    boot-false  409
good  released    cloud-false 409
good  released    missing     409
wrong held        valid       401
wrong held        boot-false  401
wrong held        cloud-false 401
wrong held        missing     401
wrong handed-over valid       401
wrong handed-over boot-false  401
wrong handed-over cloud-false 401
wrong handed-over missing     401
wrong released    valid       401
wrong released    boot-false  401
wrong released    cloud-false 401
wrong released    missing     401
none  held        valid       401
none  held        boot-false  401
none  held        cloud-false 401
none  held        missing     401
none  handed-over valid       401
none  handed-over boot-false  401
none  handed-over cloud-false 401
none  handed-over missing     401
none  released    valid       401
none  released    boot-false  401
none  released    cloud-false 401
none  released    missing     401`
	bodies := map[string]string{
		"valid":       bodyOf("7", lineage, "true", "true"),
		"boot-false":  bodyOf("7", lineage, "false", "true"),
		"cloud-false": bodyOf("7", lineage, "true", "false"),
		"missing":     `{"stateSerial":7,"bootstrapAccessRevoked":true,"cloudCredentialRevoked":true}`,
	}
	rows := 0
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		f := strings.Fields(line)
		token, state, body := f[0], f[1], f[2]
		want, _ := strconv.Atoi(f[3])
		rows++
		t.Run(strings.Join(f[:3], "/"), func(t *testing.T) {
			store, tok, _ := seeded(t, state)
			hdr := map[string]string{}
			switch token {
			case "good":
				hdr["Authorization"] = "Bearer " + tok
			case "wrong":
				hdr["Authorization"] = "Bearer " + strings.Repeat("ab", 32)
			}
			code, _ := call(t, handler(store, ""), http.MethodPost, "/api/v1/handover/finalise/dep1", bodies[body], hdr)
			if code != want {
				t.Fatalf("answered %d, want %d", code, want)
			}
			after, err := scan(stub{store: store}.depDir("dep1"))
			if err != nil {
				t.Fatal(err)
			}
			if want == http.StatusOK {
				if after.Holds != nothingHeld || after.State != stateReleased || after.ReleasedAt == "" {
					t.Fatalf("after a release the store holds %+v, state %s", after.Holds, after.State)
				}
			} else if after.Holds != allHeld || after.State != state {
				t.Fatalf("a refused call changed the store: %+v, state %s", after.Holds, after.State)
			}
		})
	}
	if rows != 3*3*4 {
		t.Fatalf("the table has %d rows, not every combination (36)", rows)
	}
}

// TestFinaliseRefusesUnknownIDAndUsedToken: an id the store does not hold is 401 whatever the
// token, and the release token is valid once.
func TestFinaliseRefusesUnknownIDAndUsedToken(t *testing.T) {
	store, tok, _ := seeded(t, stateHandedOver)
	h := handler(store, "")
	auth := map[string]string{"Authorization": "Bearer " + tok}
	valid := bodyOf("7", lineage, "true", "true")
	for _, id := range []string{"dep2", "dep1%2F..%2Fdep1", "dep1%2Ftofu"} {
		if code, _ := call(t, h, http.MethodPost, "/api/v1/handover/finalise/"+id, valid, auth); code != http.StatusUnauthorized {
			t.Fatalf("the id %s answered %d, want 401", id, code)
		}
	}
	if code, rep := call(t, h, http.MethodPost, "/api/v1/handover/finalise/dep1", valid, auth); code != http.StatusOK || rep.State != stateReleased {
		t.Fatalf("the first call answered %d (%s), want 200 released", code, rep.State)
	}
	if code, _ := call(t, h, http.MethodPost, "/api/v1/handover/finalise/dep1", valid, auth); code != http.StatusUnauthorized {
		t.Fatalf("a second call with the same token answered %d, want 401", code)
	}
	rec, err := readRecord(stub{store: store}.depDir("dep1"))
	if err != nil || rec.StateSerial == nil || *rec.StateSerial != 7 || rec.StateLineage != lineage || len(rec.Request) != 0 {
		t.Fatalf("the tombstone is %+v (%v), want serial 7, the lineage and no request", rec, err)
	}
}

// TestFinaliseBodyRefusals: each body that is not the contract is 400 and changes nothing.
func TestFinaliseBodyRefusals(t *testing.T) {
	for name, body := range map[string]string{
		"not json":        `stateSerial=7`,
		"negative serial": bodyOf("-1", lineage, "true", "true"),
		"serial a string": bodyOf(`"7"`, lineage, "true", "true"),
		"lineage no uuid": bodyOf("7", "lineage-1", "true", "true"),
		"flag a string":   bodyOf("7", lineage, `"true"`, "true"),
		"flag missing":    `{"stateSerial":7,"stateLineage":"` + lineage + `","bootstrapAccessRevoked":true}`,
		"unknown field":   strings.TrimSuffix(bodyOf("7", lineage, "true", "true"), "}") + `,"extra":1}`,
		"empty":           ``,
	} {
		t.Run(name, func(t *testing.T) {
			store, tok, _ := seeded(t, stateHandedOver)
			code, _ := call(t, handler(store, ""), http.MethodPost, "/api/v1/handover/finalise/dep1", body, map[string]string{"Authorization": "Bearer " + tok})
			if code != http.StatusBadRequest {
				t.Fatalf("answered %d, want 400", code)
			}
			if after, _ := scan(stub{store: store}.depDir("dep1")); after.Holds != allHeld {
				t.Fatalf("a refused body changed the store: %+v", after.Holds)
			}
		})
	}
}

// TestPurgeIncompleteIs500AndKeepsTheToken: a hold that the purge cannot remove answers 500 with
// the report showing it, keeps the release token and the state, and the call can be made again.
func TestPurgeIncompleteIs500AndKeepsTheToken(t *testing.T) {
	store, tok, _ := seeded(t, stateHandedOver)
	h := handler(store, "")
	auth := map[string]string{"Authorization": "Bearer " + tok}
	valid := bodyOf("7", lineage, "true", "true")
	removeAll = func(p string) error {
		if filepath.Base(p) == "loops" {
			return errors.New("busy")
		}
		return os.RemoveAll(p)
	}
	code, rep := call(t, h, http.MethodPost, "/api/v1/handover/finalise/dep1", valid, auth)
	removeAll = os.RemoveAll
	if code != http.StatusInternalServerError || rep.Holds.StandingLoops != 1 || !rep.Holds.ReleaseToken || rep.State != stateHandedOver {
		t.Fatalf("answered %d with %+v (%s), want 500 showing the loop, the token kept, handed-over", code, rep.Holds, rep.State)
	}
	if code, rep := call(t, h, http.MethodPost, "/api/v1/handover/finalise/dep1", valid, auth); code != http.StatusOK || rep.Holds != nothingHeld {
		t.Fatalf("the call made again answered %d with %+v, want 200 holding nothing", code, rep.Holds)
	}
}

// TestCustodyEveryCombination: the owner session (right, another value, none) by the id (known,
// unknown).
func TestCustodyEveryCombination(t *testing.T) {
	const table = `
good  known   200
good  unknown 404
wrong known   401
wrong unknown 401
none  known   401
none  unknown 401`
	rows := 0
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		f := strings.Fields(line)
		want, _ := strconv.Atoi(f[2])
		rows++
		t.Run(f[0]+"/"+f[1], func(t *testing.T) {
			store, _, ses := seeded(t, stateHandedOver)
			hdr := map[string]string{}
			switch f[0] {
			case "good":
				hdr["Cookie"] = sessionCookie + "=" + ses
			case "wrong":
				hdr["Cookie"] = sessionCookie + "=" + strings.Repeat("cd", 32)
			}
			id := "dep1"
			if f[1] == "unknown" {
				id = "dep2"
			}
			code, rep := call(t, handler(store, ""), http.MethodGet, "/api/v1/deployments/"+id+"/custody", "", hdr)
			if code != want {
				t.Fatalf("answered %d, want %d", code, want)
			}
			if want == http.StatusOK && (rep.Holds != allHeld || rep.State != stateHandedOver || rep.DeploymentID != "dep1" ||
				rep.SovereignFQDN != "alpha.example.test" || rep.CloudAccount != "parent-administered" || rep.HandoverCompletedAt == "" || rep.GeneratedAt == "") {
				t.Fatalf("the report is %+v", rep)
			}
		})
	}
	if rows != 3*2 {
		t.Fatalf("the table has %d rows, not every combination (6)", rows)
	}
}

// TestCustodyScansTheStores: the report follows the files, not a flag: a file removed by hand is
// no longer held.
func TestCustodyScansTheStores(t *testing.T) {
	store, _, ses := seeded(t, stateHandedOver)
	dir := stub{store: store}.depDir("dep1")
	for _, p := range []string{"tofu/terraform.tfstate", "kubeconfigs/region-1.yaml", "cloud-credential"} {
		if err := os.Remove(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	code, rep := call(t, handler(store, ""), http.MethodGet, "/api/v1/deployments/dep1/custody", "", map[string]string{"Cookie": sessionCookie + "=" + ses})
	want := allHeld
	want.StateFile, want.Kubeconfigs, want.CloudCredential = false, 1, false
	if code != http.StatusOK || rep.Holds != want {
		t.Fatalf("answered %d with %+v, want %+v", code, rep.Holds, want)
	}
}

// TestRoutesUnderTheBase: the routes are served under the base path only, each with its method.
func TestRoutesUnderTheBase(t *testing.T) {
	store, _, _ := seeded(t, stateHandedOver)
	h := handler(store, "/sovereign")
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/sovereign/api/v1/deployments/dep1/custody", http.StatusUnauthorized},
		{http.MethodPost, "/sovereign/api/v1/handover/finalise/dep1", http.StatusUnauthorized},
		{http.MethodGet, "/api/v1/deployments/dep1/custody", http.StatusNotFound},
		{http.MethodPost, "/sovereign/api/v1/deployments/dep1/custody", http.StatusMethodNotAllowed},
		{http.MethodGet, "/sovereign/api/v1/handover/finalise/dep1", http.StatusMethodNotAllowed},
	} {
		if code, _ := call(t, h, c.method, c.path, "", nil); code != c.want {
			t.Errorf("%s %s answered %d, want %d", c.method, c.path, code, c.want)
		}
	}
}

// TestSeedRefuses: seed writes only a new deployment of a valid id and state, and run refuses a
// wrong command line with exit code 2.
func TestSeedRefuses(t *testing.T) {
	store, out := t.TempDir(), t.TempDir()
	tf, sf := filepath.Join(out, "t"), filepath.Join(out, "s")
	for name, err := range map[string]error{
		"an id with a slash":    seed(store, "a/b", "f", stateHandedOver, 2, tf, sf),
		"a released seed":       seed(store, "a", "f", stateReleased, 2, tf, sf),
		"no region":             seed(store, "a", "f", stateHandedOver, 0, tf, sf),
		"no file for the token": seed(store, "a", "f", stateHandedOver, 2, "", sf),
	} {
		if err == nil {
			t.Errorf("%s was seeded", name)
		}
	}
	if err := seed(store, "a", "f", stateHeld, 1, tf, sf); err != nil {
		t.Fatal(err)
	}
	if err := seed(store, "a", "f", stateHeld, 1, tf, sf); err == nil {
		t.Error("a deployment of the store was seeded again")
	}
	for _, args := range [][]string{nil, {"serve"}, {"serve", "-store", store, "-cert", "c"}, {"seed", "-store", store, "x"}, {"other"}} {
		if got := run(args); got != 2 {
			t.Errorf("run %v exited %d, want 2", args, got)
		}
	}
}

// TestSignV4MatchesTheAWSExample: the signature of the example "GET Bucket (List Objects)" of the
// AWS Signature Version 4 documentation for S3.
func TestSignV4MatchesTheAWSExample(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	signV4(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization is\n%s\nwant\n%s", got, want)
	}
}

// TestS3ProbeFailsOnAStoreThatDoesNotRefuse: the probe passes only on a store that takes the
// signed requests and refuses the other two; a store that answers 200 to anything, or refuses
// anything, fails it, and the error names the answer.
func TestS3ProbeFailsOnAStoreThatDoesNotRefuse(t *testing.T) {
	check := func(r *http.Request) bool {
		got := r.Header.Get("Authorization")
		at, err := time.Parse("20060102T150405Z", r.Header.Get("x-amz-date"))
		if got == "" || err != nil {
			return false
		}
		again := httptest.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
		signV4(again, "parent", "s3cret", at)
		return again.Header.Get("Authorization") == got
	}
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"a store that checks the signature": {func(w http.ResponseWriter, r *http.Request) {
			if !check(r) {
				w.WriteHeader(http.StatusForbidden)
			}
		}, ""},
		"a store that takes anything": {func(http.ResponseWriter, *http.Request) {}, "list it signed with another secret: 200, want 403"},
		"a store that refuses anything": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
			"create the bucket signed with its key: 403, want 200"},
		"a store that takes a request not signed": {func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" && !check(r) {
				w.WriteHeader(http.StatusForbidden)
			}
		}, "list it not signed: 200, want 403"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(c.h)
			defer srv.Close()
			err := s3Probe(srv.Client(), srv.URL, "parent", "s3cret", "b")
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("the probe gave %v, want %q", err, c.want)
			}
		})
	}
}

// TestAPIProbeFailsOnAStubThatDoesNotRefuse: the probe passes on the stub holding the child, and
// fails, naming the answer, on an API that answers 200 to anything and on one that refuses
// anything.
func TestAPIProbeFailsOnAStubThatDoesNotRefuse(t *testing.T) {
	bare, btok, bses := seeded(t, stateHandedOver)
	for _, p := range []string{"tofu", "kubeconfigs", "peer-tokens", "cloud-credential", "loops"} {
		if err := os.RemoveAll(filepath.Join(stub{store: bare}.depDir("dep1"), p)); err != nil {
			t.Fatal(err)
		}
	}
	// A child that holds its workdir, its release token and its full record, and nothing else.
	part, ptok, pses := seeded(t, stateHandedOver)
	for _, p := range []string{"tofu/terraform.tfstate", "tofu/tofu.auto.tfvars.json", "kubeconfigs", "peer-tokens", "cloud-credential", "loops"} {
		if err := os.RemoveAll(filepath.Join(stub{store: part}.depDir("dep1"), p)); err != nil {
			t.Fatal(err)
		}
	}
	if rep, _ := scan(stub{store: part}.depDir("dep1")); rep.Holds != (holds{TofuWorkdir: true, ReleaseToken: true, DeploymentRecord: "full"}) {
		t.Fatalf("the child that holds only its workdir reports %+v", rep.Holds)
	}
	store, tok, ses := seeded(t, stateHandedOver)
	// The stub, except that it takes a finalise whose flag is false.
	real := handler(store, "/sovereign")
	takesFlagFalse := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), `"bootstrapAccessRevoked":false`) {
				reply(w, http.StatusOK, report{})
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(b)))
		}
		real.ServeHTTP(w, r)
	}
	anything := func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, report{DeploymentID: "dep1", State: stateHandedOver, Holds: allHeld})
	}
	for name, c := range map[string]struct {
		h    http.Handler
		want string
	}{
		"the stub":                                       {handler(store, "/sovereign"), ""},
		"an API that answers anything":                   {http.HandlerFunc(anything), "custody without the owner session: 200, want 401"},
		"an API that refuses anything":                   {http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { refuse(w, 401, "x", "") }), "custody of the child: 401, want 200"},
		"a stub that holds another child":                {handler(store, "/sovereign"), "custody of the child: 404"},
		"an API that takes a flag false":                 {http.HandlerFunc(takesFlagFalse), "finalise with a flag false: 200, want 409"},
		"a stub whose child holds nothing but its token": {handler(bare, "/sovereign"), "want the child dep1 handed over, holding everything"},
		"a stub whose child holds only its workdir":      {handler(part, "/sovereign"), "want the child dep1 handed over, holding everything"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(c.h)
			defer srv.Close()
			id := "dep1"
			if strings.HasPrefix(name, "a stub that holds another") {
				id = "dep9"
			}
			s, k := ses, tok
			switch {
			case strings.HasPrefix(name, "a stub whose child holds nothing"):
				s, k = bses, btok
			case strings.HasPrefix(name, "a stub whose child holds only"):
				s, k = pses, ptok
			}
			err := apiProbe(srv.Client(), srv.URL+"/sovereign", id, s, k)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("the probe gave %v, want %q", err, c.want)
			}
		})
	}
	if after, _ := scan(stub{store: store}.depDir("dep1")); after.Holds != allHeld || after.State != stateHandedOver {
		t.Fatalf("the probe changed the store: %+v, %s", after.Holds, after.State)
	}
}
