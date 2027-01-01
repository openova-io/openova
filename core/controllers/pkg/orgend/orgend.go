// Package orgend is the transactional outbox of the end of an Organization.
//
// The organization-controller has no database. Its outbox is one ConfigMap of
// its own namespace, rendered empty by the chart, with one entry for each
// Organization that is being deleted. The entry is written before the first
// finalizer of the Organization goes, so a controller that starts again, or a
// message bus that is away for the whole removal, loses nothing: the relay
// sends until the bus has taken the event, and only then the entry goes.
//
// Each end is announced twice, both times with catalyst.tenant.deleted:
//
//   - at the deletion, with the time of the deletion, so the consumers remove
//     what they keep at once;
//   - once the Organization and its namespace are gone, with that time. A
//     product of the Organization can register itself until its namespace is
//     gone and with it the service account it registers as; what it registered
//     after the first event goes with the second.
//
// A consumer removes what is older than the event (delivery is at least once;
// the message id lets the broker drop a second copy). The second event is
// therefore never later than a new Organization of the same name: that one
// keeps what it registers.
package orgend

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// ConfigMapName is the outbox, in the namespace of the controller. The chart
// renders it (products/catalyst/chart/templates/controllers/
// organization-controller-ends.yaml) and grants this one name.
const ConfigMapName = "organization-ends"

// publishLimit bounds one try, so that one stalled try does not hold the rest.
const publishLimit = 5 * time.Second

var (
	organizationGVK = schema.GroupVersionKind{Group: "orgs.openova.io", Version: "v1", Kind: "Organization"}
	namespaceGVK    = schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
)

// End is one entry of the outbox.
type End struct {
	Slug string `json:"slug"`
	// TenantID is the id of the Organization's record in the tenant service,
	// empty for an Organization without one.
	TenantID string `json:"tenantID,omitempty"`
	// Organization and Namespace are the uids of the two at the deletion: an
	// object of the same name with another uid belongs to a new Organization.
	// Namespace is empty for an Organization that had none.
	Organization types.UID `json:"organization"`
	Namespace    types.UID `json:"namespace,omitempty"`
	// Recorded is when the deletion was recorded.
	Recorded time.Time `json:"recorded"`
	// Announced says that the bus has taken the first event.
	Announced bool `json:"announced,omitempty"`
}

// Key is the entry's key in the ConfigMap. A slug holds no dot.
func (e End) Key() string { return e.Slug + "." + string(e.Organization) }

// SlugOf is the slug a key names.
func SlugOf(key string) string {
	slug, _, _ := strings.Cut(key, ".")
	return slug
}

// Outbox is the ConfigMap. Reader is uncached: the controller's cache holds no
// ConfigMap of this kind, and a decision on a stale read would be a wrong one.
type Outbox struct {
	Writer    client.Writer
	Reader    client.Reader
	Namespace string
	Now       func() time.Time // nil = time.Now
}

func (o *Outbox) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

// Record writes the end of an Organization. The first record of an
// Organization stays as it is: its time and its namespace are those of the
// deletion, not of a later pass.
func (o *Outbox) Record(ctx context.Context, slug, tenantID string, organization types.UID) error {
	end := End{Slug: slug, TenantID: tenantID, Organization: organization, Recorded: o.now()}
	return o.change(ctx, func(data map[string]string) (bool, error) {
		if _, ok := data[end.Key()]; ok {
			return false, nil
		}
		ns, err := o.object(ctx, namespaceGVK, slug)
		if err != nil {
			return false, err
		}
		if ns != nil {
			end.Namespace = ns.UID
		}
		return true, put(data, end)
	})
}

func put(data map[string]string, end End) error {
	raw, err := json.Marshal(end)
	if err != nil {
		return err
	}
	data[end.Key()] = string(raw)
	return nil
}

// change reads the ConfigMap, lets f change its data and writes it back,
// again when somebody else wrote in between.
func (o *Outbox) change(ctx context.Context, f func(map[string]string) (bool, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := o.read(ctx)
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		changed, err := f(cm.Data)
		if err != nil || !changed {
			return err
		}
		return o.Writer.Update(ctx, cm)
	})
}

