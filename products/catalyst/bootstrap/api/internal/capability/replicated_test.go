package capability

import (
	"strings"
	"testing"
)

// A part of the replicated bucket is a bucket's, is no backup, and comes from the store in the cluster alone.
func TestCheckReplicated(t *testing.T) {
	for _, tc := range []struct {
		name, implementation, want string
		req                        Requirement
	}{
		{"an entry without it", "bp-postgres", "", Requirement{Capability: "postgres", Alias: "db"}},
		{"before an implementation is resolved", "", "", Requirement{Capability: "object-storage", Alias: "media", Replicated: true}},
		{"the store in the cluster", "bp-object-bucket", "", Requirement{Capability: "object-storage", Alias: "media", Replicated: true}},
		{"a bucket of the cloud", "bp-object-bucket-managed", "choose bp-object-bucket", Requirement{Capability: "object-storage", Alias: "media", Replicated: true}},
		{"another kind", "", "only object-storage does", Requirement{Capability: "postgres", Alias: "db", Replicated: true}},
		{"a backup", "", "has a bucket of its own", Requirement{Capability: "object-storage", Alias: "backup", BackupOf: "shop-db", Replicated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.CheckReplicated(tc.implementation)
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
