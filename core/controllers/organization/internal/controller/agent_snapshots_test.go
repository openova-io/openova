package controller

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const s3Marker = "marker"

// fakeSnapshotStore speaks the part of S3 the teardown uses: both object
// lists, the list of unfinished uploads and the two deletes.
type fakeSnapshotStore struct {
	mu        sync.Mutex
	versioned bool
	// objects maps a key to its versions, oldest first; s3Marker is a delete marker.
	objects map[string][]string
	uploads map[string]bool
	// deaf answers a delete of this key and keeps it.
	deaf string
	// code is the S3 error every request gets, when set.
	code string
	// wide makes every list answer with the whole bucket, whatever path was asked.
	wide bool
}

func newFakeSnapshotStore(t *testing.T) (*fakeSnapshotStore, string) {
	t.Helper()
	s := &fakeSnapshotStore{objects: map[string][]string{}, uploads: map[string]bool{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv.URL
}

// snapshotStoreKey is the access key bp-kagent mints beside the store.
func snapshotStoreKey() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "kagent-rustfs-credentials"},
		Data: map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("test-id"), "AWS_SECRET_ACCESS_KEY": []byte("test-only")}}
}

func (s *fakeSnapshotStore) put(keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		s.objects[k] = append(s.objects[k], "v1")
	}
}

func (s *fakeSnapshotStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for k := range s.objects {
		out = append(out, k)
	}
	for k := range s.uploads {
		out = append(out, "upload:"+k)
	}
	sort.Strings(out)
	return out
}

type s3Entry struct {
	Key       string
	VersionID string `xml:"VersionId,omitempty"`
	UploadID  string `xml:"UploadId,omitempty"`
}

type s3List struct {
	XMLName       xml.Name
	IsTruncated   bool
	Contents      []s3Entry
	Version       []s3Entry
	DeleteMarker  []s3Entry
	Upload        []s3Entry
	NextKeyMarker string `xml:",omitempty"`
}

