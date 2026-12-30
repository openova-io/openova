package cutoverphase

import (
	"errors"
	"reflect"
	"testing"
)

func TestCompleteAddsBothFieldsAndKeepsTheRest(t *testing.T) {
	in := map[string]string{"cutoverFinishedAt": "2026-12-10T00:00:00Z"}
	got := Complete(in)
	want := map[string]string{"cutoverFinishedAt": "2026-12-10T00:00:00Z", "cutoverComplete": "true", "phase": Independent}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Complete = %v, want %v", got, want)
	}
	if len(in) != 1 {
		t.Fatalf("Complete changed its argument: %v", in)
	}
	if got := Complete(nil); !reflect.DeepEqual(got, map[string]string{"cutoverComplete": "true", "phase": Independent}) {
		t.Fatalf("Complete(nil) = %v", got)
	}
}

func TestBackfill(t *testing.T) {
	cases := []struct {
		name      string
		status    map[string]string
		wantWrite map[string]string
		wantAfter map[string]string
	}{
		{"a reverted status gets cutoverComplete and the phase",
			map[string]string{"cutoverComplete": "false", "phase": "HandedOver"},
			map[string]string{"cutoverComplete": "true", "phase": Independent},
			map[string]string{"cutoverComplete": "true", "phase": Independent}},
		{"a complete status without a phase gets the phase only",
			map[string]string{"cutoverComplete": "true"},
			map[string]string{"phase": Independent},
			map[string]string{"cutoverComplete": "true", "phase": Independent}},
		{"a complete status with a phase is left as it is",
			map[string]string{"cutoverComplete": "true", "phase": "HandedOver"},
			nil,
			map[string]string{"cutoverComplete": "true", "phase": "HandedOver"}},
		{"a nil status gets both fields written and does not panic",
			nil,
			map[string]string{"cutoverComplete": "true", "phase": Independent},
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var wrote []map[string]string
			due := Backfill(c.status, func(f map[string]string) error {
				wrote = append(wrote, f)
				return errors.New("the write fails; the status still reads as the ConfigMap will")
			})
			if due != (c.wantWrite != nil) {
				t.Fatalf("Backfill reported %v, want %v", due, c.wantWrite != nil)
			}
			if c.wantWrite == nil && len(wrote) != 0 {
				t.Fatalf("Backfill wrote %v, want no write", wrote)
			}
			if c.wantWrite != nil && (len(wrote) != 1 || !reflect.DeepEqual(wrote[0], c.wantWrite)) {
				t.Fatalf("Backfill wrote %v, want one write of %v", wrote, c.wantWrite)
			}
			if !reflect.DeepEqual(c.status, c.wantAfter) {
				t.Fatalf("status after Backfill = %v, want %v", c.status, c.wantAfter)
			}
		})
	}
}
