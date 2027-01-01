// Package bucket reads a region's object storage and proves that a backup in it
// is whole. A Reader lists and reads only. The one call that changes something
// is Client.Delete, which takes the exact key of one object; the clean-up of the
// etcd snapshots (package etcdsnapshotkey) is its one caller.
//
// Two backups are known, each with a checksum its own writer put into it:
//
//	etcd snapshot of k3s    a bbolt file followed by the SHA-256 of all bytes
//	                        before it (32 bytes), as etcdctl and etcdutl check it
//	secret store snapshot   a gzip'd tar of the raft snapshot with a file
//	                        SHA256SUMS that names each other file
package bucket

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// Object is one entry of a listing.
type Object struct {
	Key      string
	Size     int64
	Modified time.Time
}

// Reader lists and reads the objects of one bucket.
type Reader interface {
	List(ctx context.Context, prefix string) ([]Object, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Client is a Reader of an S3 bucket, addressed by path.
type Client struct {
	Endpoint, Region, Bucket string
	AccessKey, SecretKey     string
	HTTP                     *http.Client
	Now                      func() time.Time
}

// maxList is the longest page of a listing that is read.
const maxList = 8 << 20

// List returns every object below prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.send(ctx, http.MethodGet, "", q)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", prefix, err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxList+1))
		_ = resp.Body.Close()
		if err != nil {
			return nil, ops.Transient(fmt.Errorf("list %s: %w", prefix, err))
		}
		var page struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []struct {
				Key          string
				Size         int64
				LastModified time.Time
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		if len(raw) > maxList || xml.Unmarshal(raw, &page) != nil {
			return nil, fmt.Errorf("list %s: the answer is not a listing", prefix)
		}
		for _, o := range page.Contents {
			out = append(out, Object{Key: o.Key, Size: o.Size, Modified: o.LastModified})
		}
		if !page.IsTruncated {
			return out, nil
		}
		if page.NextContinuationToken == "" || page.NextContinuationToken == token {
			return nil, fmt.Errorf("list %s: the listing is cut and names no next page", prefix)
		}
		token = page.NextContinuationToken
	}
}

// Open reads the object key; the caller closes it.
func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := c.send(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	return resp.Body, nil
}

// Header reads what the storage says of the object key, with the notes its
// writer gave it (X-Amz-Meta-...).
func (c *Client) Header(ctx context.Context, key string) (http.Header, error) {
	resp, err := c.send(ctx, http.MethodHead, key, nil)
	if err != nil {
		return nil, fmt.Errorf("look at %s: %w", key, err)
	}
	_ = resp.Body.Close()
	return resp.Header, nil
}

// Delete deletes the one object key. It is never a prefix: a folder, which ends
// with a slash, and no key at all are refused.
func (c *Client) Delete(ctx context.Context, key string) error {
	if key == "" || strings.HasSuffix(key, "/") {
		return fmt.Errorf("delete %q: that is no object", key)
	}
	resp, err := c.send(ctx, http.MethodDelete, key, nil)
	if err != nil {
		return fmt.Errorf("delete %s: %w", key, err)
	}
	_ = resp.Body.Close()
	return nil
}

// escape writes s as the signature of version 4 wants it.
func escape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func (c *Client) send(ctx context.Context, method, key string, query url.Values) (*http.Response, error) {
	base, err := url.Parse(strings.TrimRight(c.Endpoint, "/"))
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return nil, errors.New("the bucket's endpoint is not an https address")
	}
	parts := strings.Split(c.Bucket+"/"+key, "/")
	if key == "" {
		parts = []string{c.Bucket}
	}
	for i, p := range parts {
		parts[i] = escape(p)
	}
	path := "/" + strings.Join(parts, "/")
	names := make([]string, 0, len(query))
	for k := range query {
		names = append(names, k)
	}
	sort.Strings(names)
	for i, k := range names {
		names[i] = escape(k) + "=" + escape(query.Get(k))
	}
	canonicalQuery := strings.Join(names, "&")
	address := base.Scheme + "://" + base.Host + path
	if canonicalQuery != "" {
		address += "?" + canonicalQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return nil, errors.New("the bucket's address is not valid")
	}
	Sign(req, path, canonicalQuery, nil, c.AccessKey, c.SecretKey, c.Region, c.Now())
	hc := *c.HTTP
	// The signed call goes to the endpoint, or nowhere.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("the object storage did not answer: %w", err))
	}
	if resp.StatusCode == http.StatusOK || method == http.MethodDelete && resp.StatusCode == http.StatusNoContent {
		return resp, nil
	}
	_ = resp.Body.Close()
	err = fmt.Errorf("the object storage answered HTTP %d", resp.StatusCode)
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, ops.Transient(err)
	}
	return nil, err
}

