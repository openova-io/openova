package lifecycle

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFinaliseComparesEveryCloudsState: the purge takes the state of every
// cloud, and one the child does not hold would be gone for good. Nothing is
// purged unless the child names each state the parent has, of the same lineage
// and not older.
func TestFinaliseComparesEveryCloudsState(t *testing.T) {
	const both = "?heldState=r1:4:x&heldState=r1/tofu-state/access:2:y"
	for _, row := range []struct {
		name, query, second string
		code                int
		errCode, detail     string
	}{
		{"every state is named", both, "", http.StatusOK, "", ""},
		{"a newer one", "?heldState=r1:9:x&heldState=r1/tofu-state/access:2:y", "", http.StatusOK, "", ""},
		{"an older child names none", "", "", http.StatusConflict, "state-not-held", custID + "~r1 of a further cloud"},
		{"the unit's is not named", "?heldState=r1:4:x", "", http.StatusConflict, "state-not-held", "~r1/tofu-state/access of a further cloud"},
		{"another cloud's is named", "?heldState=r2:4:x&heldState=r1/tofu-state/access:2:y", "", http.StatusConflict, "state-not-held", "may be the only one"},
		{"an older one", "?heldState=r1:3:x&heldState=r1/tofu-state/access:2:y", "", http.StatusConflict, "state-not-held", "lower than the parent's 4"},
		{"another lineage", "?heldState=r1:4:z&heldState=r1/tofu-state/access:2:y", "", http.StatusConflict, "state-not-held", "does not hold the state"},
		{"another lineage of the unit", "?heldState=r1:4:x&heldState=r1/tofu-state/access:2:z", "", http.StatusConflict, "state-not-held", "~r1/tofu-state/access: "},
		{"the parent's cannot be read", both, "{", http.StatusConflict, "state-not-held", "cannot be read"},
		{"not the form", "?heldState=r1:x", "", http.StatusBadRequest, "bad-held-state", ""},
		{"another directory", "?heldState=../other:1:x", "", http.StatusBadRequest, "bad-held-state", ""},
		{"named twice", both + "&heldState=r1:4:x", "", http.StatusBadRequest, "bad-held-state", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := custNew(t)
			dir := filepath.Join(f.p.Tofu, custID+"~r1")
			if row.second == "" {
				row.second = `{"version":4,"serial":4,"lineage":"x"}`
			}
			f.write(filepath.Join(dir, "terraform.tfstate"), row.second)
			f.write(filepath.Join(dir, "tofu-state", "access", "terraform.tfstate"), `{"version":4,"serial":2,"lineage":"y"}`)
			all := len(f.left(custID))
			code, rep, raw := f.do(http.MethodPost, "/api/v1/handover/finalise/"+custID+row.query, f.bearer(), "", custGood)
			if code != row.code || rep.Error != row.errCode || !strings.Contains(raw, row.detail) {
				t.Fatalf("%d %s, want %d %s %q", code, raw, row.code, row.errCode, row.detail)
			}
			_, err := os.Stat(filepath.Join(dir, "terraform.tfstate"))
			if code == http.StatusOK {
				if !os.IsNotExist(err) || len(f.left(custID)) != 0 {
					t.Errorf("released, and left are %v, the second cloud's state: %v", f.left(custID), err)
				}
				return
			}
			if err != nil || len(f.left(custID)) != all {
				t.Errorf("a refused release purged: %v, %d of %d files left", err, len(f.left(custID)), all)
			}
		})
	}
}

func TestFurtherStatesThatCannotBeListed(t *testing.T) {
	root := t.TempDir()
	if got := furtherStateRefusal("", custID, nil); got != "" {
		t.Errorf("not configured: %q", got)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := furtherStateRefusal(file, custID, nil); !strings.Contains(got, "cannot be listed") {
		t.Errorf("no directory: %q", got)
	}
	// A directory without any state has nothing to lose.
	if err := os.MkdirAll(filepath.Join(root, custID+"~r1"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got := furtherStateRefusal(root, custID, nil); got != "" {
		t.Errorf("no state: %q", got)
	}
}
