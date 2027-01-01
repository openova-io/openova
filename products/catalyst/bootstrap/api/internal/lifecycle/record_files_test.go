package lifecycle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedRecordFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// recordGone is a record that is removed without a fault.
func recordGone([]RemainingFile) error { return nil }

// Without a state nobody knows whether machines stand. The note says so for
// every record that did not end wiped.
func TestRemoveRecordFiles_NoStateIsSaid(t *testing.T) {
	p := Places{Tofu: filepath.Join(t.TempDir(), "absent"), Kubeconfigs: []string{t.TempDir()}}
	if out, note, _ := RemoveRecordFiles(p, "dep-1", false, recordGone); !out.LocalCleaned || !strings.Contains(note, "is not known") {
		t.Errorf("live record without a state: %+v, note %q", out, note)
	}
	if out, note, _ := RemoveRecordFiles(p, "dep-1", true, recordGone); !out.LocalCleaned || note != "" {
		t.Errorf("wiped record without a state: %+v, note %q", out, note)
	}
}

// A state that cannot be read is no proof that no machine stands.
func TestRemoveRecordFiles_UnreadableStateIsSaid(t *testing.T) {
	p := Places{Tofu: t.TempDir()}
	seedRecordFile(t, filepath.Join(p.Tofu, "dep-1~r1", "terraform.tfstate"), "{cut")
	out, note, _ := RemoveRecordFiles(p, "dep-1", true, recordGone)
	if !out.LocalCleaned || !strings.Contains(note, "dep-1~r1") || !strings.Contains(note, "is not known") {
		t.Errorf("got %+v, note %q", out, note)
	}
}

// A place that cannot be listed is named, and never counts as clean.
func TestRemoveRecordFiles_UnreadablePlaceStays(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file")
	seedRecordFile(t, file, "")
	out, _, _ := RemoveRecordFiles(Places{Tofu: file, Kubeconfigs: []string{file}}, "dep-1", true, recordGone)
	if out.LocalCleaned || len(out.Remains) != 2 {
		t.Fatalf("got %+v, want both places named", out)
	}
	for _, r := range out.Remains {
		if !strings.Contains(r.Why, "cannot be read") || strings.Contains(r.Why, file) {
			t.Errorf("reason %q: want the fault without the server's path", r.Why)
		}
	}
}
