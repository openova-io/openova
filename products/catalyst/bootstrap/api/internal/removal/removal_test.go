package removal

import (
	"bufio"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func open(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// Two stores on one directory are two programs on one volume.
func TestLock_IsHeldByOneAndNamesWhatRuns(t *testing.T) {
	dir := t.TempDir()
	one, two := open(t, dir), open(t, dir)
	since := time.Date(2026, 12, 31, 8, 30, 0, 0, time.UTC)
	if err := one.Save(store.Record{ID: "a1", Status: "failed", Removal: &store.Removal{By: ByCleanUp, Since: since}}); err != nil {
		t.Fatal(err)
	}
	release, err := Lock(one, "a1")
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []*store.Store{one, two} {
		if _, err := Lock(st, "a1"); !errors.Is(err, ErrRuns) || !strings.Contains(err.Error(), "the clean-up is removing") || !strings.Contains(err.Error(), "2026-12-31 08:30") {
			t.Errorf("a second removal: %v, want ErrRuns with who removes and since when", err)
		}
	}
	other, err := Lock(two, "a2")
	if err != nil {
		t.Fatalf("the removal of another record is held up: %v", err)
	}
	other()
	release()
	again, err := Lock(two, "a1")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	again()
	if left, _ := filepath.Glob(filepath.Join(dir, ".*.removal")); len(left) != 0 {
		t.Errorf("lock files left: %v", left)
	}
}

// Nobody can tell whether a removal runs: that is not a lock.
func TestLock_FailsWhenItCannotBeAsked(t *testing.T) {
	st := open(t, filepath.Join(t.TempDir(), "gone"))
	if err := os.RemoveAll(st.Dir()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a1", "", "..", "x/y"} {
		if release, err := Lock(st, id); err == nil || errors.Is(err, ErrRuns) || release != nil {
			t.Errorf("id %q: %v, want an error that is not ErrRuns", id, err)
		}
	}
}

// The file is removed at each release: a lock on a removed file is nobody's.
func TestLock_NeverHeldTwiceWhileTheFileComesAndGoes(t *testing.T) {
	dir := t.TempDir()
	var holders, took atomic.Int32
	var all sync.WaitGroup
	for range 8 {
		st := open(t, dir)
		all.Go(func() {
			for took.Load() < 3000 {
				release, err := Lock(st, "a1")
				if err != nil {
					if !errors.Is(err, ErrRuns) {
						t.Error(err)
						return
					}
					continue
				}
				if n := holders.Add(1); n != 1 {
					t.Errorf("%d hold the lock", n)
				}
				took.Add(1)
				time.Sleep(50 * time.Microsecond) // long enough to meet a second holder
				holders.Add(-1)
				release()
			}
		})
	}
	all.Wait()
}

const holderEnv = "REMOVAL_TEST_HOLDS_IN"

// TestHoldInAnotherProcess is the other program of the test below, not a test.
func TestHoldInAnotherProcess(t *testing.T) {
	dir := os.Getenv(holderEnv)
	if dir == "" {
		t.Skip("runs only as the second process of TestLock_EndsWithItsProcess")
	}
	if _, err := Lock(open(t, dir), "a1"); err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdout.WriteString("holds\n")
	time.Sleep(time.Minute)
}

// A program that is killed in the middle of a removal holds up nobody after it.
func TestLock_EndsWithItsProcess(t *testing.T) {
	dir := t.TempDir()
	st := open(t, dir)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHoldInAnotherProcess$") //nolint:gosec // this test program itself
	cmd.Env = append(os.Environ(), holderEnv+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err == nil && line == "holds\n" {
		_, err = Lock(st, "a1")
	} else {
		t.Errorf("the second process said %q (%v)", line, err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !errors.Is(err, ErrRuns) {
		t.Errorf("while the other process runs: %v, want ErrRuns", err)
	}
	release, err := Lock(st, "a1")
	if err != nil {
		t.Fatalf("after the other process ended: %v", err)
	}
	release()
}

func TestOver(t *testing.T) {
	st := open(t, t.TempDir())
	if err := Over(st, "a1", "failed"); err != nil {
		t.Errorf("no record on disk: %v", err)
	}
	for _, c := range []struct {
		disk, known string
		over        bool
	}{
		{"wiped", "failed", true}, {store.StatusReleased, "ready", true}, {"wiped", "wiped", false}, {"failed", "ready", false}, {"wiping", "failed", false},
	} {
		id := c.disk + "-" + c.known
		if err := st.Save(store.Record{ID: id, Status: c.disk}); err != nil {
			t.Fatal(err)
		}
		if err := Over(st, id, c.known); errors.Is(err, ErrOver) != c.over {
			t.Errorf("on disk %s, known as %s: %v", c.disk, c.known, err)
		}
	}
}

// Another process had a wipe of the deployment since this one read its record.
func TestOver_ACopyFromBeforeAWipe(t *testing.T) {
	dir := t.TempDir()
	one, two := open(t, dir), open(t, dir)
	if err := one.Save(store.Record{ID: "a1", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Again("a1"); err != nil {
		t.Fatal(err)
	}
	if err := one.Save(store.Record{ID: "a1", Status: "failed", Error: "of the other"}); err != nil {
		t.Fatal(err)
	}
	if err := Over(two, "a1", "failed"); err != nil {
		t.Errorf("no wipe was ordered: %v", err)
	}
	if err := one.Save(store.Record{ID: "a1", Status: "failed", WipeOrder: &store.WipeOrder{}}); err != nil {
		t.Fatal(err)
	}
	if err := Over(one, "a1", "failed"); err != nil {
		t.Errorf("the process that had the wipe: %v", err)
	}
	if err := Over(two, "a1", "failed"); !errors.Is(err, ErrMoved) {
		t.Errorf("a copy from before the wipe: %v, want ErrMoved", err)
	}
	if _, err := two.Again("a1"); err != nil {
		t.Fatal(err)
	}
	if err := Over(two, "a1", "failed"); err != nil {
		t.Errorf("after the record was read again: %v", err)
	}
}

// Wait returns when the holder gave the lock back; Elsewhere tells its own lock
// from that of another process.
func TestWait_AndElsewhere(t *testing.T) {
	dir := t.TempDir()
	one, two := open(t, dir), open(t, dir)
	if Elsewhere(one, "a1") || Elsewhere(nil, "a1") {
		t.Error("nobody removes it")
	}
	release, err := Lock(one, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if Elsewhere(one, "a1") || !Elsewhere(two, "a1") {
		t.Errorf("held by one: Elsewhere says %v to it and %v to the other", Elsewhere(one, "a1"), Elsewhere(two, "a1"))
	}
	var given atomic.Bool
	took := make(chan error, 1)
	go func() {
		again, err := Wait(two, "a1")
		if err == nil && !given.Load() {
			err = errors.New("it did not wait")
		}
		if err == nil {
			again()
		}
		took <- err
	}()
	time.Sleep(50 * time.Millisecond)
	given.Store(true)
	release()
	select {
	case err := <-took:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("it still waits")
	}
	if Elsewhere(two, "a1") {
		t.Error("nobody removes it any more")
	}
}

// A look at the lock (each save of a record asks for one) is no removal: it never
// makes a removal wait or refuses it, and this process never takes a lock of its
// own for another's.
func TestElsewhere_IsOnlyALook(t *testing.T) {
	dir, id := t.TempDir(), "looked-at"
	one, two := open(t, dir), open(t, dir)
	stop := make(chan struct{})
	var looks sync.WaitGroup
	for range 4 {
		looks.Add(1)
		go func() {
			defer looks.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				Elsewhere(two, id)
				if Elsewhere(one, id) {
					t.Error("a removal of this process is taken for another's")
					return
				}
			}
		}()
	}
	for range 5000 {
		release, err := Lock(one, id)
		if err != nil {
			t.Errorf("a look keeps a removal out: %v", err)
			break
		}
		release()
	}
	close(stop)
	looks.Wait()
}

// A look of another process holds the file shared for a moment: a removal waits it out and is not refused.
func TestLock_WaitsOutALookOfAnotherProcess(t *testing.T) {
	dir, id := t.TempDir(), "looked-at"
	look, err := os.Create(filepath.Clean(filepath.Join(dir, "."+id+".removal")))
	if err != nil {
		t.Fatal(err)
	}
	if err := flock(look, syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(50*time.Millisecond, func() { _ = look.Close() })
	release, err := Lock(open(t, dir), id)
	if err != nil {
		t.Fatalf("a look keeps a removal out: %v", err)
	}
	release()
}

func TestRefuse_SaysWhy(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
		text string
	}{
		{ErrRuns, http.StatusConflict, "already in progress"},
		{ErrOver, http.StatusConflict, "nothing was destroyed"},
		{ErrMoved, http.StatusConflict, "nothing was destroyed"},
		{errors.New("disk full"), http.StatusInternalServerError, "nothing was destroyed"},
	} {
		w := httptest.NewRecorder()
		if !Refuse(w, c.err) || w.Code != c.code || !strings.Contains(w.Body.String(), c.text) {
			t.Errorf("%v: %d %s", c.err, w.Code, w.Body)
		}
	}
	if Refuse(httptest.NewRecorder(), nil) {
		t.Error("refused without a reason")
	}
}

func TestOwn(t *testing.T) {
	const name = "t20.omani.works"
	fqdn := func(v string) provisioner.Request { return provisioner.Request{SovereignFQDN: v} }
	for _, c := range []struct {
		name string
		env  map[string]string
		id   string
		req  provisioner.Request
		own  bool
	}{
		{"its id", map[string]string{"CATALYST_SELF_DEPLOYMENT_ID": "0a1b"}, "0a1b", fqdn("other.example.com"), true},
		{"its id in other letters", map[string]string{"CATALYST_SELF_DEPLOYMENT_ID": "0a1b"}, "0A1B", provisioner.Request{}, true},
		{"a region of it", map[string]string{"CATALYST_SELF_DEPLOYMENT_ID": "0a1b"}, "0a1b-region-b", provisioner.Request{}, true},
		{"its alias", map[string]string{"SOVEREIGN_FQDN": name}, "sovereign-" + name, provisioner.Request{}, true},
		{"its name as the id", map[string]string{"SOVEREIGN_FQDN": name}, name, provisioner.Request{}, true},
		{"its name", map[string]string{"SOVEREIGN_FQDN": name}, "ffff", fqdn(name), true},
		{"its name from the second variable", map[string]string{"CATALYST_OTECH_FQDN": name}, "ffff", fqdn(name), true},
		{"its name in other letters, with the last dot", map[string]string{"SOVEREIGN_FQDN": " T20.Omani.Works. "}, "ffff", fqdn("t20.OMANI.works"), true},
		{"its name in two parts", map[string]string{"SOVEREIGN_FQDN": name}, "ffff", provisioner.Request{SovereignSubdomain: "T20", SovereignPoolDomain: "omani.works"}, true},
		{"the first parent, by its public address", map[string]string{"CATALYST_API_PUBLIC_URL": "https://Console." + name + ":443/sovereign"}, "ffff", fqdn(name), true},

		{"another installation", map[string]string{"SOVEREIGN_FQDN": name, "CATALYST_SELF_DEPLOYMENT_ID": "0a1b"}, "ffff", fqdn("t21.omani.works"), false},
		{"an id that only begins alike", map[string]string{"CATALYST_SELF_DEPLOYMENT_ID": "0a1b"}, "0a1b2c", provisioner.Request{}, false},
		{"a child under the parent's name", map[string]string{"CATALYST_API_PUBLIC_URL": "https://console." + name + "/sovereign"}, "ffff", fqdn("child." + name), false},
		{"the parent of a named installation", map[string]string{"SOVEREIGN_FQDN": "t21.omani.works", "CATALYST_API_PUBLIC_URL": "https://console." + name}, "ffff", fqdn(name), false},
		{"a record without a name", map[string]string{}, "ffff", provisioner.Request{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"SOVEREIGN_FQDN", "CATALYST_OTECH_FQDN", "CATALYST_API_PUBLIC_URL", "CATALYST_SELF_DEPLOYMENT_ID"} {
				t.Setenv(k, c.env[k])
			}
			w := httptest.NewRecorder()
			if got := OwnInstallation().RefuseOwn(w, c.id, c.req); got != c.own || (got && w.Code != http.StatusUnprocessableEntity) {
				t.Errorf("refused %v with %d, want %v", got, w.Code, c.own)
			}
		})
	}
}
