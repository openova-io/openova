// CTL-829: the snapshots of an Organization's agent workers go with the
// Organization.
//
// The agent platform (kit slot 86) keeps the snapshots of all workers of a
// region in one bucket. An Organization's Harness names a path of its own in
// it, kagent/<slug>/ (platform/kagent/chart/templates/harness.yaml), and an
// admission policy of the same chart refuses any other. A snapshot is a copy of
// the worker's files and memory, so it is the Organization's data: Teardown
// calls settleSnapshots after the space is gone, and the finalizer holds the
// Organization until the store was read back empty twice, agentSnapshotSettle
// apart.
//
// Why twice: a snapshot is uploaded in the background by the node's agent
// (atelet), not by the call that suspends a worker. Substrate 1.0.0 refuses to
// delete a space that still has workers, and the delete of a worker has atelet
// cancel a running upload and wait for its end (ensureAteletTerminated in
// cmd/ateapi/internal/controlapi/workflow_delete.go, Forget in
// cmd/atelet/internal/snapshottracker/lifecycle.go). Two ways are left for an
// object to land after that: the store finishes a request whose sender was
// cancelled, and the delete does not ask atelet at all when the worker's Node
// object is gone. The second read catches both within the settle time. It does
// not catch a machine that lost its Node object and still uploads after it.
//
// What cannot be read is not empty: a store that does not answer, a missing
// access key or an unset address is an error, and the removal is tried again.
package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// AgentSnapshotStoreURLEnv names the S3 address of the snapshot store.
	AgentSnapshotStoreURLEnv = "CATALYST_AGENT_SNAPSHOT_STORE_URL"

	agentSnapshotBucket = "ate-snapshots"
	agentSnapshotRegion = "us-east-1"
	// agentSnapshotRoot is the part of the bucket the Harnesses write to.
	agentSnapshotRoot = "kagent/"
	// agentSnapshotSpaces is the folder the Substrate puts in front of the
	// space's name below every location.
	agentSnapshotSpaces = "atespaces"
	// agentSnapshotSecret is the store's access key, minted by bp-kagent in the
	// agent platform's namespace.
	agentSnapshotSecret = "kagent-rustfs-credentials" // #nosec G101 -- the name of an object, not a credential
	// agentSnapshotTimeout bounds one pass. What a pass removed stays removed,
	// so the next one goes on where it ended.
	agentSnapshotTimeout = 2 * time.Minute
	// agentSnapshotSettle is the time between the first empty read of the store
	// and the one that lets the name be retired. It is above the two minutes
	// atelet gives the first attempt of an upload (DefaultUploadTimeout).
	agentSnapshotSettle = 5 * time.Minute
	// agentSnapshotsEmptySince, with the space's name behind it, is the
	// annotation of the name record that holds the time of the first empty read.
	// It is in the cluster so that a new controller Pod goes on with the wait.
	agentSnapshotsEmptySince = "snapshots-empty-since.catalyst.openova.io/"
)

// agentSnapshotPrefixes are the paths that hold the snapshots of the space
// slug: the Organization's own path, the path below the location all
// Organizations shared before, and the path below the Substrate's default
// location. The Organization's own path is left out for the one name that would
// make it the folder of all spaces of the shared location; what that
// Organization stored lies below the second path.
func agentSnapshotPrefixes(slug string) ([]string, error) {
	if err := validAgentSpaceSlug(slug); err != nil {
		return nil, err
	}
	prefixes := []string{
		agentSnapshotRoot + agentSnapshotSpaces + "/" + slug + "/",
		agentSnapshotSpaces + "/" + slug + "/",
	}
	if slug != agentSnapshotSpaces {
		prefixes = append(prefixes, agentSnapshotRoot+slug+"/")
	}
	return prefixes, nil
}