func (s *fakeSnapshotStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.code != "" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<Error><Code>" + s.code + "</Code><Message>x</Message></Error>"))
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/ate-snapshots/")
	if !ok || !strings.Contains(r.Header.Get("Authorization"), "Credential=test-id/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	if r.Method == http.MethodDelete {
		s.remove(key, q.Get("versionId"), q.Has("uploadId"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet || key != "" {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	res := s3List{}
	switch {
	case q.Has("uploads"):
		res.XMLName.Local = "ListMultipartUploadsResult"
		for k := range s.uploads {
			if s.asked(k, q.Get("prefix")) {
				res.Upload = append(res.Upload, s3Entry{Key: k, UploadID: "u1"})
			}
		}
	case q.Has("versions"):
		res.XMLName.Local = "ListVersionsResult"
		for k, versions := range s.objects {
			for _, v := range versions {
				switch {
				case !s.asked(k, q.Get("prefix")):
				case v == s3Marker:
					res.DeleteMarker = append(res.DeleteMarker, s3Entry{Key: k, VersionID: v})
				default:
					res.Version = append(res.Version, s3Entry{Key: k, VersionID: v})
				}
			}
		}
	default:
		res.XMLName.Local = "ListBucketResult"
		for k, versions := range s.objects {
			if s.asked(k, q.Get("prefix")) && versions[len(versions)-1] != s3Marker {
				res.Contents = append(res.Contents, s3Entry{Key: k})
			}
		}
	}
	_ = xml.NewEncoder(w).Encode(res)
}

func (s *fakeSnapshotStore) asked(key, prefix string) bool {
	return s.wide || strings.HasPrefix(key, prefix)
}

func (s *fakeSnapshotStore) remove(key, version string, upload bool) {
	switch {
	case key == s.deaf:
	case upload:
		delete(s.uploads, key)
	case version == "" && s.versioned:
		s.objects[key] = append(s.objects[key], s3Marker)
	case version == "":
		delete(s.objects, key)
	default:
		var left []string
		for _, v := range s.objects[key] {
			if v != version {
				left = append(left, v)
			}
		}
		if s.objects[key] = left; len(left) == 0 {
			delete(s.objects, key)
		}
	}
}

// Every place a snapshot of acme can lie in, and the neighbours whose names
// begin alike.
var (
	acmeSnapshots = []string{
		"kagent/acme/atespaces/acme/actors/1/snapshots/a",
		"kagent/acme/atespaces/acme/tags/1",
		"kagent/atespaces/acme/actors/2/snapshots/b",
		"atespaces/acme/actors/3/snapshots/c",
	}
	otherSnapshots = []string{
		"atespaces/acme-two/actors/3/snapshots/c",
		"kagent/acme-two/atespaces/acme-two/actors/1/snapshots/a",
		"kagent/atespaces/acme-two/actors/2/snapshots/b",
	}
)

// TestTeardownClearsTheSnapshots: the removal of one Organization empties its
// paths and leaves every other Organization's snapshots.
func TestTeardownClearsTheSnapshots(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		ctx := context.Background()
		fx := newAgentSpaceFixture(t, orgNamespace("acme"))
		org := testOrg("acme", "uid-acme")
		if _, err := fx.w.Ensure(ctx, org); err != nil {
			t.Fatal(err)
		}
		fx.snapshots.versioned = versioned
		fx.snapshots.put(acmeSnapshots...)
		fx.snapshots.put(otherSnapshots...)
		fx.snapshots.uploads["kagent/acme/atespaces/acme/actors/9/snapshots/z"] = true
		otherUpload := "kagent/acme-two/atespaces/acme-two/actors/9/snapshots/z"
		fx.snapshots.uploads[otherUpload] = true
		if err := fx.teardown(ctx, org); err != nil {
			t.Fatalf("versioned=%v: Teardown: %v", versioned, err)
		}
		want := append(append([]string{}, otherSnapshots...), "upload:"+otherUpload)
		if got := fx.snapshots.keys(); !reflect.DeepEqual(got, want) {
			t.Errorf("versioned=%v: left in the store: %q, want %q", versioned, got, want)
		}
		if got := fx.configMap(t, AgentSpaceNamesConfigMap)["acme"]; got != AgentSpaceRetired {
			t.Errorf("versioned=%v: name record = %q, want %q", versioned, got, AgentSpaceRetired)
		}
	}
}

// TestTeardownNeverDeletesAForeignKey: a store that answers a list with keys of
// other Organizations stops the removal; not one object or upload of theirs is
// deleted on its word.
func TestTeardownNeverDeletesAForeignKey(t *testing.T) {
	upload := "kagent/acme-two/atespaces/acme-two/actors/9/snapshots/z"
	for name, put := range map[string]func(s *fakeSnapshotStore){
		"objects": func(s *fakeSnapshotStore) { s.put(otherSnapshots...) },
		"uploads": func(s *fakeSnapshotStore) { s.uploads[upload] = true },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fx := newAgentSpaceFixture(t, orgNamespace("acme"))
			org := testOrg("acme", "uid-acme")
			if _, err := fx.w.Ensure(ctx, org); err != nil {
				t.Fatal(err)
			}
			fx.snapshots.wide = true
			put(fx.snapshots)
			before := fx.snapshots.keys()
			if err := fx.teardown(ctx, org); err == nil || !strings.Contains(err.Error(), "not below the path") {
				t.Errorf("Teardown = %v, want an error that names the foreign key", err)
			}
			if got := fx.snapshots.keys(); !reflect.DeepEqual(got, before) {
				t.Errorf("left in the store: %q, want %q", got, before)
			}
			if got := fx.configMap(t, AgentSpaceNamesConfigMap)["acme"]; got != "uid-acme" {
				t.Errorf("name record = %q: retired although the store was not read empty", got)
			}
		})
	}
}

// TestTeardownHoldsWhileSnapshotsAreLeft: a store that keeps an object, refuses,
// or cannot be asked holds the removal; the next pass goes on from there.
func TestTeardownHoldsWhileSnapshotsAreLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(fx *agentSpaceFixture)
		want    string
	}{
		"an object that stays":    {func(fx *agentSpaceFixture) { fx.snapshots.deaf = acmeSnapshots[0] }, "1 objects are still stored"},
		"a store that refuses":    {func(fx *agentSpaceFixture) { fx.snapshots.code = "AccessDenied" }, "list the store"},
		"no address of the store": {func(fx *agentSpaceFixture) { fx.w.SnapshotStoreURL = "" }, AgentSnapshotStoreURLEnv},
		"no access key": {func(fx *agentSpaceFixture) {
			if err := fx.c.Delete(context.Background(), snapshotStoreKey()); err != nil {
				t.Fatal(err)
			}
		}, "read the access key"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fx := newAgentSpaceFixture(t, orgNamespace("acme"))
			org := testOrg("acme", "uid-acme")
			if _, err := fx.w.Ensure(ctx, org); err != nil {
				t.Fatal(err)
			}
			fx.snapshots.put(acmeSnapshots...)
			url := fx.w.SnapshotStoreURL
			tc.breakIt(fx)
			if err := fx.teardown(ctx, org); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Teardown = %v, want an error with %q", err, tc.want)
			}
			if got := fx.configMap(t, AgentSpaceNamesConfigMap)["acme"]; got != "uid-acme" {
				t.Errorf("name record = %q: retired although snapshots may be left", got)
			}

			fx.snapshots.deaf, fx.snapshots.code, fx.w.SnapshotStoreURL = "", "", url
			if name == "no access key" {
				if err := fx.c.Create(ctx, snapshotStoreKey()); err != nil {
					t.Fatal(err)
				}
			}
			if err := fx.teardown(ctx, org); err != nil {
				t.Fatalf("second Teardown: %v", err)
			}
			if got := fx.snapshots.keys(); len(got) != 0 {
				t.Errorf("left in the store: %q", got)
			}
		})
	}
}