// Sign adds the signature (version 4) of a request with this body. path and
// query are the canonical ones, as they are sent.
func Sign(req *http.Request, path, query string, body []byte, accessKey, secretKey, region string, now time.Time) {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	mac := func(key []byte, s string) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write([]byte(s))
		return m.Sum(nil)
	}
	stamp := now.UTC().Format("20060102T150405Z")
	payload := sum(string(body))
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payload)
	const signed = "host;x-amz-content-sha256;x-amz-date"
	headers := "host:" + req.URL.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\n"
	request := strings.Join([]string{req.Method, path, query, headers, signed, payload}, "\n")
	scope := strings.Join([]string{stamp[:8], region, "s3", "aws4_request"}, "/")
	key := []byte("AWS4" + secretKey)
	for _, part := range strings.Split(scope, "/") {
		key = mac(key, part)
	}
	signature := mac(key, strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, sum(request)}, "\n"))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+hex.EncodeToString(signature))
}

// ErrBroken is a backup that is not whole.
var ErrBroken = errors.New("the backup is not whole")

// WholeEtcd reads an etcd snapshot of size bytes to its end and compares its
// checksum. A snapshot without a checksum is broken: nothing proves it.
func WholeEtcd(r io.Reader, size int64) error {
	if size <= sha256.Size || size%512 != sha256.Size {
		return fmt.Errorf("%w: %d bytes are not a snapshot with its checksum", ErrBroken, size)
	}
	h := sha256.New()
	if n, err := io.CopyN(h, r, size-sha256.Size); err != nil {
		return fmt.Errorf("%w: it ends after %d of %d bytes: %w", ErrBroken, n, size, err)
	}
	tail := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, tail); err != nil {
		return fmt.Errorf("%w: its checksum is cut: %w", ErrBroken, err)
	}
	if n, _ := r.Read(make([]byte, 1)); n != 0 {
		return fmt.Errorf("%w: it is longer than the %d bytes listed", ErrBroken, size)
	}
	if !hmac.Equal(tail, h.Sum(nil)) {
		return fmt.Errorf("%w: its checksum is another one", ErrBroken)
	}
	return nil
}

// maxSnapshot bounds what one archive may unpack to.
const maxSnapshot = 16 << 30

// WholeStore reads a secret store snapshot to its end and compares the checksum
// of each file with its file SHA256SUMS, which must name every one.
func WholeStore(r io.Reader) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBroken, err)
	}
	have, want := map[string]string{}, map[string]string{}
	t := tar.NewReader(z)
	for {
		f, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBroken, err)
		}
		if f.Size > maxSnapshot {
			return fmt.Errorf("%w: its file %s is too large", ErrBroken, f.Name)
		}
		if f.Name == "SHA256SUMS" {
			lines := bufio.NewScanner(io.LimitReader(t, 1<<20))
			for lines.Scan() {
				if p := strings.Fields(lines.Text()); len(p) == 2 {
					want[strings.TrimPrefix(p[1], "*")] = p[0]
				}
			}
			continue
		}
		h := sha256.New()
		if _, err := io.CopyN(h, t, f.Size); err != nil {
			return fmt.Errorf("%w: its file %s is cut: %w", ErrBroken, f.Name, err)
		}
		have[f.Name] = hex.EncodeToString(h.Sum(nil))
	}
	// The end of the archive carries gzip's own checksum.
	if _, err := io.CopyN(io.Discard, z, maxSnapshot); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: its end cannot be read: %v", ErrBroken, err)
	}
	if have["state.bin"] == "" || have["meta.json"] == "" {
		return fmt.Errorf("%w: it holds no state", ErrBroken)
	}
	for name, sum := range have {
		if want[name] != sum {
			return fmt.Errorf("%w: the checksum of its file %s is another one, or none", ErrBroken, name)
		}
	}
	return nil
}
