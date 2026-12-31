// git_client_watch.go: the watch of the Git client declarations in the peer
// regions. The manager's cache watches the controller's own cluster; a
// declaration that changes in another region must start a pass as well, and it
// does so by a watch on that region's API server, never by a timer.
package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

// gitClientPeerWatch holds one informer for each peer region.
type gitClientPeerWatch struct {
	events *offerEvents

	mu      sync.Mutex
	ended   bool
	regions map[string]gitClientPeer
}

type gitClientPeer struct {
	kubeconfig []byte
	stop       context.CancelFunc
}

func newGitClientPeerWatch() *gitClientPeerWatch {
	return &gitClientPeerWatch{events: newOfferEvents(), regions: map[string]gitClientPeer{}}
}

// Start ends every watch with the manager.
func (w *gitClientPeerWatch) Start(ctx context.Context) error {
	<-ctx.Done()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ended = true
	for region, p := range w.regions {
		p.stop()
		delete(w.regions, region)
	}
	return nil
}

// follow makes the watched regions equal to the peers of targets: a new peer
// gets a watch, one with a new kubeconfig a new watch, one that is gone none. A
// peer that cannot be watched is named in the error and keeps no other waiting.
func (w *gitClientPeerWatch) follow(targets []consoleRegionTarget) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return nil
	}
	peers := map[string][]byte{}
	for _, t := range targets {
		if !t.Host {
			peers[t.Region] = t.Kubeconfig
		}
	}
	for region, p := range w.regions {
		if kubeconfig, still := peers[region]; !still || !bytes.Equal(kubeconfig, p.kubeconfig) {
			p.stop()
			delete(w.regions, region)
		}
	}
	var errs []error
	for region, kubeconfig := range peers {
		if _, watched := w.regions[region]; watched {
			continue
		}
		inf, err := newGitClientInformer(kubeconfig)
		if err != nil {
			errs = append(errs, fmt.Errorf("watch the declarations of region %q: %w", region, err))
			continue
		}
		if _, err := inf.AddEventHandler(w.events.handler()); err != nil {
			errs = append(errs, fmt.Errorf("watch the declarations of region %q: %w", region, err))
			continue
		}
		ctx, stop := context.WithCancel(context.Background())
		go inf.Run(ctx.Done())
		w.regions[region] = gitClientPeer{kubeconfig: bytes.Clone(kubeconfig), stop: stop}
	}
	return errors.Join(errs...)
}

// newGitClientInformer has its own connection: the region clients carry a
// timeout for a whole request, and that would cut a watch.
func newGitClientInformer(kubeconfig []byte) (toolscache.SharedIndexInformer, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build client: %w", err)
	}
	lw := toolscache.NewFilteredListWatchFromClient(cs.CoreV1().RESTClient(), "configmaps", metav1.NamespaceAll,
		func(o *metav1.ListOptions) { o.LabelSelector = GitClientLabel })
	return toolscache.NewSharedIndexInformer(lw, &corev1.ConfigMap{}, 0, toolscache.Indexers{}), nil
}
