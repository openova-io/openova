package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// row is one row of the report with every key that summarise writes.
func row(src, srcKind, srcApp, srcLabels, dir, dst, dstKind, dstLabels string, cross bool, port int, proto string, count int) string {
	return fmt.Sprintf(`{"source":"%s","sourceKind":"%s","sourceApp":"%s","sourceLabels":"%s","direction":"%s","destination":"%s","destinationKind":"%s","destinationLabels":"%s","crossRegion":%t,"port":%d,"protocol":"%s","count":%d}`,
		src, srcKind, srcApp, srcLabels, dir, dst, dstKind, dstLabels, cross, port, proto, count)
}

// baseRows is a report with one row of each verdict; the comment of each row
// says, counted by hand, how compare judges it against the policies below.
func baseRows() []string {
	return []string{
		// admitted by allow-alloy specs[0] egress[1], its first selector
		row("alloy", "namespace", "alloy", "app=collector", "egress", "loki", "namespace", "app=loki", false, 3100, "TCP", 3),
		// admitted by the same rule, its second selector (it names the cluster key)
		row("alloy", "namespace", "alloy", "app=collector", "egress", "loki", "namespace", "app=loki", true, 3100, "TCP", 1),
		// admitted by allow-loki spec ingress[1]
		row("alloy", "namespace", "alloy", "app=collector", "ingress", "loki", "namespace", "app=loki", false, 3100, "TCP", 1),
		// admitted by baseline-default-deny egress[0], the DNS rule
		row("alloy", "namespace", "alloy", "app=collector", "egress", "kube-system", "namespace", "k8s-app=kube-dns", false, 53, "UDP", 5),
		// denied as intended: line 2 of intended-denials.yaml
		row("loki", "namespace", "", "", "egress", "stats.grafana.org", "dns", "", false, 443, "TCP", 2),
		// denied as dialed: line 6 of policy-dials.yaml
		row("loki", "namespace", "loki", "app=loki", "egress", "openbao", "namespace", "app.kubernetes.io/name=openbao", false, 8200, "TCP", 2),
		// a session pod: left to the session fence
		row("alloy", "namespace", "alloy", "access.openova.io/session=s1,app=collector", "egress", "openbao", "namespace", "app.kubernetes.io/name=openbao", false, 8200, "TCP", 1),
		// outside: velero is not under default deny
		row("velero", "namespace", "velero", "", "egress", "backup.example.net", "dns", "", false, 443, "TCP", 1),
		row("world", "entity", "", "", "ingress", "velero", "namespace", "", false, 8, "ICMPv4", 1),
	}
}

// The policies as yq -o=json -I=0 writes them from the chart's render: loki and
// alloy under default deny; allow-alloy in the specs form, with the k8s: prefix
// in its own selector.
const (
	polBaseline = `{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"baseline-default-deny"},"spec":{"description":"every namespace under default deny","endpointSelector":{"matchExpressions":[{"key":"io.kubernetes.pod.namespace","operator":"In","values":["loki","alloy"]}]},"ingress":[{}],"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"kube-system","k8s-app":"kube-dns"}}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]}]}}`
	polMetadata = `{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"baseline-deny-metadata"},"spec":{"endpointSelector":{"matchExpressions":[{"key":"network.openova.io/metadata-access","operator":"NotIn","values":["true"]}]},"enableDefaultDeny":{"ingress":false,"egress":false},"egressDeny":[{"toCIDR":["169.254.169.254/32"]}]}}`
	polLoki     = `{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"allow-loki"},"spec":{"endpointSelector":{"matchLabels":{"io.kubernetes.pod.namespace":"loki"},"matchExpressions":[{"key":"access.openova.io/session","operator":"DoesNotExist"}]},"ingress":[{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}}]},{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}],"toPorts":[{"ports":[{"port":"3100","protocol":"TCP"}]}]}],"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}}]}]}}`
	polAlloy    = `{"apiVersion":"cilium.io/v2","kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"allow-alloy"},"specs":[{"endpointSelector":{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"alloy"},"matchExpressions":[{"key":"access.openova.io/session","operator":"DoesNotExist"}]},"ingress":[{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}]}],"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}]},{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}},{"matchLabels":{"io.kubernetes.pod.namespace":"loki"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}],"toPorts":[{"ports":[{"port":"3100","protocol":"TCP"}]}]},{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"openbao"}}],"toPorts":[{"ports":[{"port":"8200","protocol":"TCP"}]}]}]}]}`
)

// dialsText: the allow dial is on line 4, the deny dial on line 6; line 5 is a
// comment that holds the deny dial's name and is never its line.
const dialsText = `# policy dials of the test
{"schema": "openova.io/policy-dials/v1",
 "dials": [
  {"name": "alloy-to-openbao", "from": {"namespace": "alloy"}, "to": {"namespace": "openbao", "service": "openbao", "port": 8200}, "expect": "allow"},
  # was {"name": "loki-to-openbao", ...} (a comment, never the row's line)
  {"name": "loki-to-openbao", "from": {"namespace": "loki"}, "to": {"namespace": "openbao", "service": "openbao", "port": 8200}, "expect": "deny"}
 ]}
`

