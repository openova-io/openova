package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// flightMarker is a fact's value no message may ever carry.
const flightMarker = "dep-7f3a9c-MARKER-never-printed"

type flightCall struct {
	t     *testing.T
	store string
	runID string          // the -run every verb but end is given, unless the call names one
	out   strings.Builder // every stdout and stderr byte of every call
}

func (c *flightCall) run(stdin string, args ...string) int {
	c.t.Helper()
	var out, errb bytes.Buffer
	verb, rest := args[0], args[1:]
	full := append([]string{verb, "-store", c.store}, rest...)
	if verb != "end" && !slices.Contains(rest, "-run") {
		full = append(full, "-run", c.runID)
	}
	code := runFlight(full, strings.NewReader(stdin), &out, &errb)
	c.out.Write(out.Bytes())
	c.out.Write(errb.Bytes())
	return code
}

// chmodOnPurpose gives a test file or folder a mode that the code under test must refuse (one
// others may enter or write), through an os.Root of its folder.
func chmodOnPurpose(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := r.Chmod(filepath.Base(path), mode); err != nil {
		t.Fatal(err)
	}
}

func newFlightCall(t *testing.T) *flightCall {
	return &flightCall{t: t, store: filepath.Join(t.TempDir(), "ownci-train", "flight"), runID: "20581-1766300000"}
}

// begun is a flight call whose store its run has begun.
func begun(t *testing.T) *flightCall {
	t.Helper()
	c := newFlightCall(t)
	if code := c.run("", "begin"); code != 0 {
		t.Fatalf("begin: exit %d: %s", code, c.out.String())
	}
	return c
}

func modeOf(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// listStore is every entry of the store with its bytes.
func listStore(t *testing.T, store string) map[string]string {
	t.Helper()
	ents, err := os.ReadDir(store)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(store, e.Name())))
		if err != nil {
			t.Fatal(err)
		}
		m[e.Name()] = string(b)
	}
	return m
}

