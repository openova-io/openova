package recording_test

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// bucket answers as S3 does and keeps the requests it was sent.
type bucket struct {
	got  []*http.Request
	body []string
	list string
	deny int // the status of a delete, 204 when it is 0
	miss int // the status of a read, 200 when it is 0
}

func (b *bucket) RoundTrip(r *http.Request) (*http.Response, error) {
	body := ""
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
	}
	b.got, b.body = append(b.got, r), append(b.body, body)
	res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(""))}
	switch {
	case r.Method == http.MethodPut:
		res.Header.Set("ETag", `"e"`)
	case r.Method == http.MethodDelete:
		res.StatusCode = max(b.deny, http.StatusNoContent)
	case r.URL.Query().Has("versions"):
		res.Header.Set("Content-Type", "application/xml")
		res.Body = io.NopCloser(strings.NewReader(b.list))
	case b.miss != 0:
		// The client asks with HEAD, whose answer has no body: the status is all it says.
		res.StatusCode = b.miss
		res.Header.Set("Content-Type", "application/xml")
	default:
		res.Header.Set("ETag", `"e"`)
		res.Header.Set("Content-Length", "5")
		res.Header.Set("Last-Modified", "Fri, 20 Nov 2026 14:00:00 GMT")
		res.Header.Set("X-Amz-Meta-Chain", c1Hex)
		res.Header.Set("X-Amz-Version-Id", r.URL.Query().Get("versionId"))
		res.Body = io.NopCloser(strings.NewReader("hello"))
	}
	return res, nil
}

