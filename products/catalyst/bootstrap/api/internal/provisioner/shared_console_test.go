package provisioner

import "testing"

// The adapter that adds up what an installation orders hears that the console
// has a balancer of its own unless the request turns the isolation off.
func TestProviderSpec_SharedConsole(t *testing.T) {
	on, off := true, false
	for name, tc := range map[string]struct {
		isolation *bool
		shared    bool
	}{"not said": {nil, false}, "on": {&on, false}, "off": {&off, true}} {
		r := Request{ConsoleIsolationEnabled: tc.isolation}
		if got := r.providerSpec().SharedConsole; got != tc.shared {
			t.Errorf("isolation %s: SharedConsole %v, want %v", name, got, tc.shared)
		}
	}
}
