package main

import (
	"context"
	"crypto/x509"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// These tests need the S3 server of testdata/s3-server.sh; the workflow build-capability-probe.yaml
// starts it and sets PROBE_TEST_S3_DIR. Without it they fail: a skip would pass with nothing tested.
func s3Dir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("PROBE_TEST_S3_DIR")
	if dir == "" {
		t.Fatal("PROBE_TEST_S3_DIR is not set: run sh testdata/s3-server.sh start <dir> and set it to <dir>")
	}
	return dir
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// copyBinding copies the binding directory and applies the edits; an empty value is an empty file,
// which is how a producer writes a key of the contract that has no value.
func copyBinding(t *testing.T, from string, edits map[string]string) string {
	t.Helper()
	keys := map[string]string{}
	for _, k := range objectStorageV1Keys {
		keys[k.name] = readFile(t, filepath.Join(from, k.name))
	}
	for k, v := range edits {
		keys[k] = v
	}
	return writeBinding(t, keys)
}

// adminClient is the S3 client of the Admin identity.
func adminClient(t *testing.T, dir string) *minio.Client {
	t.Helper()
	return client(t, dir, "admin")
}

// client is the S3 client of the key in dir/<key>, trusted with the server's CA.
func client(t *testing.T, dir, key string) *minio.Client {
	t.Helper()
	binding := filepath.Join(dir, "binding")
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(readFile(t, filepath.Join(binding, "ca.crt")))) {
		t.Fatal("ca.crt of the test binding holds no certificate")
	}
	transport, err := minio.DefaultTransport(true)
	if err != nil {
		t.Fatal(err)
	}
	transport.TLSClientConfig.RootCAs = roots
	host := strings.TrimPrefix(readFile(t, filepath.Join(binding, "endpoint")), "https://")
	c, err := minio.New(host, &minio.Options{
		Creds: credentials.NewStaticV4(readFile(t, filepath.Join(dir, key, "access-key-id")),
			readFile(t, filepath.Join(dir, key, "secret-access-key")), ""),
		Secure: true, Region: "us-east-1", BucketLookup: minio.BucketLookupPath, Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func makeBucket(t *testing.T, c *minio.Client, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exists, err := c.BucketExists(ctx, name)
	if err != nil {
		t.Fatalf("bucket %s: %v", name, err)
	}
	if !exists {
		if err := c.MakeBucket(ctx, name, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
			t.Fatalf("make bucket %s: %v", name, err)
		}
	}
}

// leftovers counts every object and every version under the probe's prefix.
func leftovers(t *testing.T, c *minio.Client, bucket string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	n := 0
	for o := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: "capability-probe/", Recursive: true, WithVersions: true}) {
		if o.Err != nil {
			t.Fatalf("list %s: %v", bucket, o.Err)
		}
		n++
	}
	return n
}

var passLine = regexp.MustCompile(`^PROBE pass object-storage-v1 put, got and deleted object capability-probe/[0-9a-f]{16} in bucket (probe-bucket|probe-versioned) at https://localhost:[0-9]+ \(provider ci-seaweedfs\)\n$`)

func TestObjectStorageV1PassesAndLeavesNothing(t *testing.T) {
	dir := s3Dir(t)
	admin := adminClient(t, dir)
	makeBucket(t, admin, "probe-bucket")
	code, out := runProbe(t, "--probe", "object-storage-v1", "--binding-dir", filepath.Join(dir, "binding"))
	if code != 0 || !passLine.MatchString(out) || !strings.Contains(out, " in bucket probe-bucket ") {
		t.Fatalf("exit code %d and output %q, want 0 and a pass line for probe-bucket", code, out)
	}
	if n := leftovers(t, admin, "probe-bucket"); n != 0 {
		t.Errorf("probe-bucket holds %d objects of the probe after the run, want 0", n)
	}
}

func TestObjectStorageV1LeavesNoVersionInAVersionedBucket(t *testing.T) {
	dir := s3Dir(t)
	admin := adminClient(t, dir)
	makeBucket(t, admin, "probe-versioned")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := admin.EnableVersioning(ctx, "probe-versioned"); err != nil {
		t.Fatalf("enable versioning: %v", err)
	}
	cfg, err := admin.GetBucketVersioning(ctx, "probe-versioned")
	if err != nil || cfg.Status != "Enabled" {
		t.Fatalf("versioning of probe-versioned is %q (%v), want Enabled", cfg.Status, err)
	}
	binding := copyBinding(t, filepath.Join(dir, "binding"), map[string]string{"bucket": "probe-versioned"})
	code, out := runProbe(t, "--probe", "object-storage-v1", "--binding-dir", binding)
	if code != 0 || !passLine.MatchString(out) || !strings.Contains(out, " in bucket probe-versioned ") {
		t.Fatalf("exit code %d and output %q, want 0 and a pass line for probe-versioned", code, out)
	}
	if n := leftovers(t, admin, "probe-versioned"); n != 0 {
		t.Errorf("probe-versioned holds %d versions or delete markers of the probe after the run, want 0", n)
	}
}

// A key of a Context with an object lock writes an object with its retention, as the writer of the
// session recordings does, and the store holds the version until then.
func TestAScopedKeySetsTheRetentionOfItsObjects(t *testing.T) {
	dir := s3Dir(t)
	admin, scoped := adminClient(t, dir), client(t, dir, "binding")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const bucket = "probe-locked"
	exists, err := admin.BucketExists(ctx, bucket)
	if err != nil {
		t.Fatalf("bucket %s: %v", bucket, err)
	}
	if !exists {
		if err := admin.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1", ObjectLocking: true}); err != nil {
			t.Fatalf("make bucket %s with an object lock: %v", bucket, err)
		}
	}
	until := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	const body = "locked"
	put, err := scoped.PutObject(ctx, bucket, "locked-put", strings.NewReader(body), int64(len(body)), minio.PutObjectOptions{
		Mode: minio.Compliance, RetainUntilDate: until, SendContentMd5: true, DisableContentSha256: true})
	if err != nil {
		t.Fatalf("put an object with a retention: %v", err)
	}
	got, err := admin.StatObject(ctx, bucket, "locked-put", minio.StatObjectOptions{VersionID: put.VersionID})
	if err != nil {
		t.Fatalf("read the version back: %v", err)
	}
	mode, held := got.Metadata.Get("X-Amz-Object-Lock-Mode"), got.Metadata.Get("X-Amz-Object-Lock-Retain-Until-Date")
	if at, err := time.Parse(time.RFC3339, held); mode != "COMPLIANCE" || err != nil || !at.Equal(until) {
		t.Errorf("the version is held in mode %q until %q, want COMPLIANCE until %s", mode, held, until.Format(time.RFC3339))
	}
	if err := scoped.RemoveObject(ctx, bucket, "locked-put", minio.RemoveObjectOptions{VersionID: put.VersionID}); err == nil {
		t.Error("the version was deleted before its retention ended")
	}
}

