package compliance

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The one object kind LoadModel accepts.
const (
	ModelAPIVersion = "compliance.openova.io/v1alpha1"
	ModelKind       = "ComplianceModel"
)

// Axis types.
const (
	AxisTypeChecks  = "checks"
	AxisTypeMeasure = "measure"
)

// Model is the parsed spec of a ComplianceModel object. Every default is
// already applied: Check.Weight, Check.Mandatory and Check.Switchable hold
// their final values.
type Model struct {
	Version         string
	Levels          []Level // sorted by Min, highest first; the last Min is 0
	MandatoryCap    MandatoryCap
	SeverityWeights SeverityWeights
	Groups          []Group
	Axes            []Axis
	Checks          []Check
	Exemptions      []Exemption
	Vulnerability   *VulnerabilityRules // spec.vulnerability (CMP-091); nil when the object has none
	Frameworks      []Framework         // spec.frameworks (CMP-121), in the object's order; none when the object has none
	Runtime         *RuntimeRules       // spec.runtime (CMP-101); nil when the object has none
}

// Level is one band of scores. A score at or above Min and below the Min
// of the level before it has this level.
type Level struct {
	Name string
	Min  int
}

// MandatoryCap is the upper bound of a subject's score while a mandatory
// check fails, in the listed environment types.
type MandatoryCap struct {
	Value            int
	EnvironmentTypes []string
}

// SeverityWeights is the weight of a check that states no weight.
type SeverityWeights struct {
	Critical, High, Medium, Low int
}

// Group is a share of the overall figure.
type Group struct {
	ID, Title string
	Weight    int
}

// Axis is one line of the score card.
type Axis struct {
	ID, Title, Group string
	Type             string // AxisTypeChecks or AxisTypeMeasure
	Measure          string // the named measure when Type is AxisTypeMeasure, else ""
	NAText           string
}

// Check is one rule of the model.
type Check struct {
	ID, Title   string
	Source      Source
	Axis        string
	Severity    string
	Weight      int // 0 = shown, not scored
	Mandatory   bool
	OwnerSide   string
	ValuesKey   string
	Switchable  bool
	Description string
	Remediation string
}

// Exemption takes the listed checks of one namespace out of the score.
type Exemption struct {
	Namespace string
	Checks    []string // check ids, or the single item "*"
	Reason    string
	Owner     string
}

type rawModel struct {
	Version         *string             `json:"version"`
	Levels          []rawLevel          `json:"levels"`
	MandatoryCap    *rawMandatoryCap    `json:"mandatoryCap"`
	SeverityWeights *rawSeverityWeights `json:"severityWeights"`
	Groups          []rawGroup          `json:"groups"`
	Axes            []rawAxis           `json:"axes"`
	Checks          *[]rawCheck         `json:"checks"`
	Exemptions      *[]rawExemption     `json:"exemptions"`
	Vulnerability   *rawVulnerability   `json:"vulnerability"`
	Frameworks      []rawFramework      `json:"frameworks"`
	Runtime         *rawRuntime         `json:"runtime"`
}

type rawLevel struct {
	Name *string `json:"name"`
	Min  *int    `json:"min"`
}

type rawMandatoryCap struct {
	Value            *int      `json:"value"`
	EnvironmentTypes *[]string `json:"environmentTypes"`
}

type rawSeverityWeights struct {
	Critical *int `json:"critical"`
	High     *int `json:"high"`
	Medium   *int `json:"medium"`
	Low      *int `json:"low"`
}

type rawGroup struct {
	ID     *string `json:"id"`
	Title  *string `json:"title"`
	Weight *int    `json:"weight"`
}

type rawAxis struct {
	ID      *string `json:"id"`
	Title   *string `json:"title"`
	Group   *string `json:"group"`
	Type    *string `json:"type"`
	Measure *string `json:"measure"`
	NAText  *string `json:"naText"`
}

