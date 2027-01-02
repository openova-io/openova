package orgruntime

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The epoch is one the chart of the bucket takes, and an Organization made again
// has another one.
func TestBackupEpoch(t *testing.T) {
	valid := regexp.MustCompile(`^e[1-9][0-9]*$`)
	seen := map[string]string{}
	for _, id := range []string{"", "a", "b", "0b4e4c1a-0000-4000-8000-000000000001", "0b4e4c1a-0000-4000-8000-000000000002"} {
		e := BackupEpoch(id)
		if !valid.MatchString(e) || len(e) > 17 {
			t.Errorf("identity %q: epoch %q", id, e)
		}
		if before, twice := seen[e]; twice {
			t.Errorf("identities %q and %q share the epoch %s", before, id, e)
		}
		seen[e] = id
		if BackupEpoch(id) != e {
			t.Errorf("identity %q: the epoch is not stable", id)
		}
	}
	// Fixed: a changed rule would leave every standing database without its login.
	if got := BackupPath("acme", "a"); got != "mounted/data/acme/backup/binding-agent-runtime-backup/e222752054364700" {
		t.Errorf("BackupPath = %s", got)
	}
}

// The chart brings the database under this name.
func TestDatabaseIsTheCharts(t *testing.T) {
	raw, err := os.ReadFile("../../../../platform/kagent/chart/templates/organization-postgres.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `$name := "`+Database+`"`) {
		t.Errorf("the chart's database is not %s", Database)
	}
}