// settleSnapshots removes the snapshots of the space slug and returns how long
// the store still has to stay empty; 0 means it was read empty a second time,
// agentSnapshotSettle after the first. Whatever the second read finds starts
// the time again. The mark of the first read is dropped before anything is
// removed, so a pass that is cut there cannot leave an old one behind.
func (w *AgentSpaceWriter) settleSnapshots(ctx context.Context, names *corev1.ConfigMap, slug string) (time.Duration, error) {
	mark := agentSnapshotsEmptySince + slug
	if value, marked := names.Annotations[mark]; marked {
		since, err := time.Parse(time.RFC3339, value)
		// A time that cannot be read, or lies ahead, is no proof of a wait.
		if waited := w.time().Sub(since); err == nil && waited >= 0 {
			if waited < agentSnapshotSettle {
				return agentSnapshotSettle - waited, nil
			}
			left, err := w.countSnapshots(ctx, slug)
			if err != nil || left == 0 {
				return 0, err
			}
		}
		delete(names.Annotations, mark)
		if err := w.writeNames(ctx, names); err != nil {
			return 0, err
		}
	}
	if err := w.clearSnapshots(ctx, slug); err != nil {
		return 0, err
	}
	if names.Annotations == nil {
		names.Annotations = map[string]string{}
	}
	names.Annotations[mark] = w.time().UTC().Format(time.RFC3339)
	return agentSnapshotSettle, w.writeNames(ctx, names)
}

// time is the clock of the settle time.
func (w *AgentSpaceWriter) time() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// clearSnapshots removes every snapshot of the space slug and reads back that
// none is left.
func (w *AgentSpaceWriter) clearSnapshots(ctx context.Context, slug string) error {
	return w.eachSnapshotPrefix(ctx, slug, func(ctx context.Context, store *minio.Client, prefix string) error {
		if err := clearSnapshotPrefix(ctx, store, prefix); err != nil {
			return fmt.Errorf("remove the agent snapshots below %s/%s: %w", agentSnapshotBucket, prefix, err)
		}
		return nil
	})
}

// countSnapshots reads how much is stored of the space slug and removes nothing.
func (w *AgentSpaceWriter) countSnapshots(ctx context.Context, slug string) (int, error) {
	total := 0
	err := w.eachSnapshotPrefix(ctx, slug, func(ctx context.Context, store *minio.Client, prefix string) error {
		left, err := countSnapshotPrefix(ctx, store, prefix)
		if err != nil {
			return fmt.Errorf("read the agent snapshots below %s/%s again: %w", agentSnapshotBucket, prefix, err)
		}
		total += left
		return nil
	})
	return total, err
}

func (w *AgentSpaceWriter) eachSnapshotPrefix(ctx context.Context, slug string, do func(context.Context, *minio.Client, string) error) error {
	prefixes, err := agentSnapshotPrefixes(slug)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, agentSnapshotTimeout)
	defer cancel()
	store, err := w.snapshotStore(ctx)
	if err != nil {
		return err
	}
	for _, prefix := range prefixes {
		if err := do(ctx, store, prefix); err != nil {
			return err
		}
	}
	return nil
}

// snapshotStore opens the store with the access key as it is now.
func (w *AgentSpaceWriter) snapshotStore(ctx context.Context) (*minio.Client, error) {
	u, err := url.Parse(w.SnapshotStoreURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s=%q is not an http or https address: the agent snapshots cannot be removed", AgentSnapshotStoreURLEnv, w.SnapshotStoreURL)
	}
	var key corev1.Secret
	if err := w.Reader.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: agentSnapshotSecret}, &key); err != nil {
		return nil, fmt.Errorf("read the access key of the agent snapshot store: %w", err)
	}
	id, secret := string(key.Data["AWS_ACCESS_KEY_ID"]), string(key.Data["AWS_SECRET_ACCESS_KEY"])
	if id == "" || secret == "" {
		return nil, fmt.Errorf("secret %s/%s holds no access key of the agent snapshot store", w.Namespace, agentSnapshotSecret)
	}
	return minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(id, secret, ""),
		Secure:       u.Scheme == "https",
		Region:       agentSnapshotRegion,
		BucketLookup: minio.BucketLookupPath,
		// The reconciler repeats a failed pass with back-off.
		MaxRetries: 1,
	})
}