// denialsText: line 3 names an ICMP row, which a row of the file never names.
const denialsText = `# rows the run is meant to deny
- {namespace: loki, direction: egress, peer: stats.grafana.org, port: "80, 443", reason: "usage reporting is off"}
- {namespace: loki, direction: ingress, peer: world, port: 8, reason: an ICMP row is never named}

`

type fixture struct {
	rows                     []string
	after                    string // text after the report's array
	policies, dials, denials string
}

func baseFixture() fixture {
	return fixture{rows: baseRows(), policies: lines([]string{polBaseline, polMetadata, polLoki, polAlloy}), dials: dialsText, denials: denialsText}
}

// compareArgs writes the four inputs into dir and returns the arguments of run.
func compareArgs(t *testing.T, dir string, f fixture) []string {
	t.Helper()
	report := "[\n  " + strings.Join(f.rows, ",\n  ") + "\n]\n" + f.after
	return []string{"compare",
		"-report", write(t, dir, "flows.json", report),
		"-policies", write(t, dir, "policies.json", f.policies),
		"-dials", write(t, dir, "policy-dials.yaml", f.dials),
		"-denials", write(t, dir, "intended-denials.yaml", f.denials)}
}

// swap replaces old, which must occur exactly once in s, so a case differs
// from the passing fixture in that one place.
func swap(t *testing.T, s, old, new string) string {
	t.Helper()
	if n := strings.Count(s, old); n != 1 {
		t.Fatalf("%q occurs %d times in the fixture, want 1", old, n)
	}
	return strings.Replace(s, old, new, 1)
}

const (
	outIntended  = "denied as intended: egress namespace loki -> dns stats.grafana.org TCP/443, 2 flows: intended-denials.yaml:2\n"
	outDialed    = "denied as dialed: egress namespace loki [app=loki] -> namespace openbao [app.kubernetes.io/name=openbao] TCP/8200, 2 flows: policy-dials.yaml:6 loki-to-openbao\n"
	outAllowDial = "dialed: allow-alloy specs[0] egress[2]: policy-dials.yaml:4 alloy-to-openbao\n"
	rows9        = "compare: 9 rows: 4 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 0 unadmitted\n"
	rows10gap    = "compare: 10 rows: 4 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 1 unadmitted\n"
	rules7       = "compare: 7 rules of 2 allow policies: 2 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 0 unexercised\n"
	gapPrefix    = "summarise-audit-flows compare: "
	namesNone    = ": no rule admits it, and no row of intended-denials.yaml and no deny dial of policy-dials.yaml names it\n"
	// the rule allow-loki spec egress[1] that two cases add
	emptyRuleOld = `"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}}]}]`
	emptyRuleNew = `"egress":[{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}}]},{}]`
	// the rule allow-alloy specs[0] egress[3] that two cases add
	metadataOld = `{"port":"8200","protocol":"TCP"}]}]}]`
	metadataNew = `{"port":"8200","protocol":"TCP"}]}]},{"toCIDR":["169.254.169.254/32"],"toPorts":[{"ports":[{"port":"80","protocol":"TCP"}]}]}]`
	// allow-loki gains specs beside its spec: one egress rule, specs[0] egress[0]
	lokiSpecs = `"specs":[{"endpointSelector":{"matchLabels":{"io.kubernetes.pod.namespace":"loki"}},"egress":[{"toCIDR":["203.0.113.0/24"],"toPorts":[{"ports":[{"port":"9000","protocol":"TCP"}]}]}]}]`
	// allow-loki spec ingress[1] gains a second selector that names the cluster key
	alloyPeerOld = `{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}],"toPorts"`
	alloyPeerNew = `{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}},{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}],"toPorts"`
	rows10ok     = "compare: 10 rows: 5 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 0 unadmitted\n"
)

// ingress9000 is an ingress row from alloy to a port of loki that no rule admits.
var ingress9000 = row("alloy", "namespace", "alloy", "app=collector", "ingress", "loki", "namespace", "app=loki", false, 9000, "TCP", 1)

