package ingest

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSignKnownAnswer signs the example "GET Object" of the Amazon S3 documentation of
// Signature Version 4 and expects its published signature.
func TestSignKnownAnswer(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	req.Header.Set("x-amz-content-sha256", emptySHA256)
	sign(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// fakeS3 is a path-style bucket that keeps objects in memory and records the access key of
// each call.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	keys    []string
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cred, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="), "/")
	s.keys = append(s.keys, cred)
	key, ok := strings.CutPrefix(r.URL.Path, "/originals/")
	if !ok || r.Header.Get("x-amz-date") == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.objects[key], _ = io.ReadAll(r.Body)
	case http.MethodGet:
		b, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	case http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	}
}

// binding writes the files of an object-storage binding for the server srv into a folder.
func binding(t *testing.T, srv *httptest.Server, more map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	ca := ""
	if c := srv.Certificate(); c != nil {
		ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	files := map[string]string{"endpoint": srv.URL, "region": "us-east-1", "bucket": "originals", "path-style": "true",
		"access-key-id": "AK1", "secret-access-key": "SK1", "ca.crt": ca}
	for k, v := range more {
		files[k] = v
	}
	for k, v := range files {
		if v == "-" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBucketRoundTrip(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewTLSServer(s3)
	defer srv.Close()
	dir := binding(t, srv, nil)
	b, err := OpenBucket(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "00000000-0000-4000-8000-000000000001/" + strings.Repeat("ab", 32)
	if err := b.Put(ctx, key, strings.NewReader("hello"), 5, strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
	// A rotated key is used by the next call.
	if err := os.WriteFile(filepath.Join(dir, "access-key-id"), []byte("AK2"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, n, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "hello" || n != 5 {
		t.Fatalf("Get = %q, %d", got, n)
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("a second delete: %v", err)
	}
	if _, _, err := b.Get(ctx, key); !errors.Is(err, ErrNoObject) {
		t.Fatalf("Get after Delete: %v", err)
	}
	if want := []string{"AK1", "AK2", "AK2", "AK2", "AK2"}; strings.Join(s3.keys, " ") != strings.Join(want, " ") {
		t.Fatalf("access keys %v, want %v", s3.keys, want)
	}
	if err := b.Put(ctx, "../etc/passwd", bytes.NewReader(nil), 0, emptySHA256); err == nil {
		t.Fatal("a key this package does not make was sent")
	}
}

func TestOpenBucketRefuses(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	for what, more := range map[string]map[string]string{
		"an http endpoint":                                  {"endpoint": strings.Replace(srv.URL, "https:", "http:", 1)},
		"http outside the cluster":                          {"endpoint": "http://s3.example.com"},
		"http to a name that only holds .svc.cluster.local": {"endpoint": "http://s3.svc.cluster.local.example.com:8333"},
		"http to a name that only holds .svc":               {"endpoint": "http://s3.svc.example.com"},
		"an ftp endpoint":                                   {"endpoint": "ftp://s3.seaweedfs.svc:8333"},
		"an endpoint of no host":                            {"endpoint": "https://"},
		"an endpoint with a user":                           {"endpoint": "https://u:p@" + strings.TrimPrefix(srv.URL, "https://")},
		"an endpoint with a fragment":                       {"endpoint": srv.URL + "#x"},
		"an endpoint with a query":                          {"endpoint": srv.URL + "?x=1"},
		"an endpoint with path":                             {"endpoint": srv.URL + "/bucket"},
		"no region":                                         {"region": "-"},
		"a bucket of upper case":                            {"bucket": "Originals"},
		"path-style yes":                                    {"path-style": "yes"},
		"a ca.crt of no PEM":                                {"ca.crt": "not a certificate"},
	} {
		if _, err := OpenBucket(binding(t, srv, more)); err == nil {
			t.Errorf("%s: OpenBucket passed", what)
		}
	}
	// An empty ca.crt is how a provider writes the absent optional key: the system roots are used.
	if _, err := OpenBucket(binding(t, srv, map[string]string{"ca.crt": ""})); err != nil {
		t.Errorf("an empty ca.crt: %v", err)
	}
	b, err := OpenBucket(binding(t, srv, map[string]string{"path-style": "false", "secret-access-key": "-"}))
	if err != nil || b.base != "https://originals."+strings.TrimPrefix(srv.URL, "https://") {
		t.Fatalf("a virtual-hosted bucket: %+v, %v", b, err)
	}
	if _, _, err := b.Get(context.Background(), "00000000-0000-4000-8000-000000000001/"+strings.Repeat("ab", 32)); err == nil ||
		!strings.Contains(err.Error(), "secret-access-key") {
		t.Fatalf("a call without the secret key file: %v", err)
	}
}

// TestOpenBucketClusterHTTP: the contract allows plain http to a service name of the cluster,
// which is what the object-bucket provider writes; the request goes out over http to that name.
func TestOpenBucketClusterHTTP(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	for _, c := range []struct{ endpoint, pathStyle, base string }{
		{"http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333", "true", "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333/originals"},
		{"http://seaweedfs-s3.seaweedfs.svc:8333/", "true", "http://seaweedfs-s3.seaweedfs.svc:8333/originals"},
		{"http://seaweedfs-s3.seaweedfs.svc:8333", "false", "http://originals.seaweedfs-s3.seaweedfs.svc:8333"},
		{"https://s3.example.com", "true", "https://s3.example.com/originals"},
	} {
		b, err := OpenBucket(binding(t, srv, map[string]string{"endpoint": c.endpoint, "path-style": c.pathStyle}))
		if err != nil || b.base != c.base {
			t.Errorf("%s path-style %s: %+v, %v; want base %s", c.endpoint, c.pathStyle, b, err, c.base)
		}
	}
	b, err := OpenBucket(binding(t, srv, map[string]string{"endpoint": "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333"}))
	if err != nil {
		t.Fatal(err)
	}
	// The service name does not resolve here: every connection goes to the test server instead.
	var hosts []string
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		hosts = append(hosts, addr)
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	b.http = &http.Client{Transport: tr}
	key := "00000000-0000-4000-8000-000000000002/" + strings.Repeat("cd", 32)
	if err := b.Put(context.Background(), key, strings.NewReader("plain"), 5, strings.Repeat("cd", 32)); err != nil {
		t.Fatal(err)
	}
	rc, _, err := b.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "plain" || len(hosts) == 0 || hosts[0] != "seaweedfs-s3.seaweedfs.svc.cluster.local:8333" {
		t.Fatalf("Get = %q over %v", got, hosts)
	}
}
