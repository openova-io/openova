package ownerkey

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// The Secret of the bring-up's cloud key: the default of the value
// ownershipPivot.cloudCredentialsSecretName of the cutover chart.
const (
	bootstrapNamespace = "flux-system"
	bootstrapSecret    = "cloud-credentials" //nolint:gosec // G101: the name of the Secret, not a credential
)

// DepsOf wires the route to the platform. Each request asks for its own ops,
// because the operations of one Ops share the client that its Read found.
func DepsOf(ops func() cutoverreconcile.Ops, core func() (kubernetes.Interface, error), run RunNow, store func() *openbao.Client, bus func() *audit.Bus) Deps {
	return Deps{
		Status: func(ctx context.Context) (map[string]string, error) { return ops().Read(ctx) },
		Bootstrap: func(ctx context.Context) (map[string][]byte, error) {
			client, err := core()
			if err != nil {
				return nil, err
			}
			s, err := client.CoreV1().Secrets(bootstrapNamespace).Get(ctx, bootstrapSecret, metav1.GetOptions{})
			if err != nil {
				return nil, fmt.Errorf("read the bootstrap Secret: %w", err)
			}
			return s.Data, nil
		},
		Store: func() Store {
			if c := store(); c != nil {
				return c
			}
			return nil // not a nil client inside a non-nil interface
		},
		Fire: func(ctx context.Context) error {
			o := ops()
			if _, err := o.Read(ctx); err != nil {
				return err
			}
			_, err := o.Fire(ctx)
			return err
		},
		Replacement: cronReplacement{core, run},
		Cloud:       func(context.Context) (Cloud, error) { return Cloud{}, errors.New("no cloud is wired") },
		Pages:       func(context.Context, string) Pages { return Pages{} },
		Audit: func(ctx context.Context, ev audit.Event) {
			if b := bus(); b != nil {
				b.Publish(ctx, ev)
			}
		},
	}
}