// TestTeardownReadsTheStoreTwice: an upload that lands after the store was read
// empty is removed too, and the name is retired only after the store stayed
// empty for the whole settle time, also when a new writer goes on with it.
func TestTeardownReadsTheStoreTwice(t *testing.T) {
	ctx := context.Background()
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	org := testOrg("acme", "uid-acme")
	if _, err := fx.w.Ensure(ctx, org); err != nil {
		t.Fatal(err)
	}
	fx.snapshots.put(acmeSnapshots...)
	fx.snapshots.put(otherSnapshots...)
	pass := func(step string, want time.Duration, record string) {
		t.Helper()
		// Every pass is a new writer: a restarted controller has no memory.
		w := *fx.w
		got, err := w.Teardown(ctx, org)
		if err != nil || got != want {
			t.Fatalf("%s: Teardown = %v, %v; want a wait of %v", step, got, err, want)
		}
		if got := fx.configMap(t, AgentSpaceNamesConfigMap)["acme"]; got != record {
			t.Fatalf("%s: name record = %q, want %q", step, got, record)
		}
	}
	pass("first read", agentSnapshotSettle, "uid-acme")
	fx.snapshots.put(acmeSnapshots[0])
	fx.now = fx.now.Add(agentSnapshotSettle - time.Minute)
	pass("before the time is over", time.Minute, "uid-acme")
	fx.now = fx.now.Add(time.Minute)
	pass("an object landed", agentSnapshotSettle, "uid-acme")
	fx.snapshots.uploads[acmeSnapshots[3]] = true
	fx.now = fx.now.Add(agentSnapshotSettle)
	pass("an upload was begun", agentSnapshotSettle, "uid-acme")
	fx.now = fx.now.Add(agentSnapshotSettle)
	pass("empty twice", 0, AgentSpaceRetired)
	if got := fx.snapshots.keys(); !reflect.DeepEqual(got, otherSnapshots) {
		t.Errorf("left in the store: %q, want %q", got, otherSnapshots)
	}
	if marks := agentSnapshotMarks(t, fx); len(marks) != 0 {
		t.Errorf("annotations after the removal = %v", marks)
	}
}