type rawCheck struct {
	ID          *string `json:"id"`
	Title       *string `json:"title"`
	Source      *string `json:"source"`
	Axis        *string `json:"axis"`
	Severity    *string `json:"severity"`
	Weight      *int    `json:"weight"`
	Mandatory   *bool   `json:"mandatory"`
	OwnerSide   *string `json:"ownerSide"`
	ValuesKey   *string `json:"valuesKey"`
	Switchable  *bool   `json:"switchable"`
	Description *string `json:"description"`
	Remediation *string `json:"remediation"`
}

type rawExemption struct {
	Namespace *string   `json:"namespace"`
	Checks    *[]string `json:"checks"`
	Reason    *string   `json:"reason"`
	Owner     *string   `json:"owner"`
}

var (
	semverRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	idRE     = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

	validSources = map[Source]bool{
		SourceKyverno: true, SourceEvaluator: true, SourceTrivyVulnerability: true,
		"trivy-configaudit": true, "trivy-exposedsecret": true, "trivy-rbac": true,
		SourceMachineHardening: true, SourceMachineVulnerability: true,
		SourceMachinePatch: true, SourceMachineTest: true,
	}
	validSeverities = map[string]bool{"critical": true, "high": true, "medium": true, "low": true}
	validOwnerSides = map[string]bool{"organization": true, "sovereign": true}
	validMeasures   = map[string]bool{MeasureRuntimeClean: true, MeasureMemoryEfficiency: true}
)

// LoadModel parses and checks the spec of a ComplianceModel object. It
// returns an error naming the first rule the object breaks; the caller then
// keeps the model it had. Fields this package does not read are ignored.
func LoadModel(obj *unstructured.Unstructured) (*Model, error) {
	if obj == nil {
		return nil, fmt.Errorf("compliance model: no object")
	}
	if obj.GetAPIVersion() != ModelAPIVersion || obj.GetKind() != ModelKind {
		return nil, fmt.Errorf("compliance model: object is %s %s, want %s %s", obj.GetAPIVersion(), obj.GetKind(), ModelAPIVersion, ModelKind)
	}
	spec, ok := obj.Object["spec"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("compliance model: spec: required")
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("compliance model: spec: %w", err)
	}
	var raw rawModel
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("compliance model: spec: %w", err)
	}
	m := &Model{}
	for _, step := range []func(*rawModel, *Model) error{
		loadVersion, loadLevels, loadMandatoryCap, loadSeverityWeights,
		loadGroups, loadAxes, loadChecks, loadExemptions, loadVulnerability, loadFrameworks, loadRuntime,
	} {
		if err := step(&raw, m); err != nil {
			return nil, fmt.Errorf("compliance model: %w", err)
		}
	}
	return m, nil
}

func requiredString(path string, v *string) (string, error) {
	if v == nil || *v == "" {
		return "", fmt.Errorf("%s: required", path)
	}
	return *v, nil
}

func requiredInt(path string, v *int, lo, hi int) (int, error) {
	if v == nil {
		return 0, fmt.Errorf("%s: required", path)
	}
	if *v < lo || *v > hi {
		return 0, fmt.Errorf("%s: %d is outside %d..%d", path, *v, lo, hi)
	}
	return *v, nil
}

func loadVersion(raw *rawModel, m *Model) error {
	v, err := requiredString("version", raw.Version)
	if err != nil {
		return err
	}
	if !semverRE.MatchString(v) {
		return fmt.Errorf("version: %q is not a semantic version", v)
	}
	m.Version = v
	return nil
}

func loadLevels(raw *rawModel, m *Model) error {
	if len(raw.Levels) < 2 || len(raw.Levels) > 10 {
		return fmt.Errorf("levels: %d items, want 2..10", len(raw.Levels))
	}
	seen := map[string]bool{}
	for i, rl := range raw.Levels {
		path := fmt.Sprintf("levels[%d]", i)
		name, err := requiredString(path+".name", rl.Name)
		if err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("%s.name: %q is not unique", path, name)
		}
		seen[name] = true
		lmin, err := requiredInt(path+".min", rl.Min, 0, 100)
		if err != nil {
			return err
		}
		if i > 0 && lmin >= m.Levels[i-1].Min {
			return fmt.Errorf("%s.min: levels are not sorted by min, highest first", path)
		}
		m.Levels = append(m.Levels, Level{Name: name, Min: lmin})
	}
	if last := m.Levels[len(m.Levels)-1]; last.Min != 0 {
		return fmt.Errorf("levels: the last min is %d, want 0", last.Min)
	}
	return nil
}

