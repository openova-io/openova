package intent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// A changed or revoked grant ends the sessions of its person, before the
// commit; when that fails the grant stays and the caller may try again.
func TestAChangedOrRevokedGrantEndsThePersonsSessions(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	var ended []string
	var commitsThen []int
	var failure error
	d.EndSessions = func(_ context.Context, person string) error {
		ended, commitsThen = append(ended, person), append(commitsThen, len(commitSummaries(f)))
		return failure
	}
	tier := func(name string) func(*unstructured.Unstructured) error {
		return func(o *unstructured.Unstructured) error {
			return unstructured.SetNestedField(o.Object, "openova:tier-"+name, "spec", "tierRoleRef")
		}
	}
	if _, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "admin"), testUser, gitwrite.ViaAPI); err != nil || len(ended) != 0 {
		t.Fatalf("CreateAccess: %v, ended %q; a new right ends nothing", err, ended)
	}
	if _, err := UpdateAccess(ctx, d, "rbac-alice", tier("admin"), testUser, gitwrite.ViaAPI); err != nil || len(ended) != 0 {
		t.Fatalf("UpdateAccess to the same tier: %v, ended %q; want nothing ended", err, ended)
	}
	before := len(commitSummaries(f))

	failure = errors.New("store down")
	if _, err := UpdateAccess(ctx, d, "rbac-alice", tier("viewer"), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Errorf("UpdateAccess with the record down: %v; want ErrNotReady", err)
	}
	if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Errorf("DeleteAccess with the record down: %v; want ErrNotReady", err)
	}
	if got := len(commitSummaries(f)); got != before {
		t.Fatalf("%d commits with the record down; want none", got-before)
	}

	failure, ended, commitsThen = nil, nil, nil
	if _, err := UpdateAccess(ctx, d, "rbac-alice", tier("viewer"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ended, []string{"alice", "alice"}) || !reflect.DeepEqual(commitsThen, []int{before, before + 1}) {
		t.Errorf("ended %q at commits %v; want alice twice, each before its commit", ended, commitsThen)
	}
}