// TestTeardownSecondReadFailsClosed: a second read that fails retires nothing
// and keeps the first read's time.
func TestTeardownSecondReadFailsClosed(t *testing.T) {
	ctx := context.Background()
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	org := testOrg("acme", "uid-acme")
	if _, err := fx.w.Ensure(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.w.Teardown(ctx, org); err != nil {
		t.Fatal(err)
	}
	fx.now = fx.now.Add(agentSnapshotSettle)
	fx.snapshots.code = "AccessDenied"
	if _, err := fx.w.Teardown(ctx, org); err == nil {
		t.Fatal("Teardown with a store that refuses the second read: no error")
	}
	if got := fx.configMap(t, AgentSpaceNamesConfigMap)["acme"]; got != "uid-acme" {
		t.Errorf("name record = %q: retired without the second read", got)
	}
	fx.snapshots.code = ""
	if wait, err := fx.w.Teardown(ctx, org); err != nil || wait != 0 {
		t.Errorf("Teardown once the store answers = %v, %v; want done", wait, err)
	}
}

// TestTeardownDoubtsABadMark: a time that cannot be read, or lies ahead, does
// not count as a wait.
func TestTeardownDoubtsABadMark(t *testing.T) {
	for _, value := range []string{"", "yesterday", "2999-01-01T00:00:00Z"} {
		ctx := context.Background()
		fx := newAgentSpaceFixture(t, orgNamespace("acme"))
		org := testOrg("acme", "uid-acme")
		if _, err := fx.w.Ensure(ctx, org); err != nil {
			t.Fatal(err)
		}
		names, err := fx.w.readNames(ctx)
		if err != nil {
			t.Fatal(err)
		}
		names.Annotations = map[string]string{agentSnapshotsEmptySince + "acme": value}
		if err := fx.c.Update(ctx, names); err != nil {
			t.Fatal(err)
		}
		if wait, err := fx.w.Teardown(ctx, org); err != nil || wait != agentSnapshotSettle {
			t.Errorf("mark %q: Teardown = %v, %v; want a wait of %v", value, wait, err, agentSnapshotSettle)
		}
		want := map[string]string{agentSnapshotsEmptySince + "acme": fx.now.Format(time.RFC3339)}
		if got := agentSnapshotMarks(t, fx); !reflect.DeepEqual(got, want) {
			t.Errorf("mark %q: annotations = %v, want %v", value, got, want)
		}
	}
}

func agentSnapshotMarks(t *testing.T, fx *agentSpaceFixture) map[string]string {
	t.Helper()
	names, err := fx.w.readNames(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return names.Annotations
}

// TestTeardownWithoutABucket: where the bucket was never made, nothing is stored.
func TestTeardownWithoutABucket(t *testing.T) {
	fx := newAgentSpaceFixture(t)
	fx.snapshots.code = "NoSuchBucket"
	if err := fx.w.clearSnapshots(context.Background(), "acme"); err != nil {
		t.Errorf("clearSnapshots = %v", err)
	}
}

// TestAgentSnapshotPrefixes: a path always ends with the whole name, and the
// name of the Substrate's own folder never covers another Organization.
func TestAgentSnapshotPrefixes(t *testing.T) {
	for slug, want := range map[string][]string{
		"acme":      {"kagent/atespaces/acme/", "atespaces/acme/", "kagent/acme/"},
		"atespaces": {"kagent/atespaces/atespaces/", "atespaces/atespaces/"},
	} {
		if got, err := agentSnapshotPrefixes(slug); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("agentSnapshotPrefixes(%q) = %q, %v; want %q", slug, got, err, want)
		}
	}
	for _, slug := range []string{"", "a/b", "..", "Acme"} {
		if got, err := agentSnapshotPrefixes(slug); err == nil {
			t.Errorf("agentSnapshotPrefixes(%q) = %q, want an error", slug, got)
		}
	}
}