func loadMandatoryCap(raw *rawModel, m *Model) error {
	if raw.MandatoryCap == nil {
		return fmt.Errorf("mandatoryCap: required")
	}
	v, err := requiredInt("mandatoryCap.value", raw.MandatoryCap.Value, 0, 100)
	if err != nil {
		return err
	}
	if raw.MandatoryCap.EnvironmentTypes == nil {
		return fmt.Errorf("mandatoryCap.environmentTypes: required")
	}
	m.MandatoryCap = MandatoryCap{Value: v, EnvironmentTypes: append([]string{}, *raw.MandatoryCap.EnvironmentTypes...)}
	return nil
}

func loadSeverityWeights(raw *rawModel, m *Model) error {
	sw := raw.SeverityWeights
	if sw == nil {
		return fmt.Errorf("severityWeights: required")
	}
	var err error
	if m.SeverityWeights.Critical, err = requiredInt("severityWeights.critical", sw.Critical, 0, 100); err != nil {
		return err
	}
	if m.SeverityWeights.High, err = requiredInt("severityWeights.high", sw.High, 0, 100); err != nil {
		return err
	}
	if m.SeverityWeights.Medium, err = requiredInt("severityWeights.medium", sw.Medium, 0, 100); err != nil {
		return err
	}
	if m.SeverityWeights.Low, err = requiredInt("severityWeights.low", sw.Low, 0, 100); err != nil {
		return err
	}
	return nil
}

func loadGroups(raw *rawModel, m *Model) error {
	if len(raw.Groups) < 1 || len(raw.Groups) > 4 {
		return fmt.Errorf("groups: %d items, want 1..4", len(raw.Groups))
	}
	seen := map[string]bool{}
	for i, rg := range raw.Groups {
		path := fmt.Sprintf("groups[%d]", i)
		id, err := requiredString(path+".id", rg.ID)
		if err != nil {
			return err
		}
		if !idRE.MatchString(id) {
			return fmt.Errorf("%s.id: %q does not match %s", path, id, idRE)
		}
		if seen[id] {
			return fmt.Errorf("%s.id: %q is not unique", path, id)
		}
		seen[id] = true
		title, err := requiredString(path+".title", rg.Title)
		if err != nil {
			return err
		}
		w, err := requiredInt(path+".weight", rg.Weight, 1, 100)
		if err != nil {
			return err
		}
		m.Groups = append(m.Groups, Group{ID: id, Title: title, Weight: w})
	}
	return nil
}

func loadAxes(raw *rawModel, m *Model) error {
	if len(raw.Axes) < 1 || len(raw.Axes) > 30 {
		return fmt.Errorf("axes: %d items, want 1..30", len(raw.Axes))
	}
	groups := map[string]bool{}
	for _, g := range m.Groups {
		groups[g.ID] = true
	}
	seen := map[string]bool{}
	for i, ra := range raw.Axes {
		path := fmt.Sprintf("axes[%d]", i)
		id, err := requiredString(path+".id", ra.ID)
		if err != nil {
			return err
		}
		if !idRE.MatchString(id) {
			return fmt.Errorf("%s.id: %q does not match %s", path, id, idRE)
		}
		if seen[id] {
			return fmt.Errorf("%s.id: %q is not unique", path, id)
		}
		seen[id] = true
		title, err := requiredString(path+".title", ra.Title)
		if err != nil {
			return err
		}
		group, err := requiredString(path+".group", ra.Group)
		if err != nil {
			return err
		}
		if !groups[group] {
			return fmt.Errorf("%s.group: %q is not an id of groups", path, group)
		}
		typ, err := requiredString(path+".type", ra.Type)
		if err != nil {
			return err
		}
		measure := ""
		switch typ {
		case AxisTypeChecks:
			if ra.Measure != nil && *ra.Measure != "" {
				return fmt.Errorf("%s.measure: must be absent when type is checks", path)
			}
		case AxisTypeMeasure:
			if measure, err = requiredString(path+".measure", ra.Measure); err != nil {
				return err
			}
			if !validMeasures[measure] {
				return fmt.Errorf("%s.measure: %q is not a known measure", path, measure)
			}
		default:
			return fmt.Errorf("%s.type: %q is not checks or measure", path, typ)
		}
		naText, err := requiredString(path+".naText", ra.NAText)
		if err != nil {
			return err
		}
		m.Axes = append(m.Axes, Axis{ID: id, Title: title, Group: group, Type: typ, Measure: measure, NAText: naText})
	}
	return nil
}