// TestCompare: the verdict of compare on the fixture, and on each change of
// it that opens or closes a gap. Every expected line is counted by hand from
// the rows and the policies above.
func TestCompare(t *testing.T) {
	address := row("alloy", "namespace", "alloy", "app=collector", "egress", "203.0.113.10", "address", "", false, 9000, "TCP", 1)
	for _, c := range []struct {
		name           string
		change         func(t *testing.T, f *fixture)
		code           int
		stdout, stderr string
	}{
		{"every row and rule accounted for", func(*testing.T, *fixture) {}, 0,
			outIntended + outDialed + outAllowDial + rows9 + rules7, ""},
		{"a flow no rule admits and nothing names", func(t *testing.T, f *fixture) { f.rows = append(f.rows, address) }, 1,
			outIntended + outDialed + outAllowDial + rows10gap + rules7,
			gapPrefix + "unadmitted: egress namespace alloy [app=collector] -> address 203.0.113.10 TCP/9000, 1 flows" + namesNone},
		{"a selector without the cluster key admits no peer of the other region", func(t *testing.T, f *fixture) {
			f.policies = swap(t, f.policies, `,{"matchLabels":{"io.kubernetes.pod.namespace":"loki"},"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}]}`, "")
		}, 1,
			outIntended + outDialed + outAllowDial +
				"compare: 9 rows: 3 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 1 unadmitted\n" + rules7,
			gapPrefix + "unadmitted: egress namespace alloy [app=collector] -> namespace loki [app=loki] (other region) TCP/3100, 1 flows" + namesNone},
		{"a rule no row and no allow dial exercises", func(t *testing.T, f *fixture) {
			f.dials = swap(t, f.dials, `  {"name": "alloy-to-openbao", "from": {"namespace": "alloy"}, "to": {"namespace": "openbao", "service": "openbao", "port": 8200}, "expect": "allow"},`,
				"  # the allow dial of alloy is left out")
		}, 1,
			outIntended + outDialed + rows9 +
				"compare: 7 rules of 2 allow policies: 2 exercised by a row, 0 by an allow dial, 4 of the chart's same-namespace helper left out, 1 unexercised\n",
			gapPrefix + `unexercised: allow-alloy specs[0] egress[2] {"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"openbao"}}],"toPorts":[{"ports":[{"port":"8200","protocol":"TCP"}]}]}: no row of the report and no allow dial of policy-dials.yaml is admitted by it` + "\n"},
		{"an ICMP row is never named by intended-denials.yaml", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, row("world", "entity", "", "", "ingress", "loki", "namespace", "app=loki", false, 8, "ICMPv4", 1))
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap + rules7,
			gapPrefix + "unadmitted: ingress entity world -> namespace loki [app=loki] ICMPv4/8, 1 flows" + namesNone},
		{"a port intended-denials.yaml does not name", func(t *testing.T, f *fixture) { f.rows[4] = swap(t, f.rows[4], `"port":443`, `"port":8443`) }, 1,
			outDialed + outAllowDial +
				"compare: 9 rows: 4 admitted, 0 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 1 unadmitted\n" + rules7,
			gapPrefix + "unadmitted: egress namespace loki -> dns stats.grafana.org TCP/8443, 2 flows" + namesNone},
		{"a deny dial whose labels the source lacks", func(t *testing.T, f *fixture) {
			f.dials = swap(t, f.dials, `"from": {"namespace": "loki"}`, `"from": {"namespace": "loki", "labels": {"app": "gateway"}}`)
		}, 1,
			outIntended + outAllowDial +
				"compare: 9 rows: 4 admitted, 1 denied as intended, 0 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 1 unadmitted\n" + rules7,
			gapPrefix + "unadmitted: egress namespace loki [app=loki] -> namespace openbao [app.kubernetes.io/name=openbao] TCP/8200, 2 flows" + namesNone},
		{"a rule that admits nothing", func(t *testing.T, f *fixture) { f.policies = swap(t, f.policies, emptyRuleOld, emptyRuleNew) }, 1,
			outIntended + outDialed + outAllowDial + rows9 +
				"compare: 8 rules of 2 allow policies: 2 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 1 unexercised\n",
			gapPrefix + "unexercised: allow-loki spec egress[1] {}: the rule admits nothing\n"},
		{"both gaps", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, address)
			f.policies = swap(t, f.policies, emptyRuleOld, emptyRuleNew)
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap +
				"compare: 8 rules of 2 allow policies: 2 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 1 unexercised\n",
			gapPrefix + "unadmitted: egress namespace alloy [app=collector] -> address 203.0.113.10 TCP/9000, 1 flows" + namesNone +
				gapPrefix + "unexercised: allow-loki spec egress[1] {}: the rule admits nothing\n"},
		{"a deny rule wins over an allow rule", func(t *testing.T, f *fixture) {
			f.policies = swap(t, f.policies, metadataOld, metadataNew)
			f.rows = append(f.rows, row("alloy", "namespace", "alloy", "app=collector", "egress", "169.254.169.254", "address", "", false, 80, "TCP", 1))
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap +
				"compare: 8 rules of 2 allow policies: 3 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 0 unexercised\n",
			gapPrefix + "unadmitted: egress namespace alloy [app=collector] -> address 169.254.169.254 TCP/80, 1 flows" + namesNone},
		{"a deny rule whose selector leaves the pod out", func(t *testing.T, f *fixture) {
			f.policies = swap(t, f.policies, metadataOld, metadataNew)
			f.rows = append(f.rows, row("alloy", "namespace", "alloy", "app=collector,network.openova.io/metadata-access=true", "egress", "169.254.169.254", "address", "", false, 80, "TCP", 1))
		}, 0,
			outIntended + outDialed + outAllowDial +
				"compare: 10 rows: 5 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 0 unadmitted\n" +
				"compare: 8 rules of 2 allow policies: 3 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 0 unexercised\n", ""},
		{"a policy with both spec and specs: a rule of specs admits a row", func(t *testing.T, f *fixture) {
			f.policies = swap(t, f.policies, emptyRuleOld+"}", emptyRuleOld+"},"+lokiSpecs)
			f.rows = append(f.rows, row("loki", "namespace", "loki", "app=loki", "egress", "203.0.113.20", "address", "", false, 9000, "TCP", 1))
		}, 0,
			outIntended + outDialed + outAllowDial +
				"compare: 10 rows: 5 admitted, 1 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 0 unadmitted\n" +
				"compare: 8 rules of 2 allow policies: 3 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 0 unexercised\n", ""},
		{"a policy with both spec and specs: a rule of specs is read and judged", func(t *testing.T, f *fixture) {
			f.policies = swap(t, f.policies, emptyRuleOld+"}", emptyRuleOld+"},"+lokiSpecs)
		}, 1,
			outIntended + outDialed + outAllowDial + rows9 +
				"compare: 8 rules of 2 allow policies: 2 exercised by a row, 1 by an allow dial, 4 of the chart's same-namespace helper left out, 1 unexercised\n",
			gapPrefix + `unexercised: allow-loki specs[0] egress[0] {"toCIDR":["203.0.113.0/24"],"toPorts":[{"ports":[{"port":"9000","protocol":"TCP"}]}]}: no row of the report and no allow dial of policy-dials.yaml is admitted by it` + "\n"},
		{"an ingress row from the other region: a selector without the cluster key does not admit it", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, row("alloy", "namespace", "alloy", "app=collector", "ingress", "loki", "namespace", "app=loki", true, 3100, "TCP", 1))
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap + rules7,
			gapPrefix + "unadmitted: ingress namespace alloy [app=collector] -> namespace loki [app=loki] (other region) TCP/3100, 1 flows" + namesNone},
		{"an ingress row from the other region: a selector with the cluster key admits it", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, row("alloy", "namespace", "alloy", "app=collector", "ingress", "loki", "namespace", "app=loki", true, 3100, "TCP", 1))
			f.policies = swap(t, f.policies, alloyPeerOld, alloyPeerNew)
		}, 0,
			outIntended + outDialed + outAllowDial + rows10ok + rules7, ""},
		{"an intended denial names the source of an ingress row as the report writes it", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, ingress9000)
			f.denials += `- {namespace: loki, direction: ingress, peer: alloy, port: 9000, reason: "a port loki does not serve to alloy"}` + "\n"
		}, 0,
			outIntended + outDialed +
				"denied as intended: ingress namespace alloy [app=collector] -> namespace loki [app=loki] TCP/9000, 1 flows: intended-denials.yaml:5\n" + outAllowDial +
				"compare: 10 rows: 4 admitted, 2 denied as intended, 1 denied as dialed, 2 outside the 2 namespaces under default deny, 1 left to the session fence, 0 unadmitted\n" + rules7, ""},
		{"an intended denial whose peer is not written as the report writes it names no row", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, ingress9000)
			f.denials += `- {namespace: loki, direction: ingress, peer: the namespace alloy, port: 9000, reason: "a port loki does not serve to alloy"}` + "\n"
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap + rules7,
			gapPrefix + "unadmitted: ingress namespace alloy [app=collector] -> namespace loki [app=loki] TCP/9000, 1 flows" + namesNone},
		{"an intended denial of the other direction names no row", func(t *testing.T, f *fixture) {
			f.rows = append(f.rows, ingress9000)
			f.denials += `- {namespace: loki, direction: egress, peer: alloy, port: 9000, reason: "a port loki does not serve to alloy"}` + "\n"
		}, 1,
			outIntended + outDialed + outAllowDial + rows10gap + rules7,
			gapPrefix + "unadmitted: ingress namespace alloy [app=collector] -> namespace loki [app=loki] TCP/9000, 1 flows" + namesNone},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := baseFixture()
			c.change(t, &f)
			var stdout, stderr bytes.Buffer
			code := run(compareArgs(t, t.TempDir(), f), &stdout, &stderr)
			if code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
			if stdout.String() != c.stdout {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout.String(), c.stdout)
			}
			if stderr.String() != c.stderr {
				t.Errorf("stderr:\n%s\nwant:\n%s", stderr.String(), c.stderr)
			}
		})
	}
}

