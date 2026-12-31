package inventory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// AccessChannelPath is where the version of the published key is asked.
	AccessChannelPath = "/channels/machine-access"
	// AccessChannelAddr is where the inventory controller listens for it.
	AccessChannelAddr = ":8082"
	// accessVersionLength is within the 63 characters of a label value: the
	// system-upgrade-controller labels its Jobs with the version.
	accessVersionLength = 40

	// EtcdSnapshotKeyChannelPath is where the version of the key pair of the etcd
	// snapshots is asked (ADR-0060): the key EtcdSnapshotKeyVersion of the ConfigMap
	// EtcdSnapshotKeyConfigMap in AccessNamespace, which sovereign-ops writes.
	EtcdSnapshotKeyChannelPath = "/channels/etcd-snapshot-key"
	EtcdSnapshotKeyConfigMap   = "etcd-snapshot-key"
	EtcdSnapshotKeyVersion     = "version"
)

// AccessChannel serves the version of a key as a channel of the
// system-upgrade-controller (spec.channel of a Plan): a redirect whose last path element
// is the version, so the Plan's Jobs run when the key arrives and again on every node when
// it changes. The Plan node-ssh-trust asks for the key in the ConfigMap machine-access, a
// digest of public keys; the Plan etcd-snapshot-key for the version sovereign-ops gave the
// key pair of the etcd snapshots, which names no key. Nothing can be written here.
type AccessChannel struct {
	Reader client.Reader // reads the ConfigMaps from the API server, not from a cache
	Addr   string        // empty: AccessChannelAddr
}

// NeedLeaderElection lets the channel answer as soon as the process runs: it only reads.
func (c *AccessChannel) NeedLeaderElection() bool { return false }

// Start serves until ctx ends.
func (c *AccessChannel) Start(ctx context.Context) error {
	addr := c.Addr
	if addr == "" {
		addr = AccessChannelAddr
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for the channels of the Plans: %w", err)
	}
	return c.serve(ctx, l)
}

func (c *AccessChannel) serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{Handler: c, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	ended := make(chan error, 1)
	go func() { ended <- srv.Serve(l) }()
	select {
	case err := <-ended:
		return fmt.Errorf("serve the channels of the Plans: %w", err)
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := srv.Shutdown(stop)
	<-ended
	return err
}

// ServeHTTP answers 302 to <path of the channel>/<version>, and 503 while there is no
// version: a Plan without a version starts no Job, and one that has a version keeps it.
func (c *AccessChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	read, ok := map[string]func(context.Context) (string, error){
		AccessChannelPath: c.version, EtcdSnapshotKeyChannelPath: c.snapshotKeyVersion}[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	version, err := read(ctx)
	if err != nil {
		if !errors.Is(err, errNoAccessKey) && !errors.Is(err, errNoSnapshotKey) {
			ctrl.Log.WithName("access-channel").Error(err, "read the version of a channel", "path", r.URL.Path)
		}
		http.Error(w, "no version is published", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Location", r.URL.Path+"/"+version)
	w.WriteHeader(http.StatusFound)
}

var (
	errNoAccessKey   = errors.New("the ConfigMap machine-access holds no key")
	errNoSnapshotKey = errors.New("the ConfigMap etcd-snapshot-key holds no version")

	// snapshotKeyVersion is the form sovereign-ops writes: the start of the pair's
	// fingerprint, the start of the request id, and the direction.
	snapshotKeyVersion = regexp.MustCompile(`^[0-9a-f]{16}-[0-9a-z]{8}-(to|back)$`)
)

// version is a digest of the published content: the same for the same key, another for
// another key.
func (c *AccessChannel) version(ctx context.Context) (string, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: AccessNamespace, Name: AccessConfigMap}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", errNoAccessKey
		}
		return "", err
	}
	data := cm.Data[AccessKey]
	if data == "" || data == NoAccessData {
		return "", errNoAccessKey
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))[:accessVersionLength], nil
}

// snapshotKeyVersion is the version of the key pair of the etcd snapshots. Before a pair
// was ever replaced there is none.
func (c *AccessChannel) snapshotKeyVersion(ctx context.Context) (string, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: AccessNamespace, Name: EtcdSnapshotKeyConfigMap}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", errNoSnapshotKey
		}
		return "", err
	}
	version := cm.Data[EtcdSnapshotKeyVersion]
	if version == "" {
		return "", errNoSnapshotKey
	}
	if !snapshotKeyVersion.MatchString(version) {
		return "", fmt.Errorf("the ConfigMap %s holds %q, not a version", EtcdSnapshotKeyConfigMap, version)
	}
	return version, nil
}
