package v1alpha1

import "testing"

// networkCIDRMessage is the message of the item rule of networkCIDRs.
const networkCIDRMessage = "each item of spec.networkCIDRs must be a range, /8 or longer for IPv4, that does not overlap 127.0.0.0/8, ::1/128, 169.254.0.0/16 or fe80::/10 (so neither 0.0.0.0/0 nor ::/0)"

// networkCIDRForms are the items the definition's rule and CheckNetworkCIDR
// both judge: refused says the item must be refused.
var networkCIDRForms = []struct {
	cidr    string
	refused bool
}{
	{"0.0.0.0/0", true},
	{"::/0", true},
	{"0.0.0.0/1", true},
	{"10.0.0.0/7", true},
	{"127.0.0.0/8", true},
	{"127.0.0.1/32", true},
	{"::1/128", true},
	{"::/8", true}, // contains ::1
	{"169.254.0.0/16", true},
	{"169.254.169.254/32", true},
	{"169.0.0.0/8", true}, // contains 169.254.0.0/16
	{"fe80::/10", true},
	{"fe80::1/128", true},
	{"8000::/1", true}, // contains fe80::/10
	{"::ffff:10.1.0.0/120", true},
	{"10.0.0.0/8", false},
	{"10.1.0.0/24", false},
	{"10.2.0.10/32", false},
	{"192.0.2.0/24", false},
	{"2001:db8::/32", false},
	{"2001:db8::10/128", false},
}

// TestNetworkCIDRRuleIsTheGoList: the item rule of networkCIDRs in the
// definition is the rule NetworkCIDRRule writes from RefusedNetworkRanges and
// MinIPv4NetworkPrefix, so the definition and the reconciler refuse from one
// list.
func TestNetworkCIDRRuleIsTheGoList(t *testing.T) {
	spec := openAPISchema(t, loadDefinitions(t)["SourceProvider"]).Properties["spec"]
	items := spec.Properties["networkCIDRs"].Items
	if items == nil || items.Schema == nil {
		t.Fatal("networkCIDRs has no item schema")
	}
	rules := items.Schema.XValidations
	if len(rules) != 1 {
		t.Fatalf("item rules of networkCIDRs: %d, want 1", len(rules))
	}
	if got, want := rules[0].Rule, NetworkCIDRRule(); got != want {
		t.Errorf("item rule of networkCIDRs:\n%s\nwant the rule written from the Go list:\n%s", got, want)
	}
	if rules[0].Message != networkCIDRMessage {
		t.Errorf("item rule message %q", rules[0].Message)
	}
}

// TestCheckNetworkCIDR: the Go check the reconciler runs refuses each form the
// definition refuses (TestRulesAcceptAndRefuse runs the same forms through
// the definition) and accepts a normal range.
func TestCheckNetworkCIDR(t *testing.T) {
	for _, f := range networkCIDRForms {
		err := CheckNetworkCIDR(f.cidr)
		if f.refused != (err != nil) {
			t.Errorf("CheckNetworkCIDR(%q) = %v; refused %v", f.cidr, err, f.refused)
		}
	}
	if err := CheckNetworkCIDRs([]string{"10.1.0.0/24", "169.254.169.254/32"}); err == nil {
		t.Error("CheckNetworkCIDRs accepted a list with one refused item")
	}
	if err := CheckNetworkCIDRs([]string{"10.1.0.0/24", "2001:db8::/32"}); err != nil {
		t.Errorf("CheckNetworkCIDRs refused a list of normal ranges: %v", err)
	}
}

// networkCIDRCases are the refusal-table cases of networkCIDRForms.
func networkCIDRCases() []ruleCase {
	cases := make([]ruleCase, 0, len(networkCIDRForms))
	for _, f := range networkCIDRForms {
		c := ruleCase{name: "networkCIDRs item " + f.cidr, kind: "SourceProvider", edits: []edit{set("spec.networkCIDRs", strs("10.1.0.0/24", f.cidr))}}
		if f.refused {
			c.refuse = networkCIDRMessage
		}
		cases = append(cases, c)
	}
	return cases
}
