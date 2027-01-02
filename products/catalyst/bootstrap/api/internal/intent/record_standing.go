package intent

import (
	"context"
	"errors"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// RecordStanding records once what stands in Organization org: each Application
// of live in its namespace and each Application file of its repository, as this
// API would have recorded them had it written them. Then, and only then, it
// writes validate.StandingRecordName, and from there on the
// application-controller refuses what the record does not hold (ADR-0078). It
// reports whether that was done by this call.
//
// It may run twice, and in two processes at once: a second pass adds the same
// digests, and one that began before the other ended writes nothing once the
// name is there. Any failure leaves the name out, so nothing is refused, and
// the next pass begins again. A file that is no Application, or that is gone
// when it is read, holds nothing: one broken file does not hold up the record
// of the others.
//
// An Organization without Applications, a new one, gets the name at once.
func RecordStanding(ctx context.Context, d Deps, org string, live []*unstructured.Unstructured) (bool, error) {
	if d.Records == nil {
		return false, nil
	}
	if done, err := d.Records.standing(ctx, org); err != nil || done {
		return false, err
	}
	stands := map[string]map[string]bool{}
	add := func(name string, content []byte) {
		digests, err := valuesOf(content)
		if err != nil {
			return
		}
		if stands[name] == nil {
			stands[name] = map[string]bool{}
		}
		for digest := range digests {
			stands[name][digest] = true
		}
	}
	for _, o := range live {
		if o == nil || o.GetNamespace() != org || PlatformOwned(o) {
			continue
		}
		content, err := Serialize(o)
		if err != nil {
			return false, fmt.Errorf("intent: record the standing Application %s: %w", o.GetName(), err)
		}
		add(o.GetName(), content)
	}
	paths, err := ApplicationFiles(ctx, d, org)
	if err != nil {
		return false, fmt.Errorf("intent: list the standing Applications of %s: %w", org, err)
	}
	for _, path := range paths {
		name, isApplication := applicationOfPath(path)
		if !isApplication {
			continue
		}
		content, _, err := d.Git.Read(ctx, gitwrite.OrgIntent(org), TenantRepo(org), path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("intent: read %s of %s: %w", path, org, err)
		}
		add(name, content)
	}
	// What was pushed after another process wrote the name does not stand.
	if done, err := d.Records.standing(ctx, org); err != nil || done {
		return false, err
	}
	names := make([]string, 0, len(stands))
	for name := range stands {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := d.Records.write(ctx, org, name, nil, stands[name]); err != nil {
			return false, fmt.Errorf("intent: record the standing Application %s of %s: %w", name, org, err)
		}
	}
	return true, d.Records.markStanding(ctx, org)
}

// standing reports whether what stood in org is recorded.
func (a *ApplicationRecords) standing(ctx context.Context, org string) (bool, error) {
	client, err := a.Client()
	if err != nil {
		return false, err
	}
	_, err = client.CoreV1().ConfigMaps(a.Namespace).Get(ctx, validate.StandingRecordName(org), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (a *ApplicationRecords) markStanding(ctx context.Context, org string) error {
	client, err := a.Client()
	if err != nil {
		return err
	}
	err = a.create(ctx, client, &corev1.ConfigMap{ObjectMeta: a.meta(validate.StandingRecordName(org))})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}
