package helmwatch

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
)

const refusedKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: a-program
      interactiveMode: Never
`

// Every constructor of this package refuses a stored kubeconfig that names a
// program, before a client exists.
func TestConstructorsRefuseAKubeconfigThatNamesAProgram(t *testing.T) {
	constructors := map[string]func() error{
		"rest config": func() error {
			_, err := RESTConfigFromKubeconfig(refusedKubeconfig)
			return err
		},
		"dynamic client": func() error {
			_, err := NewDynamicClientFromKubeconfig(refusedKubeconfig)
			return err
		},
		"kubernetes client": func() error {
			_, err := NewKubernetesClientFromKubeconfig(refusedKubeconfig)
			return err
		},
		"reachability probe": func() error {
			return NewReachabilityProbeFromKubeconfig(refusedKubeconfig)(context.Background())
		},
	}
	for name, construct := range constructors {
		t.Run(name, func(t *testing.T) {
			if err := construct(); !errors.Is(err, kubeconfigrules.ErrRefused) {
				t.Fatalf("error = %v, want ErrRefused", err)
			}
		})
	}
}
