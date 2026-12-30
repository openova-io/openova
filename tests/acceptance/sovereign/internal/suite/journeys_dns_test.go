package suite

import "testing"

// TestAppDNSVerdict holds step J3.5 to ADR-0027 R9: the moved Application has
// a DNS item, so its name must answer with the new Primary's edge addresses
// only; the pass through the shared ingress is gone.
func TestAppDNSVerdict(t *testing.T) {
	regionIPs := map[string][]string{
		"region-a": {"192.0.2.10"},
		"region-b": {"198.51.100.20"},
	}
	cases := []struct {
		name          string
		ans           []string
		ips           map[string][]string
		wantDone      bool
		wantRetry     bool
		wantUndecided bool
	}{
		{name: "the new Primary's address passes", ans: []string{"198.51.100.20"}, ips: regionIPs, wantDone: true},
		{name: "the old Primary's address waits", ans: []string{"192.0.2.10"}, ips: regionIPs, wantRetry: true},
		{name: "both regions wait", ans: []string{"192.0.2.10", "198.51.100.20"}, ips: regionIPs, wantRetry: true},
		{name: "the shared ingress no longer passes", ans: []string{"203.0.113.5"}, ips: regionIPs, wantRetry: true},
		{name: "no answer waits", ans: nil, ips: regionIPs, wantRetry: true},
		{name: "no addresses for the Primary is undecidable", ans: []string{"198.51.100.20"}, ips: map[string][]string{"region-a": {"192.0.2.10"}}, wantUndecided: true},
		{name: "a shared address is undecidable", ans: []string{"192.0.2.10"}, ips: map[string][]string{"region-a": {"192.0.2.10"}, "region-b": {"192.0.2.10"}}, wantUndecided: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			done, retry, err := appDNSVerdict(c.ans, c.ips, "region-b")
			if done != c.wantDone {
				t.Fatalf("done = %v, want %v (retry %q, err %v)", done, c.wantDone, retry, err)
			}
			if (retry != "") != c.wantRetry {
				t.Fatalf("retry = %q, want a reason: %v", retry, c.wantRetry)
			}
			if (err != nil) != c.wantUndecided {
				t.Fatalf("err = %v, want undecidable: %v", err, c.wantUndecided)
			}
		})
	}
}
