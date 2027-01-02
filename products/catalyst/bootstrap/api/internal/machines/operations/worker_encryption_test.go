package operations

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// ciliumConfig is the settings of the network agents with these switches on.
func ciliumConfig(on ...string) *corev1.ConfigMap {
	data := map[string]string{"enable-wireguard": "false", "routing-mode": "native"}
	for _, k := range on {
		data[k] = "true"
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-config"}, Data: data}
}

// ciliumNode is a node as its network agent publishes it.
func ciliumNode(name, mode string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(ciliumNodeList.GroupVersion().WithKind("CiliumNode"))
	u.SetName(name)
	key := int64(0)
	switch mode {
	case runner.EncryptionWireGuard:
		u.SetAnnotations(map[string]string{"network.cilium.io/wg-pub-key": "x"})
	case runner.EncryptionIPsec:
		key = 3
	case "no number of a key":
		key = 255
	}
	u.Object["spec"] = map[string]any{"encryption": map[string]any{"key": key}}
	return u
}

// replace puts another object in the place of the one of its name.
func (w *workerWorld) replace(objects ...client.Object) {
	w.t.Helper()
	for _, o := range objects {
		if err := client.IgnoreNotFound(w.c.Delete(context.Background(), o)); err != nil {
			w.t.Fatal(err)
		}
		o.SetResourceVersion("")
		w.create(o)
	}
}

// A machine is refused before any Job runs on it when the cluster does not
// encrypt, or not in one way; it joins by itself once the cluster does.
func TestNoMachineJoinsAClusterInTheClear(t *testing.T) {
	const wg, ipsec = runner.EncryptionWireGuard, runner.EncryptionIPsec
	for name, c := range map[string]struct {
		config  []string
		node    string
		reason  string
		message string
	}{
		"no encryption":                    {nil, "", WorkerReasonClear, "--turn-on"},
		"two ways at once":                 {[]string{"enable-wireguard", "enable-ipsec"}, wg, WorkerReasonMixed, "at once"},
		"a node in the clear":              {[]string{"enable-wireguard"}, "", WorkerReasonMixed, "node-1"},
		"IPsec and a node with WireGuard":  {[]string{"enable-ipsec"}, wg, WorkerReasonMixed, "node-1"},
		"IPsec and a node without its key": {[]string{"enable-ipsec"}, "no number of a key", WorkerReasonMixed, "node-1"},
		"WireGuard and a node with IPsec":  {[]string{"enable-wireguard"}, ipsec, WorkerReasonMixed, "node-1"},
	} {
		t.Run(name, func(t *testing.T) {
			w := standardWorld(t, nil)
			w.replace(ciliumConfig(c.config...), ciliumNode("node-1", c.node))
			got := w.want(v1alpha1.WorkerRefused, c.reason)
			if !strings.Contains(got.Status.Conditions[0].Message, c.message) {
				t.Errorf("message %q", got.Status.Conditions[0].Message)
			}
			if len(w.jobs()) != 0 || w.g.made != 0 {
				t.Errorf("%d Jobs and %d join secrets for a refused machine", len(w.jobs()), w.g.made)
			}
			if err := w.c.Delete(context.Background(), ciliumNode("node-1", "")); err != nil {
				t.Fatal(err)
			}
			if c.reason == WorkerReasonMixed && len(c.config) == 1 {
				w.want(v1alpha1.WorkerRefused, c.reason) // nothing is known of node-1
			}
			w.replace(ciliumConfig("enable-ipsec"), ciliumNode("node-1", ipsec))
			w.want(v1alpha1.WorkerChecking, WorkerReasonRunning)
			if args := strings.Join(w.job(runner.TaskWorkerCheck).Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, `"encryption":"ipsec"`) {
				t.Errorf("the check is not told how the cluster encrypts: %s", args)
			}
		})
	}
}

// What cannot be read is an error, never a cluster that encrypts or does not.
func TestEncryptionThatCannotBeReadStopsTheJoin(t *testing.T) {
	broken := func(t *testing.T) *workerWorld {
		return standardWorld(t, &interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind() == ciliumNodeList {
				return errors.New("no answer")
			}
			return c.List(ctx, list, opts...)
		}})
	}
	for name, make := range map[string]func(*testing.T) *workerWorld{
		"the nodes": broken,
		"no settings": func(t *testing.T) *workerWorld {
			w := standardWorld(t, nil)
			if err := w.c.Delete(context.Background(), ciliumConfig()); err != nil {
				t.Fatal(err)
			}
			return w
		},
		"empty settings": func(t *testing.T) *workerWorld {
			w := standardWorld(t, nil)
			empty := ciliumConfig()
			empty.Data = nil
			w.replace(empty)
			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := make(t)
			var err error
			for range 2 {
				_, err = w.r.Reconcile(context.Background(), key("worker-a"))
			}
			if err == nil || len(w.jobs()) != 0 {
				t.Errorf("%v, %d Jobs", err, len(w.jobs()))
			}
		})
	}
}

// A joined machine is Ready only while it and every other node encrypt in the
// cluster's way, and the status names the way and the node that does not.
func TestAJoinedMachineIsReadyOnlyWhenItEncrypts(t *testing.T) {
	w := joined(t, nil)
	if m := w.want(v1alpha1.WorkerReady, WorkerReasonReady).Status.Conditions[0].Message; !strings.Contains(m, runner.EncryptionWireGuard) {
		t.Errorf("the status does not name the way: %q", m)
	}
	for name, change := range map[string]func(){
		"clear": func() { w.replace(ciliumNode("worker-a", "")) },
		"ipsec": func() { w.replace(ciliumNode("worker-a", runner.EncryptionIPsec)) },
		"no entry": func() {
			if err := w.c.Delete(context.Background(), ciliumNode("worker-a", "")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		change()
		if m := w.want(v1alpha1.WorkerNotReady, WorkerReasonMixed).Status.Conditions[0].Message; !strings.Contains(m, "worker-a") {
			t.Errorf("%s: %q", name, m)
		}
		w.replace(ciliumNode("worker-a", runner.EncryptionWireGuard))
		w.want(v1alpha1.WorkerReady, WorkerReasonReady)
	}
	w.replace(ciliumConfig())
	w.want(v1alpha1.WorkerNotReady, WorkerReasonClear)
}