func TestObjectStorageV1FailsOnARefusal(t *testing.T) {
	dir := s3Dir(t)
	admin := adminClient(t, dir)
	makeBucket(t, admin, "probe-bucket")
	makeBucket(t, admin, "probe-other")
	from := filepath.Join(dir, "binding")
	cases := []struct {
		name  string
		edits map[string]string
		want  string
	}{
		{"a wrong secret key", map[string]string{"secret-access-key": "0000000000wrong0000000000"}, " into bucket probe-bucket at https://localhost:"},
		{"a bucket the key is not scoped to", map[string]string{"bucket": "probe-other"}, " into bucket probe-other at https://localhost:"},
		{"an empty ca.crt for a private CA", map[string]string{"ca.crt": ""}, "certificate"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runProbe(t, "--probe", "object-storage-v1", "--binding-dir", copyBinding(t, from, c.edits))
			if code != 1 || !strings.HasPrefix(out, "PROBE fail object-storage-v1 put object capability-probe/") ||
				!strings.Contains(out, c.want) || strings.Count(out, "\n") != 1 {
				t.Errorf("exit code %d and output %q, want 1 and one fail line of the put that contains %q", code, out, c.want)
			}
		})
	}
	if n := leftovers(t, admin, "probe-other"); n != 0 {
		t.Errorf("probe-other holds %d objects after a refused put, want 0", n)
	}
}
