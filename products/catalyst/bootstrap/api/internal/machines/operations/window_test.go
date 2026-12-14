package operations

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func testWindow(zone string, freezes []v1alpha1.Freeze, spans ...v1alpha1.WindowSpan) *v1alpha1.MaintenanceWindow {
	return &v1alpha1.MaintenanceWindow{Spec: v1alpha1.MaintenanceWindowSpec{TimeZone: zone, Spans: spans, Freezes: freezes}}
}

func everyDay(start, duration string) v1alpha1.WindowSpan {
	return v1alpha1.WindowSpan{Days: []string{"mo", "tu", "we", "th", "fr", "sa", "su"}, Start: start, Duration: duration}
}

// In Europe/Berlin the clocks go from 02:00 CET to 03:00 CEST on 28 March 2027, the
// last Sunday of March, at 01:00 UTC.
func TestWindowAcrossDaylightSavingAndFreeze(t *testing.T) {
	freeze := []v1alpha1.Freeze{{From: metav1.NewTime(utc("2027-03-29T00:00:00Z")), To: metav1.NewTime(utc("2027-03-31T00:00:00Z")), Reason: "quarter close"}}
	nightly := testWindow("Europe/Berlin", freeze, everyDay("03:00", "2h"))
	sundayGap := testWindow("Europe/Berlin", nil, v1alpha1.WindowSpan{Days: []string{"su"}, Start: "02:30", Duration: "1h"})
	across := testWindow("Europe/Berlin", nil, v1alpha1.WindowSpan{Days: []string{"su"}, Start: "01:00", Duration: "3h"})
	cases := []struct {
		name string
		w    *v1alpha1.MaintenanceWindow
		at   string
		open bool
		next string // empty: no change
	}{
		{"before the change opens at 03:00 CET", nightly, "2027-03-27T01:59:00Z", false, "2027-03-27T02:00:00Z"},
		{"open at 03:00 CET", nightly, "2027-03-27T02:00:00Z", true, "2027-03-27T04:00:00Z"},
		{"closed after the span the day before", nightly, "2027-03-27T04:00:00Z", false, "2027-03-28T01:00:00Z"},
		{"on the day of the change 03:00 is CEST", nightly, "2027-03-28T00:59:00Z", false, "2027-03-28T01:00:00Z"},
		{"open at 03:00 CEST", nightly, "2027-03-28T01:00:00Z", true, "2027-03-28T03:00:00Z"},
		{"closed at 05:00 CEST", nightly, "2027-03-28T03:00:00Z", false, "2027-03-31T01:00:00Z"},
		{"a freeze keeps a span closed", nightly, "2027-03-29T01:30:00Z", false, "2027-03-31T01:00:00Z"},
		{"the freeze ends inside no span", nightly, "2027-03-30T23:59:00Z", false, "2027-03-31T01:00:00Z"},
		{"a start the change skips opens at the change", sundayGap, "2027-03-28T00:30:00Z", false, "2027-03-28T01:00:00Z"},
		{"open from the change", sundayGap, "2027-03-28T01:00:00Z", true, "2027-03-28T02:00:00Z"},
		{"a span across the change lasts elapsed hours", across, "2027-03-28T00:00:00Z", true, "2027-03-28T03:00:00Z"},
		{"the span across the change has closed", across, "2027-03-28T03:00:00Z", false, "2027-04-03T23:00:00Z"},
		{"a span past midnight is open the next day", testWindow("UTC", nil, v1alpha1.WindowSpan{Days: []string{"sa"}, Start: "22:00", Duration: "4h"}), "2027-03-28T01:00:00Z", true, "2027-03-28T02:00:00Z"},
		{"an unknown time zone is closed", testWindow("Mars/Olympus", nil, everyDay("03:00", "2h")), "2027-03-27T02:30:00Z", false, ""},
		{"a frozen year has no change", testWindow("UTC", []v1alpha1.Freeze{{From: metav1.NewTime(utc("2027-01-01T00:00:00Z")), To: metav1.NewTime(utc("2029-01-01T00:00:00Z"))}}, everyDay("03:00", "2h")), "2027-03-27T02:30:00Z", false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			at := utc(c.at)
			if got := IsOpen(c.w, at); got != c.open {
				t.Errorf("IsOpen(%s) = %v, want %v", c.at, got, c.open)
			}
			got := NextChange(c.w, at)
			switch {
			case c.next == "" && !got.IsZero():
				t.Errorf("NextChange(%s) = %s, want none", c.at, got.UTC().Format(time.RFC3339))
			case c.next != "" && !got.Equal(utc(c.next)):
				t.Errorf("NextChange(%s) = %s, want %s", c.at, got.UTC().Format(time.RFC3339), c.next)
			}
			if !got.IsZero() && IsOpen(c.w, got) == c.open {
				t.Errorf("IsOpen(NextChange) = %v, the state does not change", c.open)
			}
		})
	}
}

func TestReadWindowRefusesBadSpans(t *testing.T) {
	for name, w := range map[string]*v1alpha1.MaintenanceWindow{
		"no span":         testWindow("UTC", nil),
		"local zone":      testWindow("Local", nil, everyDay("03:00", "2h")),
		"bad day":         testWindow("UTC", nil, v1alpha1.WindowSpan{Days: []string{"xx"}, Start: "03:00", Duration: "2h"}),
		"bad start":       testWindow("UTC", nil, everyDay("24:00", "2h")),
		"short duration":  testWindow("UTC", nil, everyDay("03:00", "10m")),
		"longer than day": testWindow("UTC", nil, everyDay("03:00", "25h")),
	} {
		if _, err := readWindow(w); err == nil {
			t.Errorf("%s: readWindow accepted the window", name)
		}
	}
}
