// Package loader writes every PrometheusRule object of a cluster into the rule API of the ruler
// of the metric store of its region, and removes what it wrote when the object goes
// (docs/adr/0035-observability-pipeline.md, O6 and O9, and its open point "the rule loader").
//
// Each object becomes one namespace of the ruler, named NamespacePrefix + "<namespace>_<name>"
// of the object; an underscore is in no Kubernetes name, so the ruler namespace of one object
// is never that of another. Each rule group of the object's spec.groups becomes one rule group
// of that namespace, with the same name. The loader owns only the ruler namespaces that start
// with NamespacePrefix: a rule group under any other namespace is never written or removed.
//
// One pass (Loader.Sync) lists every PrometheusRule of the cluster and every rule group of the
// ruler. It writes each group of an object that the ruler does not hold as it is in the object,
// and removes each group of an owned namespace that no object holds. A pass whose list of
// either side is refused changes nothing: a refusal is never read as "no objects" or "no
// groups". An object that cannot be converted (two groups of one name, a rule that is both or
// neither a record and an alert, a rule without expression) is refused and its ruler namespace
// is left as it is.
package loader

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
)

// NamespacePrefix starts the name of every ruler namespace the loader owns.
const NamespacePrefix = "prometheusrule_"

// RulerNamespace is the ruler namespace of the PrometheusRule <namespace>/<name>.
func RulerNamespace(namespace, name string) string {
	return NamespacePrefix + namespace + "_" + name
}

// PrometheusRule is the part of an object of kind PrometheusRule (monitoring.coreos.com/v1)
// that the loader reads.
type PrometheusRule struct {
	Metadata struct {
		Namespace         string `json:"namespace"`
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Groups []SourceGroup `json:"groups"`
	} `json:"spec"`
}

// SourceGroup is one rule group of a PrometheusRule. partial_response_strategy is a field of
// another evaluator and has no meaning for the ruler; it is read and not written.
type SourceGroup struct {
	Name                    string            `json:"name"`
	Interval                string            `json:"interval,omitempty"`
	Limit                   int               `json:"limit,omitempty"`
	QueryOffset             string            `json:"query_offset,omitempty"`
	Labels                  map[string]string `json:"labels,omitempty"`
	PartialResponseStrategy string            `json:"partial_response_strategy,omitempty"`
	Rules                   []SourceRule      `json:"rules"`
}

