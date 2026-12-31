package pivot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

func openBucket(endpoint, region, name, accessKey, secretKey string) bucket.Reader {
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	// No limit on the whole answer: a snapshot is read to its end.
	return &bucket.Client{Endpoint: endpoint, Region: region, Bucket: name, AccessKey: accessKey, SecretKey: secretKey,
		HTTP: &http.Client{Timeout: 30 * time.Minute}, Now: time.Now}
}

// ckBackup is one kind of backup every region writes into its own bucket. The
// name of an object holds the time it was made at.
type ckBackup struct {
	kind, folder string
	name         *regexp.Regexp
	at           func(string) time.Time
	whole        func(io.Reader, int64) error
}

var ckBackups = []ckBackup{
	{kind: "etcd snapshot", folder: "etcd/", name: regexp.MustCompile(`-([0-9]{9,11})$`),
		at: func(s string) time.Time {
			n, _ := strconv.ParseInt(s, 10, 64)
			return time.Unix(n, 0)
		}, whole: bucket.WholeEtcd},
	{kind: "secret store snapshot", folder: "openbao/", name: regexp.MustCompile(`([0-9]{8}T[0-9]{6}Z)\.snap$`),
		at: func(s string) time.Time {
			t, _ := time.Parse("20060102T150405Z", s)
			return t
		}, whole: func(r io.Reader, _ int64) error { return bucket.WholeStore(r) }},
}

// backups proves that every region has a whole etcd snapshot and a whole secret
// store snapshot made since every reader runs on the new key. It names the
// first that is missing, "" when none is.
func (c *ckRun) backups(ctx context.Context) (string, error) {
	s := c.saga
	all, err := c.d.bringUp(ctx, c.kv, c.kit)
	if err != nil {
		return "", err
	}
	if s.Backups == nil {
		s.Backups = map[string]string{}
	}
	ns, name, _ := strings.Cut(bucketObject, "/")
	for _, g := range all {
		if s.Backups[g.Name+"/"+ckBackups[0].kind] != "" && s.Backups[g.Name+"/"+ckBackups[1].kind] != "" {
			continue
		}
		v, err := bringup.Values(ctx, g.API, ns, name, objectStorageKeys)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.Name, err)
		}
		c.red.add(v["object_storage_secret_key"], v["object_storage_access_key"])
		r := c.o.bucket(v["object_storage_endpoint"], v["object_storage_region"], v["object_storage_bucket"],
			v["object_storage_access_key"], v["object_storage_secret_key"])
		for _, b := range ckBackups {
			if s.Backups[g.Name+"/"+b.kind] != "" {
				continue
			}
			found, why, err := b.find(ctx, r, g.Name, when(s.ReplacedAt))
			if err != nil {
				return "", ops.Transient(fmt.Errorf("region %s: %s: %w", g.Name, b.kind, err))
			}
			if found == "" {
				return fmt.Sprintf("region %s: %s (%s)", g.Name, b.kind, why), nil
			}
			s.Backups[g.Name+"/"+b.kind] = found
			if err := c.save(ctx); err != nil {
				return "", err
			}
			c.ev = append(c.ev, fmt.Sprintf("region %s: the %s %s is whole", g.Name, b.kind, found))
		}
	}
	return "", nil
}

// find is the newest whole backup of the region made after since. An object is
// as old as the earlier of the time in its name and the time it was written.
func (b ckBackup) find(ctx context.Context, r bucket.Reader, region string, since time.Time) (string, string, error) {
	objs, err := r.List(ctx, b.folder+region+"/")
	if err != nil {
		return "", "", err
	}
	made := map[string]time.Time{}
	var young []bucket.Object
	for _, o := range objs {
		m := b.name.FindStringSubmatch(o.Key)
		if m == nil || strings.Contains(o.Key, "/.metadata/") {
			continue
		}
		t := b.at(m[1])
		if o.Modified.Before(t) {
			t = o.Modified
		}
		if t.After(since) {
			made[o.Key] = t
			young = append(young, o)
		}
	}
	if len(young) == 0 {
		return "", "none is younger", nil
	}
	sort.Slice(young, func(i, j int) bool { return made[young[i].Key].After(made[young[j].Key]) })
	why := ""
	for i, o := range young {
		if i == 3 {
			break
		}
		err := b.read(ctx, r, o)
		if err == nil {
			return o.Key, "", nil
		}
		if !errors.Is(err, bucket.ErrBroken) {
			return "", "", err
		}
		why = o.Key + ": " + err.Error()
	}
	return "", why, nil
}

func (b ckBackup) read(ctx context.Context, r bucket.Reader, o bucket.Object) error {
	f, err := r.Open(ctx, o.Key)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return b.whole(f, o.Size)
}