func (sw SeverityWeights) of(severity string) int {
	switch severity {
	case "critical":
		return sw.Critical
	case "high":
		return sw.High
	case "medium":
		return sw.Medium
	default:
		return sw.Low
	}
}

func loadChecks(raw *rawModel, m *Model) error {
	if raw.Checks == nil {
		return fmt.Errorf("checks: required")
	}
	checkAxes := map[string]bool{}
	for _, a := range m.Axes {
		if a.Type == AxisTypeChecks {
			checkAxes[a.ID] = true
		}
	}
	seen := map[string]bool{}
	for i, rc := range *raw.Checks {
		path := fmt.Sprintf("checks[%d]", i)
		c := Check{Switchable: true}
		var err error
		if c.ID, err = requiredString(path+".id", rc.ID); err != nil {
			return err
		}
		if seen[c.ID] {
			return fmt.Errorf("%s.id: %q is not unique", path, c.ID)
		}
		seen[c.ID] = true
		if c.Title, err = requiredString(path+".title", rc.Title); err != nil {
			return err
		}
		if utf8.RuneCountInString(c.Title) > 80 {
			return fmt.Errorf("%s.title: longer than 80 characters", path)
		}
		src, err := requiredString(path+".source", rc.Source)
		if err != nil {
			return err
		}
		c.Source = Source(src)
		if !validSources[c.Source] {
			return fmt.Errorf("%s.source: %q is not a known source", path, src)
		}
		if c.Axis, err = requiredString(path+".axis", rc.Axis); err != nil {
			return err
		}
		if !checkAxes[c.Axis] {
			return fmt.Errorf("%s.axis: %q is not an id of an axis of type checks", path, c.Axis)
		}
		if c.Severity, err = requiredString(path+".severity", rc.Severity); err != nil {
			return err
		}
		if !validSeverities[c.Severity] {
			return fmt.Errorf("%s.severity: %q is not critical, high, medium or low", path, c.Severity)
		}
		c.Weight = m.SeverityWeights.of(c.Severity)
		if rc.Weight != nil {
			if c.Weight, err = requiredInt(path+".weight", rc.Weight, 0, 100); err != nil {
				return err
			}
		}
		if rc.Mandatory != nil {
			c.Mandatory = *rc.Mandatory
		}
		if c.OwnerSide, err = requiredString(path+".ownerSide", rc.OwnerSide); err != nil {
			return err
		}
		if !validOwnerSides[c.OwnerSide] {
			return fmt.Errorf("%s.ownerSide: %q is not organization or sovereign", path, c.OwnerSide)
		}
		if c.Source == SourceKyverno {
			if c.ValuesKey, err = requiredString(path+".valuesKey", rc.ValuesKey); err != nil {
				return err
			}
		} else if rc.ValuesKey != nil && *rc.ValuesKey != "" {
			return fmt.Errorf("%s.valuesKey: must be absent when source is %s", path, c.Source)
		}
		if rc.Switchable != nil {
			c.Switchable = *rc.Switchable
		}
		if c.Description, err = requiredString(path+".description", rc.Description); err != nil {
			return err
		}
		if c.Remediation, err = requiredString(path+".remediation", rc.Remediation); err != nil {
			return err
		}
		if utf8.RuneCountInString(c.Remediation) < 20 {
			return fmt.Errorf("%s.remediation: shorter than 20 characters", path)
		}
		m.Checks = append(m.Checks, c)
	}
	return nil
}