// TestCompareRefusals: each input compare cannot judge is refused with exit 2,
// the file and the reason, and no verdict. Each case differs from the passing
// fixture of TestCompare in one place (swap holds that place unique).
func TestCompareRefusals(t *testing.T) {
	const (
		report   = "flows.json"
		policies = "policies.json"
		dials    = "policy-dials.yaml"
		denials  = "intended-denials.yaml"
	)
	first := func(old, new string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) { f.rows[0] = swap(t, f.rows[0], old, new) }
	}
	pol := func(old, new string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) { f.policies = swap(t, f.policies, old, new) }
	}
	dial := func(old, new string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) { f.dials = swap(t, f.dials, old, new) }
	}
	denial := func(old, new string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) { f.denials = swap(t, f.denials, old, new) }
	}
	for _, c := range []struct {
		name   string
		change func(t *testing.T, f *fixture)
		file   string
		cause  string
	}{
		{"a report without a row", func(t *testing.T, f *fixture) { f.rows = nil }, report,
			"the report holds no row: a run that recorded nothing is never a pass"},
		{"two documents", func(t *testing.T, f *fixture) { f.after = "[]\n" }, report, "more than one JSON document"},
		{"a missing key", first(`"sourceLabels":"app=collector",`, ""), report,
			"row 1: no key sourceLabels (a key the report leaves out is never read as empty)"},
		{"a null key", first(`"sourceLabels":"app=collector"`, `"sourceLabels":null`), report,
			"row 1: key sourceLabels is null (a null is never read as empty)"},
		{"an unknown key", first(`"count":3}`, `"count":3,"zone":"a"}`), report, `row 1: json: unknown field "zone"`},
		{"a direction", first(`"direction":"egress"`, `"direction":"both"`), report, `row 1: direction "both", not ingress or egress`},
		{"a source kind", first(`"sourceKind":"namespace"`, `"sourceKind":"pod"`), report, `row 1: sourceKind "pod", not namespace or entity`},
		{"a protocol", first(`"protocol":"TCP"`, `"protocol":"tcp"`), report, `row 1: protocol "tcp", not TCP, UDP, SCTP, ICMPv4 or ICMPv6`},
		{"no flow", first(`"count":3`, `"count":0`), report, "row 1: count 0: a row stands for at least one flow"},
		{"an address that is a name", first(`"destination":"loki","destinationKind":"namespace","destinationLabels":"app=loki"`,
			`"destination":"backup.example.net","destinationKind":"address","destinationLabels":""`), report,
			`row 1: destination "backup.example.net" of kind address is not an address`},
		{"a label without a value", first(`"sourceLabels":"app=collector"`, `"sourceLabels":"app"`), report, `row 1: sourceLabels: "app" is not key=value`},
		{"a label twice", first(`"sourceLabels":"app=collector"`, `"sourceLabels":"app=collector,app=x"`), report, "row 1: sourceLabels: label app twice"},

		{"an object of another kind", func(t *testing.T, f *fixture) {
			f.policies = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"np-function-test"}}` + "\n" + f.policies
		}, policies, `object 1: kind "Pod", not CiliumClusterwideNetworkPolicy: select the policies with yq 'select(.kind == "CiliumClusterwideNetworkPolicy")'`},
		{"a policy twice", func(t *testing.T, f *fixture) { f.policies += polLoki + "\n" }, policies, `object 5: no name, or the name "allow-loki" twice`},
		{"a field compare does not know", pol(metadataOld, `{"port":"8200","protocol":"TCP"}]}],"toServices":[{"k8sService":{"serviceName":"openbao","namespace":"openbao"}}]}]`), policies,
			`allow-alloy specs[0]: json: unknown field "toServices"`},
		{"a named port", pol(`"port":"8200"`, `"port":"http"`), policies,
			`allow-alloy specs[0]: egress[2]: port "http" is not a number from 0 to 65535 (a named port cannot be judged)`},
		{"an entity Cilium does not know", pol(`{"toCIDR":["169.254.169.254/32"]}`, `{"toEntities":["internet"]}`), policies,
			`baseline-deny-metadata spec: egressDeny[0]: entity "internet", not one of all, world, world-ipv4, world-ipv6, cluster, host, remote-node, kube-apiserver, ingress, health, init, unmanaged`},
		{"an ingress rule with a to-peer", pol(`{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}],"toPorts"`,
			`{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}],"toEntities":["world"],"toPorts"`), policies,
			"allow-loki spec: ingress[1]: an ingress rule with a to-peer"},
		{"an operator", pol(`"operator":"In"`, `"operator":"in"`), policies,
			`baseline-default-deny spec: endpointSelector: io.kubernetes.pod.namespace: operator "in", not In, NotIn, Exists or DoesNotExist`},
		{"no endpoint selector", pol(`"spec":{"endpointSelector":{"matchLabels":{"io.kubernetes.pod.namespace":"loki"},"matchExpressions":[{"key":"access.openova.io/session","operator":"DoesNotExist"}]},`, `"spec":{`), policies,
			"allow-loki spec: no endpointSelector"},
		{"neither spec nor specs", pol(`{"name":"allow-loki"},"spec":`, `{"name":"allow-loki"},"spek":`), policies, "allow-loki has neither spec nor specs"},
		{"no baseline", pol(polBaseline+"\n", ""), policies,
			"no policy baseline-default-deny with an In expression of io.kubernetes.pod.namespace: the namespaces under default deny are unknown"},
		{"no allow policy", func(t *testing.T, f *fixture) {
			f.policies = swap(t, swap(t, f.policies, polLoki+"\n", ""), polAlloy+"\n", "")
		}, policies, "no policy allow-<namespace>"},

		{"a schema", dial(`policy-dials/v1"`, `policy-dials/v0"`), dials, `schema "openova.io/policy-dials/v0", not openova.io/policy-dials/v1`},
		{"a table without a row", func(t *testing.T, f *fixture) {
			f.dials = `{"schema": "openova.io/policy-dials/v1", "dials": []}` + "\n"
		}, dials,
			"the table holds no row"},
		{"a dial name twice", dial(`"name": "loki-to-openbao", "from"`, `"name": "alloy-to-openbao", "from"`), dials,
			`row 2: no name, or the name "alloy-to-openbao" twice`},
		{"an expectation", dial(`"expect": "deny"`, `"expect": "maybe"`), dials, `loki-to-openbao: expect "maybe", not allow or deny`},
		{"a port", dial(`"port": 8200}, "expect": "deny"`, `"port": 0}, "expect": "deny"`), dials, "loki-to-openbao: port 0 is not from 1 to 65535"},
		{"a target without a service", dial(`"service": "openbao", "port": 8200}, "expect": "deny"`, `"port": 8200}, "expect": "deny"`), dials,
			"loki-to-openbao: a target names an address, or a namespace and a service"},
		{"a target with an address and a service", dial(`"service": "openbao", "port": 8200}, "expect": "allow"`, `"service": "openbao", "address": "10.0.0.1", "port": 8200}, "expect": "allow"`), dials,
			"alloy-to-openbao: a target names an address or a service, never both"},
		{"a dial field compare does not know", dial(`"expect": "deny"}`, `"expect": "deny", "protocol": "UDP"}`), dials, `json: unknown field "protocol"`},

		{"a file of comments", func(t *testing.T, f *fixture) { f.denials = "# nothing is denied\n\n" }, denials, "the file holds no row"},
		{"a key", denial(`- {namespace: loki, direction: egress`, `- {namespaces: loki, direction: egress`), denials,
			`line 2: key "namespaces", not namespace, direction, peer, port or reason`},
		{"a key twice", denial(`port: 8,`, `port: 8, port: 9,`), denials, "line 3: key port twice"},
		{"no reason", denial(`, reason: "usage reporting is off"}`, `}`), denials, "line 2: a row needs namespace, direction, peer, port and reason"},
		{"an empty value", denial(`peer: stats.grafana.org`, `peer: ""`), denials, "line 2: peer: empty"},
		{"a denial direction", denial(`direction: egress`, `direction: out`), denials, `line 2: direction "out", not ingress or egress`},
		{"a line that is not a row", denial(`- {namespace: loki, direction: ingress`, `{namespace: loki, direction: ingress`), denials,
			"line 3: a row is - {namespace: ..., direction: ..., peer: ..., port: ..., reason: ...}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := baseFixture()
			c.change(t, &f)
			dir := t.TempDir()
			var stdout, stderr bytes.Buffer
			code := run(compareArgs(t, dir, f), &stdout, &stderr)
			if code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if stdout.String() != "" {
				t.Errorf("a refused input printed a verdict:\n%s", stdout.String())
			}
			if want := gapPrefix + filepath.Join(dir, c.file) + ": " + c.cause + "\n"; stderr.String() != want {
				t.Errorf("stderr:\n%s\nwant:\n%s", stderr.String(), want)
			}
		})
	}
}

// TestCompareUsage: compare needs its four files and nothing else.
func TestCompareUsage(t *testing.T) {
	const usage = "usage: summarise-audit-flows compare -report O -policies P -dials D -denials I\n"
	dir := t.TempDir()
	args := compareArgs(t, dir, baseFixture())
	absent := filepath.Join(dir, "absent.json")
	for _, c := range []struct {
		name   string
		args   []string
		stderr string
	}{
		{"no -denials", args[:len(args)-2], usage},
		{"an argument after the flags", append(append([]string(nil), args...), "flows.json"), usage},
		{"a report that is not there", append([]string{"compare", "-report", absent}, args[3:]...),
			gapPrefix + absent + ": open " + absent + ": no such file or directory\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(c.args, &stdout, &stderr); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if stdout.String() != "" || stderr.String() != c.stderr {
				t.Errorf("stdout %q, stderr %q, want stderr %q", stdout.String(), stderr.String(), c.stderr)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	if code := run(append([]string{"compare", "-strict"}, args[1:]...), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "flag provided but not defined: -strict") {
		t.Errorf("an unknown flag: exit %d, stderr %q", code, stderr.String())
	}
}

// TestCompareTheReportOfSummarise: the report summarise writes from the flows
// of TestReport is read by compare: its 3 rows of alloy and loki are admitted
// and its 4 rows of velero and reloader are outside.
func TestCompareTheReportOfSummarise(t *testing.T) {
	dir := t.TempDir()
	a := write(t, dir, "raw-a.json", lines(regionA))
	b := write(t, dir, "raw-b.json", lines(regionB))
	ns := write(t, dir, "namespaces.txt", "alloy\nloki\n\nvelero\nreloader\n")
	nodes := write(t, dir, "nodes.txt", "w1\nw2\n")
	report := filepath.Join(dir, "flows.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-namespaces", ns, "-nodes", nodes, "-out", report, a, b}, &stdout, &stderr); code != 0 {
		t.Fatalf("summarise: exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
	f := baseFixture()
	args := []string{"compare", "-report", report,
		"-policies", write(t, dir, "policies.json", f.policies),
		"-dials", write(t, dir, "policy-dials.yaml", f.dials),
		"-denials", write(t, dir, "intended-denials.yaml", f.denials)}
	stdout.Reset()
	stderr.Reset()
	if code := run(args, &stdout, &stderr); code != 0 {
		t.Errorf("compare: exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
	want := outAllowDial +
		"compare: 7 rows: 3 admitted, 0 denied as intended, 0 denied as dialed, 4 outside the 2 namespaces under default deny, 0 left to the session fence, 0 unadmitted\n" + rules7
	if stdout.String() != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", stdout.String(), want)
	}
}

// TestTheTablesOfTheRepository: compare reads the dial table and the intended
// denials of the repository, every row of each, at the line that holds it.
func TestTheTablesOfTheRepository(t *testing.T) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(string(top))

	dialsPath := filepath.Join(root, "tests", "acceptance", "sovereign", "policy-dials.yaml")
	text, err := os.ReadFile(dialsPath) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	dialLines := strings.Split(string(text), "\n")
	names, denies := 0, 0
	for _, l := range dialLines {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		if strings.Contains(l, `"name": "`) {
			names++
		}
		if strings.Contains(l, `"expect": "deny"`) {
			denies++
		}
	}
	if names == 0 || denies == 0 {
		t.Fatalf("%s: %d rows, %d deny rows counted in the text: the table moved or changed its form", dialsPath, names, denies)
	}
	dials, err := readDials(dialsPath)
	if err != nil {
		t.Fatal(err)
	}
	gotDenies := 0
	for _, d := range dials {
		if d.Expect == "deny" {
			gotDenies++
		}
		if !strings.Contains(dialLines[d.line-1], `"name": "`+d.Name+`"`) {
			t.Errorf("%s: line %d does not hold the row %s: %s", dialsPath, d.line, d.Name, dialLines[d.line-1])
		}
	}
	if len(dials) != names || gotDenies != denies {
		t.Errorf("%s: read %d rows, %d of them deny; the text holds %d rows, %d deny", dialsPath, len(dials), gotDenies, names, denies)
	}

	denialsPath := filepath.Join(root, "platform", "network-policies", "audit", "intended-denials.yaml")
	text, err = os.ReadFile(denialsPath) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	denialLines := strings.Split(string(text), "\n")
	rowsInText := 0
	for _, l := range denialLines {
		if strings.HasPrefix(strings.TrimSpace(l), "- {") {
			rowsInText++
		}
	}
	if rowsInText == 0 {
		t.Fatalf("%s: no row counted in the text: the file moved or changed its form", denialsPath)
	}
	denials, err := readDenials(denialsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(denials) != rowsInText {
		t.Errorf("%s: read %d rows, the text holds %d", denialsPath, len(denials), rowsInText)
	}
	var loki []denialRow
	for _, d := range denials {
		if l := denialLines[d.line-1]; !strings.Contains(l, "peer: "+d.peer+",") && !strings.Contains(l, `peer: "`+d.peer+`",`) {
			t.Errorf("%s: line %d does not hold the row of %s: %s", denialsPath, d.line, d.peer, denialLines[d.line-1])
		}
		if d.namespace == "loki" && d.peer == "stats.grafana.org" {
			loki = append(loki, d)
		}
	}
	if len(loki) != 1 || loki[0].direction != "egress" || loki[0].port != "443" {
		t.Errorf("%s: the rows of loki to stats.grafana.org: %+v, want one, egress on 443", denialsPath, loki)
	}
}