func binding(t *testing.T, endpoint, pathStyle string) string {
	t.Helper()
	dir := t.TempDir()
	for k, v := range map[string]string{"endpoint": endpoint, "region": "us-east-1", "bucket": "guacamole-recordings-1f2e",
		"path-style": pathStyle, "access-key-id": "AKID", "secret-access-key": "SECRET\n", "type": "s3"} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestS3Put(t *testing.T) {
	b := &bucket{}
	st := recording.S3{Dir: binding(t, "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333", "true"), Transport: b}
	key := prefix + "typescript-0/00000001.chunk"
	if err := st.Put(ctx, key, []byte("hello "), map[string]string{"chain": c1Hex, "prev": seedHex}, retain.Add(999e6)); err != nil {
		t.Fatal(err)
	}
	if len(b.got) != 1 {
		t.Fatalf("%d requests", len(b.got))
	}
	r := b.got[0]
	for h, want := range map[string]string{
		"X-Amz-Object-Lock-Mode":              "COMPLIANCE",
		"X-Amz-Object-Lock-Retain-Until-Date": "2027-11-20T15:00:00Z",
		"Content-Md5":                         "+BSJN3e8wilf/wXwDlCNpg==", // MD5 of "hello ", base64
		"X-Amz-Meta-Chain":                    c1Hex,
		"X-Amz-Meta-Prev":                     seedHex,
		"X-Amz-Content-Sha256":                "UNSIGNED-PAYLOAD",
	} {
		if r.Header.Get(h) != want {
			t.Errorf("%s: %q, want %q", h, r.Header.Get(h), want)
		}
	}
	if r.Method != http.MethodPut || r.URL.Host != "seaweedfs-s3.seaweedfs.svc.cluster.local:8333" || r.URL.Scheme != "http" ||
		r.URL.Path != "/guacamole-recordings-1f2e/"+key || b.body[0] != "hello " || !strings.Contains(r.Header.Get("Authorization"), "Credential=AKID/") {
		t.Errorf("request %s %s, body %q, auth %q", r.Method, r.URL, b.body[0], r.Header.Get("Authorization"))
	}

	b = &bucket{}
	st = recording.S3{Dir: binding(t, "https://s3.example.org", "false"), Transport: b}
	if err := st.Put(ctx, key, []byte("x"), nil, retain); err != nil || b.got[0].URL.Host != "guacamole-recordings-1f2e.s3.example.org" ||
		b.got[0].URL.Scheme != "https" || b.got[0].URL.Path != "/"+key {
		t.Errorf("a bucket not path-style: %v %v", err, b.got)
	}
}

// Of each key, the oldest version that is not a delete marker; S3 lists the
// versions of a key newest first.
func TestS3List(t *testing.T) {
	b := &bucket{list: `<?xml version="1.0" encoding="UTF-8"?>
<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>guacamole-recordings-1f2e</Name><IsTruncated>false</IsTruncated>
<Version><Key>p/a</Key><VersionId>a2</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-20T14:00:02.000Z</LastModified><Size>3</Size></Version>
<Version><Key>p/a</Key><VersionId>a1</VersionId><IsLatest>false</IsLatest><LastModified>2026-11-20T14:00:01.000Z</LastModified><Size>5</Size></Version>
<DeleteMarker><Key>p/b</Key><VersionId>bd</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-20T14:00:03.000Z</LastModified></DeleteMarker>
<Version><Key>p/b</Key><VersionId>b1</VersionId><IsLatest>false</IsLatest><LastModified>2026-11-20T14:00:01.000Z</LastModified><Size>7</Size></Version>
<DeleteMarker><Key>p/c</Key><VersionId>cd</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-20T14:00:03.000Z</LastModified></DeleteMarker>
<Version><Key>p/d</Key><VersionId>d2</VersionId><IsLatest>true</IsLatest><LastModified>2026-11-20T14:00:01.000Z</LastModified><Size>1</Size></Version>
<Version><Key>p/d</Key><VersionId>d1</VersionId><IsLatest>false</IsLatest><LastModified>2026-11-20T14:00:01.000Z</LastModified><Size>2</Size></Version>
</ListVersionsResult>`}
	st := recording.S3{Dir: binding(t, "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333", "true"), Transport: b}
	got, err := st.List(ctx, "p/")
	want := []recording.Object{{Key: "p/a", VersionID: "a1", Size: 5}, {Key: "p/b", VersionID: "b1", Size: 7}, {Key: "p/d", VersionID: "d1", Size: 2}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("List: %v %+v", err, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("List[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if q := b.got[0].URL.Query(); q.Get("prefix") != "p/" || q.Has("delimiter") && q.Get("delimiter") != "" {
		t.Errorf("list query %v", q)
	}
	// ListVersions and Delete, of the subcommand probe-locks: every version, delete markers too; one version deleted.
	all, err := st.ListVersions(ctx, "p/")
	var ids []string
	for _, o := range all {
		ids = append(ids, o.Key+"@"+o.VersionID)
	}
	if err != nil || strings.Join(ids, " ") != "p/a@a2 p/a@a1 p/b@bd p/b@b1 p/c@cd p/d@d2 p/d@d1" {
		t.Errorf("ListVersions: %v %v", err, ids)
	}
	if err := st.Delete(ctx, "p/a", "a1"); err != nil || b.got[2].Method != http.MethodDelete || b.got[2].URL.Path != "/guacamole-recordings-1f2e/p/a" || b.got[2].URL.Query().Get("versionId") != "a1" {
		t.Errorf("Delete: %v %s %s", err, b.got[2].Method, b.got[2].URL)
	}
}

// TestRefused: a delete the store answers 403 is its refusal; a store that
// fails, a binding that is not there and an accepted delete are not.
func TestRefused(t *testing.T) {
	for status, want := range map[int]bool{http.StatusForbidden: true, http.StatusNotImplemented: false, 0: false} {
		st := recording.S3{Dir: binding(t, "http://s3.example:8333", "true"), Transport: &bucket{deny: status}}
		err := st.Delete(t.Context(), "p/a", "a1")
		if (err == nil) != (status == 0) || recording.Refused(err) != want {
			t.Errorf("a delete answered %d: %v, refused %v", status, err, recording.Refused(err))
		}
	}
	if err := (recording.S3{Dir: t.TempDir()}).Delete(t.Context(), "p/a", "a1"); err == nil || recording.Refused(err) {
		t.Errorf("no binding: %v", err)
	}
}

func TestS3Get(t *testing.T) {
	b := &bucket{}
	st := recording.S3{Dir: binding(t, "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333", "true"), Transport: b}
	body, meta, err := st.Get(ctx, "p/a", "a1")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(body)
	if err != nil || string(raw) != "hello" || meta["chain"] != c1Hex || body.Close() != nil {
		t.Errorf("Get: %q %v %v", raw, meta, err)
	}
	if r := b.got[0]; r.URL.Path != "/guacamole-recordings-1f2e/p/a" || r.URL.Query().Get("versionId") != "a1" {
		t.Errorf("get %s", r.URL)
	}
}

// TestS3GetOfNoObject: only the store's 404 for a key says that there is no
// object, on which the first chunk of a stream depends. A refusal, a store that
// fails and one that does not answer stay errors of their own.
func TestS3GetOfNoObject(t *testing.T) {
	for status, none := range map[int]bool{http.StatusNotFound: true, http.StatusForbidden: false,
		http.StatusMovedPermanently: false, http.StatusMethodNotAllowed: false, http.StatusServiceUnavailable: false} {
		b := &bucket{miss: status}
		st := recording.S3{Dir: binding(t, "http://s3.example:8333", "true"), Transport: b}
		body, _, err := st.Get(ctx, "p/a", "")
		if err == nil || body != nil || errors.Is(err, recording.ErrNoObject) != none {
			t.Errorf("a read answered %d: body %v, %v", status, body != nil, err)
		}
		if len(b.got) == 0 || b.got[0].Method != http.MethodHead || b.got[0].URL.Path != "/guacamole-recordings-1f2e/p/a" {
			t.Errorf("a read answered %d: %d requests, not a HEAD of the key first", status, len(b.got))
		}
	}
	st := recording.S3{Dir: binding(t, "http://s3.example:8333", "true"), Transport: silent{}}
	if _, _, err := st.Get(ctx, "p/a", ""); err == nil || errors.Is(err, recording.ErrNoObject) {
		t.Errorf("a store that does not answer: %v", err)
	}
}

// silent is a store that cannot be reached.
type silent struct{}

func (silent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

func TestS3Binding(t *testing.T) {
	dir := binding(t, "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333", "true")
	if err := os.Remove(filepath.Join(dir, "secret-access-key")); err != nil {
		t.Fatal(err)
	}
	if err := (recording.S3{Dir: dir}).Put(ctx, "k", nil, nil, retain); err == nil || !strings.Contains(err.Error(), "has no secret-access-key") {
		t.Errorf("no key: %v", err)
	}
	for _, endpoint := range []string{"seaweedfs-s3:8333", "ftp://seaweedfs-s3:8333", "http://"} {
		if _, err := (recording.S3{Dir: binding(t, endpoint, "true")}).List(ctx, "p/"); err == nil || !strings.Contains(err.Error(), "is not an http") {
			t.Errorf("endpoint %q: %v", endpoint, err)
		}
	}
}
