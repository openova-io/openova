// Package switched remembers, across a restart, that a writer of releases has
// seen its region consume the Sovereign's own registry.
//
// The variables document flux-system/sovereign-variables is the one source of
// the registry (upstream.ImageRegistryOf). A document that is missing, or that
// holds no SOVEREIGN_CONSUME, says nothing, and by itself cannot tell a
// cluster that never switched from a switched one whose document is gone for a
// moment. The Record tells them apart. It never replaces the document: it
// names no registry, and it is asked only while the document says nothing.
//
// The record is one Lease per writer, in the writer's own namespace: the
// annotation AnnotationConsume holds the last value the writer saw. A Lease,
// because every writer already holds get, create and update on Leases in that
// namespace for its leader election, so no right is added. Nobody holds or
// renews it, and it does not expire.
package switched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// AnnotationConsume is the annotation of the Lease that holds the record:
// upstream.ConsumeLocal, or upstream.ConsumeOrigin after a way back.
const AnnotationConsume = "catalyst.openova.io/sovereign-consume-seen"

// Timeout bounds one call of Saw or Silent.
const Timeout = 5 * time.Second

// ErrHeld: this writer has seen the switch, and the document now says nothing.
// It passes when the document is back.
var ErrHeld = errors.New("this region has switched to the Sovereign's own registry, and the variables document " +
	upstream.Namespace + "/" + upstream.Name + " is missing or does not say so any more")

const (
	namespaceFile     = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	fallbackNamespace = "catalyst-system"
)

// Record is the memory of one writer.
type Record struct {
	namespace, name string

	mu   sync.Mutex
	seen string // the value this process has put on record or read there; "" before
}

// New returns the record of writer in the namespace the process runs in.
func New(writer string) *Record {
	ns := fallbackNamespace
	if b, err := os.ReadFile(namespaceFile); err == nil && strings.TrimSpace(string(b)) != "" {
		ns = strings.TrimSpace(string(b))
	}
	return &Record{namespace: ns, name: writer + "-registry-switch"}
}

// Saw puts on record what the document says. It writes only on a change: a
// region that never switched gets no Lease. A document that says nothing, or
// a value the contract does not know, changes nothing.
func (r *Record) Saw(ctx context.Context, cs kubernetes.Interface, data map[string]string) error {
	consume := upstream.Consume(data)
	if consume != upstream.ConsumeLocal && consume != upstream.ConsumeOrigin {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == consume {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if err := r.put(ctx, cs, consume); err != nil {
		return fmt.Errorf("record %s=%s in the Lease %s/%s: %w", AnnotationConsume, consume, r.namespace, r.name, err)
	}
	r.seen = consume
	return nil
}

func (r *Record) put(ctx context.Context, cs kubernetes.Interface, consume string) error {
	leases := cs.CoordinationV1().Leases(r.namespace)
	cur, err := leases.Get(ctx, r.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if consume == upstream.ConsumeOrigin {
			return nil
		}
		_, err = leases.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Namespace: r.namespace, Name: r.name, Annotations: map[string]string{AnnotationConsume: consume},
		}}, metav1.CreateOptions{})
		return err
	}
	if err != nil || cur.Annotations[AnnotationConsume] == consume {
		return err
	}
	next := cur.DeepCopy()
	if next.Annotations == nil {
		next.Annotations = map[string]string{}
	}
	next.Annotations[AnnotationConsume] = consume
	_, err = leases.Update(ctx, next, metav1.UpdateOptions{})
	return err
}

// Silent answers for a document that says nothing: nil when no switch is on
// record, ErrHeld when one is, and any other error when the record cannot be
// read. Only nil lets a caller name the configured registry. A document that
// says something is answered nil at once.
func (r *Record) Silent(ctx context.Context, cs kubernetes.Interface, data map[string]string) error {
	if upstream.Consume(data) != "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == upstream.ConsumeLocal {
		return ErrHeld
	}
	// "Never switched" is not kept: another replica of the writer may have
	// seen the switch since.
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cur, err := cs.CoordinationV1().Leases(r.namespace).Get(ctx, r.name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("whether this region has switched is unknown: read the Lease %s/%s: %w", r.namespace, r.name, err)
	case cur.Annotations[AnnotationConsume] == upstream.ConsumeLocal:
		r.seen = upstream.ConsumeLocal
		return ErrHeld
	}
	return nil
}
