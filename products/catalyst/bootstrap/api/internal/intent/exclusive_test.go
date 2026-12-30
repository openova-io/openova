package intent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// patience is how long a test waits for what must come.
const patience = 20 * time.Second

// ordinary are the writes of Application files that ask for nothing: each is
// one commit. The files of "other", "gone" and "a-objects" stand.
func ordinary(t *testing.T, d Deps) map[string]func(ctx context.Context) error {
	t.Helper()
	none := func(*unstructured.Unstructured) error { return nil }
	more := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, int64(3), "spec", "parameters", "replicas")
	}
	created, adopted := app(t, "created"), app(t, "adopted")
	return map[string]func(ctx context.Context) error{
		"a create": func(ctx context.Context) error {
			_, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{created}, testUser, gitwrite.ViaAPI)
			return err
		},
		"an adoption": func(ctx context.Context) error {
			_, err := AdoptApplications(ctx, d, "acme", []*unstructured.Unstructured{adopted})
			return err
		},
		"an update": func(ctx context.Context) error {
			_, err := UpdateApplication(ctx, d, "acme", "other", "", more, testUser, gitwrite.ViaAPI)
			return err
		},
		"an update of an Application with a Context": func(ctx context.Context) error {
			_, err := UpdateApplication(ctx, d, "acme", "a-objects", "", none, testUser, gitwrite.ViaAPI)
			return err
		},
		"a delete": func(ctx context.Context) error {
			_, err := DeleteApplication(ctx, d, "acme", "gone", testUser, gitwrite.ViaAPI)
			return err
		},
	}
}

func newOrdinary(t *testing.T) (*flux, Deps) {
	t.Helper()
	f, _, d := newAppTest(t, nil)
	for _, obj := range []*unstructured.Unstructured{app(t, "other"), app(t, "gone"), holder(t, "a-objects", "objects", "e2")} {
		putFile(t, f, obj)
	}
	return f, d
}

// TestExclusiveKeepsEveryOtherCommitOut: while one request decides, no other
// commit of an Application file of the Organization lands, whichever write it
// is. Another Organization is not held. The request's own commits pass, and one
// that does not write the file it was given for leaves the others out.
func TestExclusiveKeepsEveryOtherCommitOut(t *testing.T) {
	f, d := newOrdinary(t)
	ctx, release := Exclusive(context.Background(), "acme", "site")
	defer release()
	ended := make(chan error, 8)
	writes := ordinary(t, d)
	for name, write := range writes {
		go func() {
			err := write(context.Background())
			if err != nil {
				err = errors.New(name + ": " + err.Error())
			}
			ended <- err
		}()
	}
	_, free := Exclusive(context.Background(), "globex", "site")
	free()
	alone := func(when string, commits int) {
		t.Helper()
		time.Sleep(200 * time.Millisecond)
		if n := len(f.Commits()); n != commits || len(ended) != 0 {
			t.Fatalf("%s: %d commits, %d of the others ended; want %d and none", when, n, len(ended), commits)
		}
	}
	alone("before its commit", 0)
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{app(t, "beside")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	alone("after a commit of another file", 1)
	if _, err := CreateApplications(ctx, d, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	for range writes {
		select {
		case err := <-ended:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(patience):
			t.Fatal("a write still waits after the commit")
		}
	}
	commits := f.Commits()
	if len(commits) != 2+len(writes) || !strings.HasPrefix(commits[1].Message, "Create Application site\n") {
		t.Errorf("%d commits, the second %q; want %d, the second that of site", len(commits), commits[1].Message, 2+len(writes))
	}
}

// TestNobodyWaitsForAnothersSync: the request that had the files alone still
// waits for Flux, which applies nothing here; whoever comes after its commit
// waits no longer than for that commit.
func TestNobodyWaitsForAnothersSync(t *testing.T) {
	f, d := newOrdinary(t)
	f.off = true
	first, end := context.WithCancel(context.Background())
	defer end()
	ctx, release := Exclusive(first, "acme", "site")
	defer release()
	slow, landed := d, make(chan struct{})
	slow.SyncWait = 10 * patience
	go func() {
		defer close(landed)
		if out, err := CreateApplications(ctx, slow, "acme", []*unstructured.Unstructured{app(t, "site")}, testUser, gitwrite.ViaAPI); err != nil || out.Applied {
			t.Errorf("the first create: %+v, %v; want it committed and not applied", out, err)
		}
	}()
	others := make(chan error, 8)
	d.SyncWait = time.Millisecond
	writes := ordinary(t, d)
	go func() {
		for _, write := range writes {
			others <- write(context.Background())
		}
		_, next := Exclusive(context.Background(), "acme", "next") // the next one that decides
		next()
		others <- nil
	}()
	for range len(writes) + 1 {
		select {
		case err := <-others:
			if err != nil {
				t.Error(err)
			}
		case <-landed:
			t.Fatal("the first create did not wait for Flux, so this proves nothing")
		case <-time.After(patience):
			t.Fatal("a write waits for the sync of another request")
		}
	}
	end()
	<-landed
	release() // a second end is none
	_, again := Exclusive(context.Background(), "acme", "site")
	again()
}

// TestNoCommitTakesTheLockTwice: a second share of a sync.RWMutex waits for a
// request that waits for the first one, so a commit that took it twice would
// stop the Organization's writes for good. Inside an Exclusive no write waits
// for itself, and beside a line of them each ends.
func TestNoCommitTakesTheLockTwice(t *testing.T) {
	ends := func(what string, do func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- do() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(patience):
			t.Fatalf("%s waits for itself", what)
		}
	}
	_, d := newOrdinary(t)
	for name, write := range ordinary(t, d) {
		ctx, release := Exclusive(context.Background(), "acme", "none-of-them")
		ends(name+" inside an Exclusive", func() error { return write(ctx) })
		release()
		ends(name+" after its end", func() error { return ignoreExisting(write(ctx)) })
	}

	_, d = newOrdinary(t)
	d.SyncWait = time.Millisecond
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_, release := Exclusive(context.Background(), "acme", "next")
				release()
			}
		}
	}()
	for name, write := range ordinary(t, d) {
		if name == "a create" || name == "an adoption" {
			continue // they commit as an update with a Context does, and only once
		}
		for range 40 {
			ends(name+" beside a line of them", func() error { return write(context.Background()) })
		}
	}
	close(stop)
	<-stopped
}

// ignoreExisting is err without that of a write done a second time.
func ignoreExisting(err error) error {
	if gitwrite.IsConflict(err) || errors.Is(err, ErrExists) {
		return nil
	}
	return err
}
