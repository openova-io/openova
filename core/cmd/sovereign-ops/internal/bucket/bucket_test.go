package bucket

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func etcd(n int) []byte {
	b := bytes.Repeat([]byte{7}, 512*n)
	s := sha256.Sum256(b)
	return append(b, s[:]...)
}

// archive packs files in the order of names and the sums of sums.
func archive(t *testing.T, files, sums map[string]string, names ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	w := tar.NewWriter(z)
	add := func(name, body string) {
		if err := w.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	list := ""
	for _, n := range names {
		add(n, files[n])
		body, ok := sums[n]
		if !ok {
			body = files[n]
		}
		s := sha256.Sum256([]byte(body))
		list += hex.EncodeToString(s[:]) + "  " + n + "\n"
	}
	add("SHA256SUMS", list)
	if w.Close() != nil || z.Close() != nil {
		t.Fatal("close")
	}
	return out.Bytes()
}

func TestWholeEtcd(t *testing.T) {
	good := etcd(3)
	if err := WholeEtcd(bytes.NewReader(good), int64(len(good))); err != nil {
		t.Fatal(err)
	}
	flipped := append([]byte(nil), good...)
	flipped[100] ^= 1
	for name, c := range map[string]struct {
		b    []byte
		size int64
	}{
		"a flipped byte":      {flipped, int64(len(good))},
		"cut":                 {good[:len(good)-600], int64(len(good))},
		"cut and listed so":   {good[:len(good)-600], int64(len(good) - 600)},
		"without a checksum":  {good[:512*3], 512 * 3},
		"empty":               {nil, 0},
		"longer than listed":  {append(append([]byte(nil), good...), 1), int64(len(good))},
		"cut in the checksum": {good[:len(good)-1], int64(len(good))},
	} {
		if err := WholeEtcd(bytes.NewReader(c.b), c.size); !errors.Is(err, ErrBroken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWholeStore(t *testing.T) {
	files := map[string]string{"meta.json": "{}", "state.bin": strings.Repeat("state", 999)}
	good := archive(t, files, nil, "meta.json", "state.bin")
	if err := WholeStore(bytes.NewReader(good)); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{
		"cut":             good[:len(good)-5],
		"empty":           nil,
		"another sum":     archive(t, files, map[string]string{"state.bin": "x"}, "meta.json", "state.bin"),
		"without a state": archive(t, files, nil, "meta.json"),
	} {
		if err := WholeStore(bytes.NewReader(b)); !errors.Is(err, ErrBroken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClientListsAndReads(t *testing.T) {
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/20261206/r1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.URL.Path == "/b/gone":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/b/away":
			http.Redirect(w, r, "/b/etcd/r1/a", http.StatusFound)
		case r.URL.Path != "/b":
			_, _ = fmt.Fprint(w, "body of "+r.URL.Path)
		case r.URL.Query().Get("continuation-token") == "":
			_, _ = fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>n/2</NextContinuationToken><Contents><Key>etcd/r1/a</Key><Size>5</Size><LastModified>2026-12-06T01:02:03.000Z</LastModified></Contents></ListBucketResult>`)
		default:
			_, _ = fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>etcd/r1/b</Key><Size>6</Size><LastModified>2026-12-06T01:02:04.000Z</LastModified></Contents></ListBucketResult>`)
		}
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, Region: "r1", Bucket: "b", AccessKey: "AK", SecretKey: "sk", HTTP: srv.Client(),
		Now: func() time.Time { return time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC) }}
	ctx := context.Background()
	got, err := c.List(ctx, "etcd/r1/")
	if err != nil || len(got) != 2 || got[1].Key != "etcd/r1/b" || got[1].Size != 6 || got[0].Modified.IsZero() {
		t.Fatalf("%v %v", got, err)
	}
	if want := "GET /b?continuation-token=n%2F2&list-type=2&prefix=etcd%2Fr1%2F"; seen[1] != want {
		t.Errorf("second page %q, want %q", seen[1], want)
	}
	body, err := c.Open(ctx, "etcd/r1/a")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(body)
	_ = body.Close()
	if string(b) != "body of /b/etcd/r1/a" {
		t.Errorf("body %q", b)
	}
	for _, key := range []string{"gone", "away"} {
		if _, err := c.Open(ctx, key); err == nil {
			t.Errorf("%s is read", key)
		}
	}
	c.Endpoint = strings.Replace(srv.URL, "https", "http", 1)
	if _, err := c.List(ctx, ""); err == nil {
		t.Error("a plain http endpoint is read with the key")
	}
}

func TestClientLooksAtAndDeletesOneObject(t *testing.T) {
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.URL.Path == "/b/refused":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/b/empty":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("x-amz-meta-k3s-cluster-id", "c1")
		}
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, Region: "r1", Bucket: "b", AccessKey: "AK", SecretKey: "sk", HTTP: srv.Client(), Now: time.Now}
	ctx := context.Background()
	if head, err := c.Header(ctx, "etcd/r1/a"); err != nil || head.Get("X-Amz-Meta-K3s-Cluster-Id") != "c1" {
		t.Errorf("%v, %v", head, err)
	}
	if err := c.Delete(ctx, "etcd/r1/a"); err != nil {
		t.Error(err)
	}
	if len(seen) != 2 || seen[0] != "HEAD /b/etcd/r1/a" || seen[1] != "DELETE /b/etcd/r1/a" {
		t.Errorf("calls %v", seen)
	}
	for _, key := range []string{"", "etcd/r1/", "/"} {
		if err := c.Delete(ctx, key); err == nil || len(seen) != 2 {
			t.Errorf("a delete of %q goes out: %v", key, seen)
		}
	}
	if _, err := c.Header(ctx, "refused"); err == nil {
		t.Error("a refused look is an answer")
	}
	if c.Delete(ctx, "refused") == nil {
		t.Error("a refused delete is one")
	}
	if _, err := c.Open(ctx, "empty"); err == nil {
		t.Error("an answer without a body is read")
	}
}

// TestSignature holds the signature to the published example of a listing.
func TestSignature(t *testing.T) {
	c := &Client{Region: "us-east-1", AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	if err != nil {
		t.Fatal(err)
	}
	Sign(req, "/", "max-keys=2&prefix=J", nil, c.AccessKey, c.SecretKey, c.Region, c.Now())
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7") {
		t.Error(got)
	}
}