func loadExemptions(raw *rawModel, m *Model) error {
	if raw.Exemptions == nil {
		return fmt.Errorf("exemptions: required")
	}
	for i, re := range *raw.Exemptions {
		path := fmt.Sprintf("exemptions[%d]", i)
		e := Exemption{}
		var err error
		if e.Namespace, err = requiredString(path+".namespace", re.Namespace); err != nil {
			return err
		}
		if re.Checks == nil || len(*re.Checks) == 0 {
			return fmt.Errorf("%s.checks: required, at least one item", path)
		}
		for j, id := range *re.Checks {
			if id == "" {
				return fmt.Errorf("%s.checks[%d]: empty", path, j)
			}
			if id == "*" && len(*re.Checks) > 1 {
				return fmt.Errorf("%s.checks: \"*\" must be the only item", path)
			}
		}
		e.Checks = append([]string{}, *re.Checks...)
		if e.Reason, err = requiredString(path+".reason", re.Reason); err != nil {
			return err
		}
		if utf8.RuneCountInString(e.Reason) < 20 {
			return fmt.Errorf("%s.reason: shorter than 20 characters", path)
		}
		if e.Owner, err = requiredString(path+".owner", re.Owner); err != nil {
			return err
		}
		m.Exemptions = append(m.Exemptions, e)
	}
	return nil
}

// SourceTrivyVulnerability is the source of the checks of rule V: the
// vulnerability reports of the scanner (CMP-091).
const SourceTrivyVulnerability Source = "trivy-vulnerability"

// The two checks of rule V, on axis vulnerabilities.
const (
	CheckVulnerabilityCritical = "vuln-critical-within-deadline"
	CheckVulnerabilityHigh     = "vuln-high-within-deadline"
)

// The sources of the reports of the machine controller: one PolicyReport
// per Machine and kind of run, whose scope is the Machine.
const (
	SourceMachineHardening     Source = "machine-hardening"
	SourceMachineVulnerability Source = "machine-vulnerability"
	SourceMachinePatch         Source = "machine-patch"
	SourceMachineTest          Source = "machine-test"
)

// The checks of the machine reports. The two vulnerability checks are
// judged by rule V, like the two checks of the scanner.
const (
	CheckMachineHardening             = "machine-hardening-passes"
	CheckMachineVulnerabilityCritical = "machine-vuln-critical-within-deadline"
	CheckMachineVulnerabilityHigh     = "machine-vuln-high-within-deadline"
	CheckMachinePatch                 = "machine-patch-current"
	CheckMachineTest                  = "machine-test-passes"
)

// The exposures of a subject (rule E), the keys of each deadline row.
const (
	ExposureInternet   = "internet"
	ExposureProduction = "production"
	ExposureOther      = "other"
)

// VulnerabilityRules is spec.vulnerability of the model (rule V): which
// vulnerabilities have a clock, and their deadlines in days from the
// publication date, by severity and exposure.
type VulnerabilityRules struct {
	OnlyFixable bool                      // true: a vulnerability with no fixed version is never overdue
	Deadlines   map[string]map[string]int // severity: exposure: days
}

type rawVulnerability struct {
	OnlyFixable *bool                      `json:"onlyFixable"`
	Deadlines   map[string]map[string]*int `json:"deadlines"`
}

var exposures = []string{ExposureInternet, ExposureProduction, ExposureOther}

// PropertyExposure is the property of a finding that names the exposure of
// its subject when its source knows it and rule E does not: the machine
// controller's vulnerability report names a Machine's (CMP-156). The view
// gives the subject the strictest exposure its findings name.
const PropertyExposure = "exposure"

// StricterExposure returns the stricter of two exposures, in the order of
// exposures; an empty or unknown b never wins.
func StricterExposure(a, b string) string {
	if j := slices.Index(exposures, b); j >= 0 {
		if i := slices.Index(exposures, a); i < 0 || j < i {
			return b
		}
	}
	return a
}