func TestFlightStoreRoundTripAndEnd(t *testing.T) {
	c := begun(t)
	src := filepath.Join(t.TempDir(), "kubeconfig-a")
	if err := os.WriteFile(src, []byte("/dev/shm/ownci-train/a.kubeconfig "+flightMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 0 {
		t.Fatalf("put from stdin: exit %d: %s", code, c.out.String())
	}
	if code := c.run("", "put", "-name", "kubeconfig-a", "-from", src); code != 0 {
		t.Fatalf("put from a file: exit %d: %s", code, c.out.String())
	}
	if m := modeOf(t, c.store); m != 0o700 {
		t.Errorf("store mode %04o, want 0700", m)
	}
	for _, n := range []string{"deployment-id", "kubeconfig-a", runRecord} {
		if m := modeOf(t, filepath.Join(c.store, n)); m != 0o400 {
			t.Errorf("%s mode %04o, want 0400", n, m)
		}
	}
	if rec := listStore(t, c.store)[runRecord]; !strings.HasPrefix(rec, "run "+c.runID+"\nbegun 20") {
		t.Errorf("the run record is %q", rec)
	}
	// A second put of the same fact replaces it.
	if code := c.run(flightMarker+"-2", "put", "-name", "deployment-id", "-from", "-"); code != 0 {
		t.Fatalf("second put: exit %d: %s", code, c.out.String())
	}
	got := filepath.Join(t.TempDir(), "id")
	if code := c.run("", "get", "-name", "deployment-id", "-to", got); code != 0 {
		t.Fatalf("get: exit %d: %s", code, c.out.String())
	}
	if b, err := os.ReadFile(filepath.Clean(got)); err != nil || string(b) != flightMarker+"-2" {
		t.Fatalf("get wrote %q %v", b, err)
	}
	if m := modeOf(t, got); m != 0o600 {
		t.Errorf("get wrote mode %04o, want 0600", m)
	}
	if code := c.run("", "get", "-name", "kubeconfig-b", "-to", got); code != flightAbsent {
		t.Errorf("get of an absent fact: exit %d, want %d", code, flightAbsent)
	}
	if code := c.run("", "end"); code != 0 {
		t.Fatalf("end: exit %d: %s", code, c.out.String())
	}
	if _, err := os.Lstat(c.store); !os.IsNotExist(err) {
		t.Fatalf("the store is still there after end: %v", err)
	}
	if code := c.run("", "get", "-name", "deployment-id", "-to", got); code != flightAbsent {
		t.Errorf("get after end: exit %d, want %d", code, flightAbsent)
	}
	if code := c.run("", "end"); code != 0 {
		t.Errorf("end of no store: exit %d", code)
	}
	if strings.Contains(c.out.String(), "MARKER") {
		t.Fatalf("a fact's value is in the output: %q", c.out.String())
	}
	if !strings.Contains(c.out.String(), "removed the flight store "+c.store+" (3 files") {
		t.Errorf("end does not name what it removed: %q", c.out.String())
	}
}

// A store a dead run left is never reused and never removed by the next run: begin refuses it,
// names the store, the run that began it and the command that removes it, and leaves every byte;
// after end, begin works.
func TestFlightStoreStaleIsRefused(t *testing.T) {
	c := begun(t)
	if code := c.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 0 {
		t.Fatalf("put: exit %d: %s", code, c.out.String())
	}
	before := listStore(t, c.store)
	next := &flightCall{t: t, store: c.store, runID: "20590-1766400000"}
	for _, id := range []string{next.runID, c.runID} { // another run, and the same id again
		next.out.Reset()
		if code := next.run("", "begin", "-run", id); code != 2 {
			t.Fatalf("begin over a stale store (run %s): exit %d, want 2: %s", id, code, next.out.String())
		}
		msg := next.out.String()
		for _, want := range []string{
			"a flight store is already at " + c.store,
			"begun by run " + c.runID + " at 20",
			"never resumes or retries on its own",
			"remove it with: ownci flight end -store " + c.store,
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("the refusal lacks %q: %q", want, msg)
			}
		}
		if strings.Contains(msg, "MARKER") {
			t.Fatalf("a fact's value is in the refusal: %q", msg)
		}
		if after := listStore(t, c.store); !maps.Equal(before, after) {
			t.Fatalf("begin touched the stale store: %v, was %v", after, before)
		}
	}
	// The next run cannot keep a fact in it either.
	if code := next.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 2 {
		t.Errorf("put into another run's store: exit %d, want 2", code)
	}
	if !strings.Contains(next.out.String(), "was begun by run "+c.runID) {
		t.Errorf("put's refusal does not name the run: %q", next.out.String())
	}
	// A store whose record is gone is refused the same way.
	if err := os.Remove(filepath.Join(c.store, runRecord)); err != nil {
		t.Fatal(err)
	}
	next.out.Reset()
	if code := next.run("", "begin"); code != 2 || !strings.Contains(next.out.String(), "begun by a run it does not name") {
		t.Fatalf("begin over a store with no record: exit %d: %q", code, next.out.String())
	}
	if code := next.run("", "end"); code != 0 {
		t.Fatalf("end: exit %d: %s", code, next.out.String())
	}
	if code := next.run("", "begin"); code != 0 {
		t.Fatalf("begin after end: exit %d: %s", code, next.out.String())
	}
	if rec := listStore(t, c.store)[runRecord]; !strings.HasPrefix(rec, "run "+next.runID+"\n") {
		t.Errorf("the new store's record is %q", rec)
	}
}

// The gate takes facts only from the store of the flight it follows.
func TestFlightStoreGetChecksTheRun(t *testing.T) {
	c := begun(t)
	if code := c.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 0 {
		t.Fatalf("put: exit %d: %s", code, c.out.String())
	}
	got := filepath.Join(t.TempDir(), "id")
	gate := &flightCall{t: t, store: c.store, runID: "20590-1766400000"}
	if code := gate.run("", "get", "-name", "deployment-id", "-to", got); code != 2 {
		t.Fatalf("get from another run's store: exit %d, want 2", code)
	}
	if _, err := os.Lstat(got); !os.IsNotExist(err) {
		t.Fatalf("get wrote a fact of another run's store: %v", err)
	}
	want := "the flight store " + c.store + " was begun by run " + c.runID + " at 20"
	if msg := gate.out.String(); !strings.Contains(msg, want) || !strings.Contains(msg, "not by run "+gate.runID) || strings.Contains(msg, "MARKER") {
		t.Fatalf("the refusal: %q", msg)
	}
	gate.runID = c.runID
	if code := gate.run("", "get", "-name", "deployment-id", "-to", got); code != 0 {
		t.Fatalf("get with the flight's own id: exit %d: %s", code, gate.out.String())
	}
}

func TestFlightStoreRefusals(t *testing.T) {
	fresh := newFlightCall(t)
	if code := fresh.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 2 || !strings.Contains(fresh.out.String(), "there is no flight store at "+fresh.store) {
		t.Errorf("put with no begin: exit %d: %q", code, fresh.out.String())
	}
	if _, err := os.Lstat(fresh.store); !os.IsNotExist(err) {
		t.Errorf("put with no begin made the store: %v", err)
	}
	// begin needs the id of its run: no id, a path, a space or one too long makes no store.
	for _, id := range []string{"", "../x", "a b", strings.Repeat("9", maxRunID+1)} {
		fresh.out.Reset()
		if code := fresh.run("", "begin", "-run", id); code != 2 || !strings.Contains(fresh.out.String(), "is not a run id") {
			t.Errorf("begin -run %q: exit %d, want 2 and the run id refusal: %q", id, code, fresh.out.String())
		}
		if _, err := os.Lstat(fresh.store); !os.IsNotExist(err) {
			t.Errorf("begin -run %q made the store: %v", id, err)
		}
	}
	c := begun(t)
	if code := c.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 0 {
		t.Fatalf("put: exit %d: %s", code, c.out.String())
	}
	got0 := filepath.Join(t.TempDir(), "x")
	for _, args := range [][]string{
		{"put", "-name", "../escape", "-from", "-"},
		{"put", "-name", ".hidden", "-from", "-"},
		{"put", "-name", ".run", "-from", "-"},
		{"put", "-name", "a/b", "-from", "-"},
		{"put", "-name", "x"},
		{"get", "-name", "deployment-id"},
		{"get", "-name", "deployment-id", "-to", "-"},
		{"get", "-name", "../deployment-id", "-to", got0},
		{"get", "-name", ".run", "-to", got0},
		{"get", "-name", "deployment-id", "-to", got0, "-run", ""},
		{"get", "-name", "deployment-id", "-to", got0, "-run", "../x"},
		{"get", "-name", "deployment-id", "-to", got0, "-run", strings.Repeat("9", maxRunID+1)},
		{"begin", "-name", "deployment-id"},
		{"end", "-name", "deployment-id"},
		{"end", "-run", c.runID},
		{"show", "-name", "deployment-id"},
	} {
		if code := c.run(flightMarker, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code := c.run("", "put", "-name", "empty", "-from", "-"); code != 2 {
		t.Errorf("an empty fact: exit %d, want 2", code)
	}
	if _, err := os.Lstat(filepath.Join(c.store, "empty")); !os.IsNotExist(err) {
		t.Errorf("an empty fact was kept: %v", err)
	}
	if code := c.run(strings.Repeat("x", maxFact+1), "put", "-name", "big", "-from", "-"); code != 2 {
		t.Errorf("a fact over the bound: exit %d, want 2", code)
	}
	// A relative store is refused.
	rel := &flightCall{t: t, store: "ownci-train/flight", runID: c.runID}
	if code := rel.run("", "begin"); code != 2 || !strings.Contains(rel.out.String(), "is not an absolute path") {
		t.Errorf("a relative store: exit %d: %q", code, rel.out.String())
	}
	// Something that is not a fact in the store: end removes nothing.
	if err := os.Mkdir(filepath.Join(c.store, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code := c.run("", "end"); code != 2 {
		t.Errorf("end with a folder in the store: exit %d, want 2", code)
	}
	if _, err := os.Stat(filepath.Join(c.store, "deployment-id")); err != nil {
		t.Errorf("end removed a fact although it refused: %v", err)
	}
	if err := os.Remove(filepath.Join(c.store, "sub")); err != nil {
		t.Fatal(err)
	}
	// A store others can enter, or whose folder others can write, is refused for every verb.
	got := filepath.Join(t.TempDir(), "id")
	for _, bad := range []struct {
		path string
		mode os.FileMode
		why  string
	}{
		{c.store, 0o750, "is not a folder that only uid"},
		{filepath.Dir(c.store), 0o777, "the folder of the store, is not a folder of uid"},
	} {
		chmodOnPurpose(t, bad.path, bad.mode)
		c.out.Reset()
		for _, args := range [][]string{
			{"put", "-name", "kubeconfig-a", "-from", "-"},
			{"get", "-name", "deployment-id", "-to", got},
			{"end"},
		} {
			if code := c.run(flightMarker, args...); code != 2 {
				t.Errorf("%v with %s mode %v: exit %d, want 2", args, bad.path, bad.mode, code)
			}
		}
		if _, err := os.Lstat(got); !os.IsNotExist(err) {
			t.Errorf("get wrote from a refused store: %v", err)
		}
		if !strings.Contains(c.out.String(), bad.why) {
			t.Errorf("the refusal does not say why (%s): %q", bad.why, c.out.String())
		}
		if strings.Contains(c.out.String(), "MARKER") {
			t.Fatalf("a fact's value is in the output: %q", c.out.String())
		}
		chmodOnPurpose(t, bad.path, 0o700)
	}
	// begin under a folder others can write is refused, and makes nothing.
	other := &flightCall{t: t, store: filepath.Join(filepath.Dir(c.store), "flight-2"), runID: c.runID}
	chmodOnPurpose(t, filepath.Dir(c.store), 0o777)
	if code := other.run("", "begin"); code != 2 || !strings.Contains(other.out.String(), "the folder of the store") {
		t.Errorf("begin under a 0777 folder: exit %d: %q", code, other.out.String())
	}
	chmodOnPurpose(t, filepath.Dir(c.store), 0o700)
	if _, err := os.Lstat(other.store); !os.IsNotExist(err) {
		t.Errorf("a refused begin made the store: %v", err)
	}
}

// A store that is a symbolic link is refused, even to a folder of the right mode.
func TestFlightStoreRefusesALink(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(d, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "flight")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c := &flightCall{t: t, store: link, runID: "20581-1766300000"}
	if code := c.run("", "begin"); code != 2 {
		t.Fatalf("begin over a link: exit %d, want 2", code)
	}
	if code := c.run(flightMarker, "put", "-name", "deployment-id", "-from", "-"); code != 2 {
		t.Fatalf("put through a link: exit %d, want 2", code)
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Fatalf("begin or put wrote through a link: %v", ents)
	}
}

// The logins of a flight nobody judged are shredded when they are older than loginLife, wherever they
// lie; the store and its other facts, a file nobody named and a link stay. A younger file stays.
func TestExpireShredsTheLoginsNobodyEnded(t *testing.T) {
	c := begun(t)
	for _, f := range []string{"kubeconfig-a", "kubeconfig-b", "partial_record"} {
		if code := c.run(flightMarker, "put", "-name", f, "-from", "-"); code != 0 {
			t.Fatal(c.out.String())
		}
	}
	dir := filepath.Dir(c.store)
	logins := []string{"mothership-key", "parent-kubeconfig", "owner-mailbox", "run/key/a.yaml", "part-two/mailbox", "part-two/old/r-1.kubeconfig", "standing-run/a.yaml"}
	stay := []string{"note", "standing/kubeconfig-a", "flight/partial_record", "flight/.run"}
	outside := filepath.Join(t.TempDir(), "outside")
	writeFile(t, outside, "x")
	for _, f := range append([]string{"note", "standing/kubeconfig-a"}, logins...) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, f), flightMarker)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "part-two", "link")); err != nil {
		t.Fatal(err)
	}
	// A copy that kept an old time is not old: the age counts from the day the file came here.
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "owner-mailbox"), old, old); err != nil {
		t.Fatal(err)
	}
	logins = append(logins, "flight/kubeconfig-a", "flight/kubeconfig-b")
	there := func(f string) bool { _, err := os.Lstat(filepath.Join(dir, f)); return err == nil }
	var out, errb bytes.Buffer
	refuse := func(code int, format string, a ...any) int { errb.WriteString(format); return code }
	for _, at := range []time.Duration{0, loginLife - time.Minute} {
		if code := flightExpire(c.store, time.Now().Add(at), &out, refuse); code != 0 || out.Len()+errb.Len() != 0 {
			t.Errorf("%v later: exit %d, %q%q; want silence", at, code, out.String(), errb.String())
		}
	}
	for _, f := range append(logins, stay...) {
		if !there(f) {
			t.Errorf("%s is gone before its time", f)
		}
	}
	if code := flightExpire(c.store, time.Now().Add(loginLife+time.Minute), &out, refuse); code != 0 || errb.Len() != 0 {
		t.Errorf("exit %d, %q", code, errb.String())
	}
	for _, f := range logins {
		if there(f) {
			t.Errorf("%s stays", f)
		}
	}
	for _, f := range append(stay, "part-two/link") {
		if !there(f) {
			t.Errorf("%s is gone", f)
		}
	}
	b, err := os.ReadFile(outside) // #nosec G304 -- the test's own file
	if err != nil || string(b) != "x" {
		t.Errorf("the file a link names was touched: %q, %v", b, err)
	}
	if s := out.String(); strings.Count(s, "nobody ended it for 72 hours") != 8 || strings.Contains(s, flightMarker) {
		t.Errorf("it says %q", s)
	}
	// Through the command, as run-workflow.sh calls it; and a machine that never had a flight.
	c.runID = ""
	for _, store := range []string{c.store, filepath.Join(dir, "none", "flight")} {
		out.Reset()
		if code := runFlight([]string{"expire", "-store", store}, nil, &out, &errb); code != 0 || out.Len()+errb.Len() != 0 {
			t.Errorf("expire of %s: exit %d, %q%q", store, code, out.String(), errb.String())
		}
	}
	chmodOnPurpose(t, dir, 0o777)
	if code := runFlight([]string{"expire", "-store", c.store}, nil, &out, &errb); code != 2 {
		t.Errorf("a folder others can write: exit %d, want 2", code)
	}
}

// The machine ends old logins before it reads any file of a run.
func TestEveryWorkflowEndsOldLoginsFirst(t *testing.T) {
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	first, plan := strings.Index(string(b), "\nownci flight expire ||"), strings.Index(string(b), "\nplan=\"$(ownci secrets ")
	if first < 0 || plan < first {
		t.Errorf("run-workflow.sh runs ownci flight expire at %d and plans its secrets at %d", first, plan)
	}
}

// No workflow may start for days: the machine's own timer ends old logins too, whatever becomes of the poll.
func TestEveryPollEndsOldLoginsFirst(t *testing.T) {
	b, err := os.ReadFile("../poll.sh")
	if err != nil {
		t.Fatal(err)
	}
	const line = "\n[ \"$DRY\" = 1 ] || ownci flight expire || log "
	first, lock, api := strings.Index(string(b), line), strings.Index(string(b), "\nflock -n 9 "), strings.Index(string(b), "\napi() ")
	if first < 0 || lock < first || api < first {
		t.Errorf("poll.sh runs ownci flight expire at %d, takes its lock at %d and knows the API at %d", first, lock, api)
	}
}