// clearSnapshotPrefix removes the objects below prefix, then the versions and
// delete markers a versioned bucket keeps of them, then the uploads that never
// ended, and lists all three again.
func clearSnapshotPrefix(ctx context.Context, store *minio.Client, prefix string) error {
	for _, versions := range []bool{false, true} {
		found, err := listSnapshots(ctx, store, prefix, versions)
		if err != nil {
			return err
		}
		for _, o := range found {
			if err := store.RemoveObject(ctx, agentSnapshotBucket, o.Key, minio.RemoveObjectOptions{VersionID: o.VersionID}); err != nil {
				return fmt.Errorf("remove %s: %w", o.Key, err)
			}
		}
	}
	uploads, err := listSnapshotUploads(ctx, store, prefix)
	if err != nil {
		return err
	}
	for _, key := range uploads {
		if err := store.RemoveIncompleteUpload(ctx, agentSnapshotBucket, key); err != nil {
			return fmt.Errorf("remove the unfinished upload of %s: %w", key, err)
		}
	}

	left, err := countSnapshotPrefix(ctx, store, prefix)
	if err != nil {
		return fmt.Errorf("read back: %w", err)
	}
	if left > 0 {
		return fmt.Errorf("read back: %d objects are still stored", left)
	}
	return nil
}

// countSnapshotPrefix counts what is stored below prefix: the objects with
// their versions, and the uploads that never ended. The last needs a store that
// lists uploads by path, as rustfs 1.0.3 does; one that matched the exact name
// only would hide them here.
func countSnapshotPrefix(ctx context.Context, store *minio.Client, prefix string) (int, error) {
	left := 0
	for _, versions := range []bool{false, true} {
		found, err := listSnapshots(ctx, store, prefix, versions)
		if err != nil {
			return 0, err
		}
		left = max(left, len(found))
	}
	uploads, err := listSnapshotUploads(ctx, store, prefix)
	if err != nil {
		return 0, err
	}
	return left + len(uploads), nil
}

func listSnapshots(ctx context.Context, store *minio.Client, prefix string, versions bool) ([]minio.ObjectInfo, error) {
	var out []minio.ObjectInfo
	for o := range store.ListObjects(ctx, agentSnapshotBucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: versions}) {
		if noSnapshotBucket(o.Err) {
			return nil, nil
		}
		if o.Err != nil {
			return nil, fmt.Errorf("list the store: %w", o.Err)
		}
		// The store's answer decides what is deleted: never a key of another path.
		if !strings.HasPrefix(o.Key, prefix) {
			return nil, fmt.Errorf("the store listed %q, which is not below the path", o.Key)
		}
		out = append(out, o)
	}
	// A list that ended with the context is not a list of everything.
	return out, ctx.Err()
}

func listSnapshotUploads(ctx context.Context, store *minio.Client, prefix string) ([]string, error) {
	var out []string
	for u := range store.ListIncompleteUploads(ctx, agentSnapshotBucket, prefix, true) {
		if noSnapshotBucket(u.Err) {
			return nil, nil
		}
		if u.Err != nil {
			return nil, fmt.Errorf("list the unfinished uploads: %w", u.Err)
		}
		if !strings.HasPrefix(u.Key, prefix) {
			return nil, fmt.Errorf("the store listed the upload %q, which is not below the path", u.Key)
		}
		out = append(out, u.Key)
	}
	return out, ctx.Err()
}

// noSnapshotBucket: the bucket is made by the agent platform's own Job; where
// it does not exist, no snapshot was ever stored.
func noSnapshotBucket(err error) bool {
	var res minio.ErrorResponse
	return errors.As(err, &res) && res.Code == "NoSuchBucket"
}
