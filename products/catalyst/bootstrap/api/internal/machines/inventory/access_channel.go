package inventory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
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
)

// AccessChannel serves the version of the key in the ConfigMap machine-access as a
// channel of the system-upgrade-controller (spec.channel of a Plan): a redirect whose
// last path element is the version. The Plan node-ssh-trust asks it, so its Jobs run
// when the key arrives and again on every node when the key changes. The answer is a
// digest of public keys, and nothing can be written here.
type AccessChannel struct {
	Reader client.Reader // reads the ConfigMap from the API server, not from a cache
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
		return fmt.Errorf("listen for the SSH access channel: %w", err)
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
		return fmt.Errorf("serve the SSH access channel: %w", err)
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := srv.Shutdown(stop)
	<-ended
	return err
}

// ServeHTTP answers 302 to <AccessChannelPath>/<version>, and 503 while no key is
// published: a Plan without a version starts no Job, and one that has a version keeps it.
func (c *AccessChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != AccessChannelPath {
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
	version, err := c.version(ctx)
	if err != nil {
		if !errors.Is(err, errNoAccessKey) {
			ctrl.Log.WithName("access-channel").Error(err, "read the ConfigMap machine-access")
		}
		http.Error(w, "no key of the SSH CA is published", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Location", AccessChannelPath+"/"+version)
	w.WriteHeader(http.StatusFound)
}

var errNoAccessKey = errors.New("the ConfigMap machine-access holds no key")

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