// loadVulnerability reads spec.vulnerability. The object may leave it out
// only while no check has the source trivy-vulnerability or
// machine-vulnerability: a model of an older policy chart has neither.
func loadVulnerability(raw *rawModel, m *Model) error {
	rv := raw.Vulnerability
	if rv == nil {
		for _, c := range m.Checks {
			if c.Source == SourceTrivyVulnerability || c.Source == SourceMachineVulnerability {
				return fmt.Errorf("vulnerability: required by the check %s of source %s", c.ID, c.Source)
			}
		}
		return nil
	}
	if rv.OnlyFixable == nil {
		return fmt.Errorf("vulnerability.onlyFixable: required")
	}
	v := &VulnerabilityRules{OnlyFixable: *rv.OnlyFixable, Deadlines: map[string]map[string]int{}}
	for _, sev := range []string{"critical", "high", "medium", "low"} {
		row, ok := rv.Deadlines[sev]
		if !ok {
			return fmt.Errorf("vulnerability.deadlines.%s: required", sev)
		}
		v.Deadlines[sev] = map[string]int{}
		for _, x := range exposures {
			days, err := requiredInt("vulnerability.deadlines."+sev+"."+x, row[x], 1, 3650)
			if err != nil {
				return err
			}
			v.Deadlines[sev][x] = days
		}
	}
	m.Vulnerability = v
	return nil
}

// MeasureRuntimeClean is the measure of the runtime detections (rule R, CMP-101).
const MeasureRuntimeClean = "runtime-clean"

// Priorities are the priorities of the runtime sensor, from the highest to the
// lowest: the values of spec.runtime.minPriority.
var Priorities = []string{"emergency", "alert", "critical", "error", "warning", "notice", "informational", "debug"}

// PriorityRank is the place of a priority in Priorities, compared without
// regard to case; -1 for a text that is none of them.
func PriorityRank(p string) int {
	for i, x := range Priorities {
		if strings.EqualFold(p, x) {
			return i
		}
	}
	return -1
}

// RuntimeRules is spec.runtime of the model (rule R): the lowest priority of a
// runtime finding that counts, and how many days a finding with no new event
// stays open.
type RuntimeRules struct {
	MinPriority string // one of Priorities
	OpenDays    int    // 1..14
}

type rawRuntime struct {
	MinPriority *string `json:"minPriority"`
	OpenDays    *int    `json:"openDays"`
}

// loadRuntime reads spec.runtime. The object may leave it out only while no
// axis has the measure runtime-clean: a model of an older policy chart has
// neither.
func loadRuntime(raw *rawModel, m *Model) error {
	if raw.Runtime == nil {
		for _, a := range m.Axes {
			if a.Measure == MeasureRuntimeClean {
				return fmt.Errorf("runtime: required by the axis %s of measure %s", a.ID, a.Measure)
			}
		}
		return nil
	}
	p, err := requiredString("runtime.minPriority", raw.Runtime.MinPriority)
	if err != nil {
		return err
	}
	if PriorityRank(p) < 0 || p != strings.ToLower(p) {
		return fmt.Errorf("runtime.minPriority: %q is not one of %s", p, strings.Join(Priorities, ", "))
	}
	days, err := requiredInt("runtime.openDays", raw.Runtime.OpenDays, 1, 14)
	if err != nil {
		return err
	}
	m.Runtime = &RuntimeRules{MinPriority: p, OpenDays: days}
	return nil
}

// exempts reports whether an exemption of the model covers the check in the namespace.
func (m *Model) exempts(namespace, check string) bool {
	if namespace == "" {
		return false
	}
	for _, e := range m.Exemptions {
		if e.Namespace != namespace {
			continue
		}
		for _, id := range e.Checks {
			if id == "*" || id == check {
				return true
			}
		}
	}
	return false
}

// level returns the name of the first level whose Min is at or below v.
func (m *Model) level(v int) string {
	for _, l := range m.Levels {
		if v >= l.Min {
			return l.Name
		}
	}
	return ""
}
