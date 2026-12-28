package recording

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Object is one stored version of a key.
type Object struct {
	Key, VersionID string
	Size           int64
}

// Store is the bucket of the recordings. A key is never rewritten in place:
// a second put of a key makes a new version, and every version stays locked
// until its retain-until instant.
type Store interface {
	// Put stores body under key with its metadata, locked in compliance mode
	// until retainUntil.
	Put(ctx context.Context, key string, body []byte, meta map[string]string, retainUntil time.Time) error
	// List gives, for each key under prefix, its oldest version that is not
	// a delete marker, sorted by key.
	List(ctx context.Context, prefix string) ([]Object, error)
	// Get reads one version and its metadata, the names in lower case.
	Get(ctx context.Context, key, versionID string) (io.ReadCloser, map[string]string, error)
}

// S3 is the bucket of the capability binding. Its files are mounted from
// OpenBao (never a Secret) and read at each call, so a rotated key is taken
// up without a restart: endpoint, region, bucket, path-style,
// access-key-id and secret-access-key.
type S3 struct {
	Dir       string
	Transport http.RoundTripper // nil: the default
}

func (s S3) open() (*minio.Client, string, error) {
	v, dir := map[string]string{}, os.DirFS(s.Dir)
	for _, k := range []string{"endpoint", "region", "bucket", "path-style", "access-key-id", "secret-access-key"} {
		b, err := fs.ReadFile(dir, k)
		if err != nil || strings.TrimSpace(string(b)) == "" {
			return nil, "", fmt.Errorf("the recording store's binding has no %s in %s: %v", k, s.Dir, err)
		}
		v[k] = strings.TrimSpace(string(b))
	}
	u, err := url.Parse(v["endpoint"])
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", fmt.Errorf("the recording store's endpoint %q is not an http or https address", v["endpoint"])
	}
	lookup := minio.BucketLookupDNS
	if v["path-style"] == "true" {
		lookup = minio.BucketLookupPath
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(v["access-key-id"], v["secret-access-key"], ""),
		Secure: u.Scheme == "https", Region: v["region"], BucketLookup: lookup, Transport: s.Transport})
	return c, v["bucket"], err
}

// Put sends the lock mode, the retain-until instant and Content-MD5, which
// a put with lock headers needs. The body goes as one plain payload, not in
// signed chunks: Content-MD5 is among the signed headers, so the signature
// still covers the bytes.
func (s S3) Put(ctx context.Context, key string, body []byte, meta map[string]string, retainUntil time.Time) error {
	c, bucket, err := s.open()
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{ContentType: "application/octet-stream",
		UserMetadata: meta, Mode: minio.Compliance, RetainUntilDate: retainUntil.UTC().Truncate(time.Second), SendContentMd5: true,
		DisableContentSha256: true})
	return err
}

// List reads every version under prefix. S3 lists a key's versions newest
// first, so of two with one instant the later listed is the older.
func (s S3) List(ctx context.Context, prefix string) ([]Object, error) {
	c, bucket, err := s.open()
	if err != nil {
		return nil, err
	}
	oldest, at := map[string]Object{}, map[string]time.Time{}
	for o := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if t, seen := at[o.Key]; o.IsDeleteMarker || seen && o.LastModified.After(t) {
			continue
		}
		at[o.Key], oldest[o.Key] = o.LastModified, Object{Key: o.Key, VersionID: o.VersionID, Size: o.Size}
	}
	out := make([]Object, 0, len(oldest))
	for _, o := range oldest {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// ListVersions lists every version under prefix, delete markers too, in the
// store's order. With Delete it serves the controller's Remover and the
// subcommands probe-locks and probe-lock-end.
func (s S3) ListVersions(ctx context.Context, prefix string) ([]Object, error) {
	c, bucket, err := s.open()
	if err != nil {
		return nil, err
	}
	var out []Object
	for o := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out = append(out, Object{Key: o.Key, VersionID: o.VersionID, Size: o.Size})
	}
	return out, nil
}

// Delete removes one version, which the store refuses while its lock holds.
func (s S3) Delete(ctx context.Context, key, versionID string) error {
	c, bucket, err := s.open()
	if err != nil {
		return err
	}
	return c.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{VersionID: versionID})
}

// Refused says that err is the store's own refusal of a call, as a lock's is,
// and not a store that failed or did not answer.
func Refused(err error) bool {
	return minio.ToErrorResponse(err).StatusCode == http.StatusForbidden
}

// Get reads the version; its body is streamed, never held whole.
func (s S3) Get(ctx context.Context, key, versionID string) (io.ReadCloser, map[string]string, error) {
	c, bucket, err := s.open()
	if err != nil {
		return nil, nil, err
	}
	o, err := c.GetObject(ctx, bucket, key, minio.GetObjectOptions{VersionID: versionID})
	if err != nil {
		return nil, nil, err
	}
	info, err := o.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, o.Close())
	}
	meta := map[string]string{}
	for k, v := range info.UserMetadata {
		meta[strings.ToLower(k)] = v
	}
	return o, meta, nil
}