func (o *Outbox) read(ctx context.Context) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	if err := o.Reader.Get(ctx, types.NamespacedName{Namespace: o.Namespace, Name: ConfigMapName}, cm); err != nil {
		return nil, fmt.Errorf("the outbox of ended Organizations, ConfigMap %s/%s: %w", o.Namespace, ConfigMapName, err)
	}
	return cm, nil
}

// object reads the metadata of a cluster-scoped object, nil when it is gone.
func (o *Outbox) object(ctx context.Context, gvk schema.GroupVersionKind, name string) (*metav1.PartialObjectMetadata, error) {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(gvk)
	err := o.Reader.Get(ctx, types.NamespacedName{Name: name}, m)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", gvk.Kind, name, err)
	}
	return m, nil
}

// Publisher takes an event to the bus and returns once the bus has it.
type Publisher interface {
	Publish(ctx context.Context, subject string, ev *natsbus.Event) error
}

// Relay sends the entries of the outbox.
type Relay struct {
	*Outbox
	Publisher Publisher
}

// Send brings one entry as far as it can go now. An error means: call again.
// Nil means the entry is sent and gone, or it waits for the end of the
// Organization's namespace, whose deletion is the next reason to call.
func (r *Relay) Send(ctx context.Context, key string) error {
	cm, err := r.read(ctx)
	if err != nil {
		return err
	}
	raw, ok := cm.Data[key]
	if !ok {
		return nil
	}
	var end End
	if err := json.Unmarshal([]byte(raw), &end); err != nil {
		return fmt.Errorf("the entry %s of ConfigMap %s/%s is not readable: %w", key, r.Namespace, ConfigMapName, err)
	}
	over, at, err := r.over(ctx, end)
	if err != nil {
		return err
	}
	if over {
		if err := r.publish(ctx, end, "end", at); err != nil {
			return err
		}
		return r.change(ctx, func(data map[string]string) (bool, error) {
			_, ok := data[key]
			delete(data, key)
			return ok, nil
		})
	}
	if end.Announced {
		return nil
	}
	if err := r.publish(ctx, end, "start", end.Recorded); err != nil {
		return err
	}
	return r.change(ctx, func(data map[string]string) (bool, error) {
		if _, ok := data[key]; !ok {
			return false, nil
		}
		end.Announced = true
		return true, put(data, end)
	})
}

// over says whether nothing of the Organization can register itself any more,
// and the time up to which what stands under its name is its own. A new
// Organization of the name ends the old one's claim to the name in any case.
func (r *Relay) over(ctx context.Context, end End) (bool, time.Time, error) {
	// Before the reads: what begins after them is later than this time.
	at := r.now()
	org, err := r.object(ctx, organizationGVK, end.Slug)
	if err != nil {
		return false, at, err
	}
	ns, err := r.object(ctx, namespaceGVK, end.Slug)
	if err != nil {
		return false, at, err
	}
	newOrg := org != nil && org.UID != end.Organization
	newNS := ns != nil && ns.UID != end.Namespace
	if newOrg && org.CreationTimestamp.Time.Before(at) {
		at = org.CreationTimestamp.UTC()
	}
	if newNS && ns.CreationTimestamp.Time.Before(at) {
		at = ns.CreationTimestamp.UTC()
	}
	return newOrg || (org == nil && (ns == nil || newNS)), at, nil
}

func (r *Relay) publish(ctx context.Context, end End, part string, at time.Time) error {
	// The id is the slug: the tenant service's event of the same type names
	// the Organization's record there, and the consumers tell them apart by
	// the source. Whose record it was says tenant_id.
	payload := map[string]string{"id": end.Slug, "slug": end.Slug}
	if end.TenantID != "" {
		payload["tenant_id"] = end.TenantID
	}
	ev, err := natsbus.NewEvent("tenant.deleted", "organization-controller", end.Slug, payload)
	if err != nil {
		return err
	}
	ev.ID = string(end.Organization) + "-" + part
	ev.Timestamp = at
	ctx, cancel := context.WithTimeout(ctx, publishLimit)
	defer cancel()
	return r.Publisher.Publish(ctx, natsbus.SubjectTenantDeleted, ev)
}