// TestRuleAdmits: a rule admits a flow as Cilium judges it, by port and peer.
func TestRuleAdmits(t *testing.T) {
	pod := func(ns, cluster string) flowEnd {
		return flowEnd{kind: "pod", name: ns, labels: map[string]string{nsKey: ns, clusterKey: cluster}}
	}
	dns := func(n string) flowEnd { return flowEnd{kind: "dns", name: n} }
	addr := func(n string) flowEnd { return flowEnd{kind: "address", name: n} }
	entity := func(n string) flowEnd { return flowEnd{kind: "entity", name: n} }
	const (
		grafana = `{"toFQDNs":[{"matchName":"stats.grafana.org"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}`
		deep    = `{"toFQDNs":[{"matchPattern":"**.example.net"}]}`
		shallow = `{"toFQDNs":[{"matchPattern":"*.example.net"}]}`
		world   = `{"toEntities":["world"]}`
		cluster = `{"toEntities":["cluster"]}`
		cidr    = `{"toCIDR":["10.0.0.0/8"]}`
		cidrSet = `{"toCIDRSet":[{"cidr":"203.0.113.10/32"}]}`
		ranged  = `{"toPorts":[{"ports":[{"port":"8000","endPort":8999,"protocol":"TCP"}]}]}`
		anyPort = `{"toPorts":[{"ports":[{"port":"0","protocol":"ANY"}]}]}`
		lokiSel = `{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"loki"}}]}`
		notIn   = `{"toEndpoints":[{"matchExpressions":[{"key":"io.kubernetes.pod.namespace","operator":"NotIn","values":["kube-system"]}]}]}`
	)
	for _, c := range []struct {
		dir, rule string
		peer      flowEnd
		port      uint32
		proto     string
		want      bool
	}{
		{"egress", grafana, dns("Stats.Grafana.org."), 443, "TCP", true},
		{"egress", grafana, dns("stats.grafana.org"), 80, "TCP", false},
		{"egress", grafana, dns("grafana.org"), 443, "TCP", false},
		{"egress", grafana, addr("203.0.113.10"), 443, "TCP", false},
		{"egress", deep, dns("backup.example.net"), 443, "TCP", true},
		{"egress", deep, dns("a.b.example.net"), 443, "TCP", true},
		{"egress", deep, dns("example.net"), 443, "TCP", false},
		{"egress", shallow, dns("b.example.net"), 443, "TCP", true},
		{"egress", shallow, dns("a.b.example.net"), 443, "TCP", false},
		{"egress", world, dns("backup.example.net"), 443, "TCP", true},
		{"egress", world, addr("203.0.113.10"), 443, "TCP", true},
		{"egress", world, pod("loki", localCluster), 3100, "TCP", false},
		{"egress", world, entity("kube-apiserver"), 443, "TCP", false},
		{"egress", cluster, pod("loki", localCluster), 3100, "TCP", true},
		{"egress", cluster, pod("loki", remoteCluster), 3100, "TCP", false},
		{"egress", cluster, addr("203.0.113.10"), 443, "TCP", false},
		{"egress", `{"toEntities":["all"]}`, pod("loki", remoteCluster), 3100, "TCP", true},
		{"egress", `{"toEntities":["kube-apiserver"]}`, entity("kube-apiserver"), 443, "TCP", true},
		{"egress", `{"toEntities":["host"]}`, entity("kube-apiserver"), 443, "TCP", false},
		{"egress", cidr, addr("10.1.2.3"), 443, "TCP", true},
		{"egress", cidr, addr("11.0.0.1"), 443, "TCP", false},
		{"egress", cidr, dns("backup.example.net"), 443, "TCP", false},
		{"egress", cidrSet, addr("203.0.113.10"), 53, "UDP", true},
		{"egress", ranged, pod("openbao", localCluster), 8200, "TCP", true},
		{"egress", ranged, pod("openbao", localCluster), 9000, "TCP", false},
		{"egress", ranged, pod("openbao", localCluster), 8200, "UDP", false},
		{"egress", anyPort, pod("kube-system", localCluster), 53, "UDP", true},
		{"egress", anyPort, pod("kube-system", localCluster), 8, "ICMPv4", false},
		{"egress", lokiSel, pod("loki", localCluster), 8, "ICMPv4", true},
		{"egress", lokiSel, pod("loki", remoteCluster), 3100, "TCP", false},
		{"egress", notIn, pod("loki", localCluster), 3100, "TCP", true},
		{"egress", notIn, pod("kube-system", localCluster), 53, "UDP", false},
		{"ingress", `{"fromEntities":["world"]}`, entity("world"), 8, "ICMPv4", true},
		{"ingress", `{"fromEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"alloy"}}]}`, entity("world"), 3100, "TCP", false},
	} {
		dec := json.NewDecoder(strings.NewReader(c.rule))
		dec.DisallowUnknownFields()
		var r ccnpRule
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("%s: %v", c.rule, err)
		}
		p := probe{direction: c.dir, peer: c.peer, port: c.port, protocol: c.proto}
		if got := ruleAdmits(r, p); got != c.want {
			t.Errorf("%s %s to %s %s %s/%d: %t, want %t", c.dir, c.rule, c.peer.kind, c.peer.name, c.proto, c.port, got, c.want)
		}
	}
}