// SourceRule is one rule of a group of a PrometheusRule. Its expression is an integer or a
// string in the CRD.
type SourceRule struct {
	Record        string            `json:"record,omitempty"`
	Alert         string            `json:"alert,omitempty"`
	Expr          IntOrString       `json:"expr"`
	For           string            `json:"for,omitempty"`
	KeepFiringFor string            `json:"keep_firing_for,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// IntOrString is a JSON value that is a string or a number, kept as its text.
type IntOrString string

// UnmarshalJSON reads a string or a number.
func (v *IntOrString) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*v = IntOrString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("expr is neither a string nor a number: %s", b)
	}
	*v = IntOrString(n.String())
	return nil
}

// Group is a rule group as the ruler's rule API takes and lists it (YAML).
type Group struct {
	Name        string `yaml:"name"`
	Interval    string `yaml:"interval,omitempty"`
	Limit       int    `yaml:"limit,omitempty"`
	QueryOffset string `yaml:"query_offset,omitempty"`
	Rules       []Rule `yaml:"rules"`
}

// Rule is one rule of a Group.
type Rule struct {
	Record        string            `yaml:"record,omitempty"`
	Alert         string            `yaml:"alert,omitempty"`
	Expr          string            `yaml:"expr"`
	For           string            `yaml:"for,omitempty"`
	KeepFiringFor string            `yaml:"keep_firing_for,omitempty"`
	Labels        map[string]string `yaml:"labels,omitempty"`
	Annotations   map[string]string `yaml:"annotations,omitempty"`
}

// Convert turns the groups of a PrometheusRule into the groups the ruler holds for it. The
// labels of a group are added to every rule of the group, and a label of the rule wins, as
// the evaluator does for group labels.
func Convert(o PrometheusRule) ([]Group, error) {
	seen := map[string]bool{}
	out := make([]Group, 0, len(o.Spec.Groups))
	for i, sg := range o.Spec.Groups {
		switch {
		case sg.Name == "":
			return nil, fmt.Errorf("group %d has no name", i)
		case strings.Contains(sg.Name, "/"):
			return nil, fmt.Errorf("the group name %q holds a slash, which the rule API cannot address", sg.Name)
		case seen[sg.Name]:
			return nil, fmt.Errorf("two groups are named %q", sg.Name)
		}
		seen[sg.Name] = true
		g := Group{Name: sg.Name, Interval: sg.Interval, Limit: sg.Limit, QueryOffset: sg.QueryOffset, Rules: make([]Rule, 0, len(sg.Rules))}
		for j, sr := range sg.Rules {
			switch {
			case (sr.Record == "") == (sr.Alert == ""):
				return nil, fmt.Errorf("rule %d of group %q is not exactly one of a record and an alert", j, sg.Name)
			case strings.TrimSpace(string(sr.Expr)) == "":
				return nil, fmt.Errorf("rule %d of group %q has no expression", j, sg.Name)
			}
			var labels map[string]string
			if len(sg.Labels)+len(sr.Labels) > 0 {
				labels = maps.Clone(sg.Labels)
				if labels == nil {
					labels = map[string]string{}
				}
				maps.Copy(labels, sr.Labels)
			}
			g.Rules = append(g.Rules, Rule{
				Record: sr.Record, Alert: sr.Alert, Expr: string(sr.Expr), For: sr.For, KeepFiringFor: sr.KeepFiringFor,
				Labels: labels, Annotations: maps.Clone(sr.Annotations),
			})
		}
		out = append(out, g)
	}
	return out, nil
}

// Equal tells whether the ruler's group a is the group b. Durations compare by their length
// ("60s" is "1m"; an absent duration is zero), and an empty map is no map, because the ruler
// lists a duration in its own form and leaves out what is empty.
func Equal(a, b Group) bool {
	if a.Name != b.Name || a.Limit != b.Limit || !sameDuration(a.Interval, b.Interval) ||
		!sameDuration(a.QueryOffset, b.QueryOffset) || len(a.Rules) != len(b.Rules) {
		return false
	}
	for i := range a.Rules {
		x, y := a.Rules[i], b.Rules[i]
		if x.Record != y.Record || x.Alert != y.Alert || x.Expr != y.Expr || !sameDuration(x.For, y.For) ||
			!sameDuration(x.KeepFiringFor, y.KeepFiringFor) || !maps.Equal(x.Labels, y.Labels) ||
			!maps.Equal(x.Annotations, y.Annotations) {
			return false
		}
	}
	return true
}

// durationRE is a duration of the evaluator: units from years to milliseconds, each at most
// once and in that order.
var durationRE = regexp.MustCompile(`^(?:([0-9]+)y)?(?:([0-9]+)w)?(?:([0-9]+)d)?(?:([0-9]+)h)?(?:([0-9]+)m)?(?:([0-9]+)s)?(?:([0-9]+)ms)?$`)

// unitMillis are the lengths of the units of durationRE, in its order.
var unitMillis = []int64{365 * 24 * 3600 * 1000, 7 * 24 * 3600 * 1000, 24 * 3600 * 1000, 3600 * 1000, 60 * 1000, 1000, 1}

// millis is the length of a duration in milliseconds; "" and "0" are zero. ok is false for a
// text that is no duration.
func millis(s string) (int64, bool) {
	if s == "" || s == "0" {
		return 0, true
	}
	m := durationRE.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	var total int64
	for i, part := range m[1:] {
		if part == "" {
			continue
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return 0, false
		}
		total += n * unitMillis[i]
	}
	return total, true
}

// sameDuration compares two durations by length, and two texts that are not both durations
// as text.
func sameDuration(a, b string) bool {
	x, okA := millis(a)
	y, okB := millis(b)
	if okA && okB {
		return x == y
	}
	return a == b
}
