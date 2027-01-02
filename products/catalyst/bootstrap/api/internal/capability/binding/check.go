package binding

import (
	"fmt"
	"regexp"
	"sort"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

// The rules a Context meets in the chart of its shared implementation (templates/_helpers.tpl of
// platform/object-bucket/chart, platform/object-bucket-managed/chart and platform/postgres-managed/chart). One
// render serves every Context of a shared section, so a Context the chart refuses would stop all of them; the
// install route applies these rules before its commit instead. The contract file of the capability holds each
// chart's variable part (spec.implementations[].contexts). The cases of tests/contexts.json of
// platform/object-bucket/chart (object-storage) and platform/postgres-managed/chart (postgres) are the one
// source of both sides: the charts' render tests and this package's test read them, so a rule changed on one
// side only fails a test.

var (
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	aliasRule = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	// prefixRule is a first part of an object key: a second key writes only under it.
	prefixRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}/$`)
)

// contextRule finds the placement of implementation whose chart has rules in the capability index
// (spec.implementations[].contexts of the contract files) and the capability it serves; false when none has.
func contextRule(implementation string) (capability.Placement, string, bool, error) {
	idx, err := embeddedIndex()
	if err != nil {
		return capability.Placement{}, "", false, fmt.Errorf("the capability index: %w", err)
	}
	for _, c := range idx.Capabilities() {
		if p, ok := idx.Placement(c, implementation); ok && p.Contexts != nil {
			return p, c, true, nil
		}
	}
	return capability.Placement{}, "", false, nil
}

// CheckContext answers the message of the chart of implementation for the first of its rules entry breaks, in
// the chart's order, and nil when the chart renders entry. An implementation with no such chart has no rule.
func CheckContext(implementation string, entry map[string]interface{}) error {
	if err := checkContext(implementation, entry, ""); err != nil {
		return err
	}
	p, _, ok, err := contextRule(implementation)
	if err != nil || !ok {
		return err
	}
	return checkKeyOfOther(*p.Contexts, entry)
}

// CheckDocument answers the message of the chart of implementation, without its prefix, for the first rule a
// release in namespace release breaks with own (the chart's own list of Contexts) and sections (its
// organizationContexts: <Organization> -> <consumer namespace> -> list of Contexts), in the chart's order: the
// shape of the document, the most Contexts one release holds, every Context in its place (CheckContext, its
// section's namespace, a Context listed twice, two Contexts of one binding path), a second key whose bucket no
// Context of the release makes, and the release's namespace.
// nil: the chart renders the document. The projection checks every document before it writes it, so one
// Organization's section never fails the release that serves every Organization.
func CheckDocument(implementation, release string, own []interface{}, sections interface{}) error {
	p, _, ok, err := contextRule(implementation)
	if err != nil || !ok {
		return err
	}
	rule := *p.Contexts
	type place struct {
		at, section string
		entry       interface{}
	}
	var all []place
	for i, e := range own {
		all = append(all, place{fmt.Sprintf("%s[%d]", rule.List, i), "", e})
	}
	oc, isMap := orDict(sections).(map[string]interface{})
	if !isMap {
		return fmt.Errorf("organizationContexts is not a map")
	}
	for _, org := range sortedKeys(oc) {
		byNs, isMap := oc[org].(map[string]interface{})
		if !isMap {
			return fmt.Errorf("organizationContexts.%s is not a map", org)
		}
		for _, ns := range sortedKeys(byNs) {
			l, isList := byNs[ns].([]interface{})
			if !isList {
				return fmt.Errorf("organizationContexts.%s.%s is not a list", org, ns)
			}
			for j, e := range l {
				all = append(all, place{fmt.Sprintf("organizationContexts.%s.%s[%d]", org, ns, j), ns, e})
			}
		}
	}
	if rule.MaxContexts > 0 && len(all) > rule.MaxContexts {
		return fmt.Errorf("%s and organizationContexts have %d Contexts, more than %d, %s", rule.List, len(all), rule.MaxContexts, rule.MaxReason)
	}
	seen := map[string]bool{}
	bound := map[string]string{}
	makes := map[string]bool{}
	var second []struct{ key, of string }
	for _, c := range all {
		e, isMap := c.entry.(map[string]interface{})
		if !isMap {
			return fmt.Errorf("%s is not a map", c.at)
		}
		if err := checkContext(implementation, e, c.section); err != nil {
			return fmt.Errorf("%s: %w", c.at, err)
		}
		key, stem := contextKey(e)
		if seen[key] {
			return fmt.Errorf("%s: the Context %s is listed twice", c.at, key)
		}
		seen[key] = true
		if holder, taken := bound[stem]; taken && rule.OneBindingPerStem {
			return fmt.Errorf("%s: the Context %s is bound to %s, the binding of the Context %s: two consumers of one binding path read each other's credentials", c.at, key, stem, holder)
		}
		bound[stem] = key
		if err := checkKeyOfOther(rule, e); err != nil {
			return fmt.Errorf("%s: %w", c.at, err)
		}
		if isSecondKey(rule, e) {
			second = append(second, struct{ key, of string }{key, bucketKey(e)})
		} else if !isReplicatedPart(rule, e) {
			makes[key] = true
		}
	}
	for _, s := range second {
		if !makes[s.of] {
			return fmt.Errorf("the Context %s: no Context %s makes a bucket in this release", s.key, s.of)
		}
	}
	if len(all) > 0 && release != p.Namespace {
		return fmt.Errorf("a release with Contexts runs in namespace %s (%s), not %s", p.Namespace, rule.NamespaceValue, release)
	}
	return nil
}

// contextKey answers the key of a Context in its chart (<consumer namespace>/<name>/<alias>) and the stem of its
// binding path (mounted/data/<consumer namespace>/<tier>/binding-<alias>).
func contextKey(entry map[string]interface{}) (string, string) {
	consumer := orDict(entry["consumer"]).(map[string]interface{})
	ns := text(consumer["namespace"])
	alias := text(entry["alias"])
	return ns + "/" + text(entry["name"]) + "/" + alias, stem(ns, contextTier(text(entry["capability"]), consumer), alias)
}

// isSecondKey reports whether entry asks for a second key of the bucket of another Context, where the chart
// offers one.
func isSecondKey(rule capability.ContextRule, entry map[string]interface{}) bool {
	_, of := entry["bucketOf"]
	_, prefix := entry["writePrefix"]
	return rule.SecondKey && (of || prefix)
}

// bucketKey answers the key of the Context whose bucket the second key entry names: the same consumer
// namespace and name, so a second key never reaches the bucket of another consumer.
func bucketKey(entry map[string]interface{}) string {
	ns := text(orDict(entry["consumer"]).(map[string]interface{})["namespace"])
	return ns + "/" + text(entry["name"]) + "/" + text(entry["bucketOf"])
}

// checkSecondKey answers the message of the chart for the first of its rules on a second key entry breaks; an
// entry that makes a bucket has none of them.
func checkSecondKey(rule capability.ContextRule, entry map[string]interface{}) error {
	if !isSecondKey(rule, entry) {
		return nil
	}
	for _, f := range []string{"versioning", "objectLock", "retentionDays", "replicated"} {
		if _, has := entry[f]; has {
			return fmt.Errorf("%s belongs to the Context that makes the bucket, not to a second key with bucketOf", f)
		}
	}
	if of := text(entry["bucketOf"]); !aliasRule.MatchString(of) {
		return fmt.Errorf("bucketOf %q is not an alias", of)
	}
	if prefix := text(entry["writePrefix"]); !prefixRule.MatchString(prefix) {
		return fmt.Errorf("writePrefix %q is not a name that ends with /", prefix)
	}
	return nil
}

// checkKeyOfOther answers the message of the chart for the first rule a Context that makes no bucket breaks.
func checkKeyOfOther(rule capability.ContextRule, entry map[string]interface{}) error {
	if isSecondKey(rule, entry) {
		return checkSecondKey(rule, entry)
	}
	return checkReplicatedPart(rule, entry)
}

// isReplicatedPart reports whether entry asks for the key of the consumer's own part of the bucket that is
// copied between the regions, where the chart offers one.
func isReplicatedPart(rule capability.ContextRule, entry map[string]interface{}) bool {
	on, _ := entry["replicated"].(bool)
	return rule.ReplicatedPart && on
}

// checkReplicatedPart answers the message of the chart for the first of its rules on replicated entry breaks.
func checkReplicatedPart(rule capability.ContextRule, entry map[string]interface{}) error {
	v, has := entry["replicated"]
	if !rule.ReplicatedPart || !has {
		return nil
	}
	if _, isBool := v.(bool); !isBool {
		return fmt.Errorf("replicated %v is not true or false", v)
	}
	if !isReplicatedPart(rule, entry) {
		return nil
	}
	for _, f := range []string{"versioning", "objectLock", "retentionDays"} {
		if _, has := entry[f]; has {
			return fmt.Errorf("%s belongs to a bucket of the consumer's own, not to its part of the replicated bucket", f)
		}
	}
	if text(orDict(entry["consumer"]).(map[string]interface{})["database"]) != "" {
		return fmt.Errorf("the backup of a database has a bucket of its own, not a part of the replicated bucket")
	}
	return nil
}

func sortedKeys(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkContext is CheckContext of an entry of the section of consumer namespace section; empty: the chart's
// own list, which has no section.
func checkContext(implementation string, entry map[string]interface{}, section string) error {
	p, served, ok, err := contextRule(implementation)
	if err != nil || !ok {
		return err
	}
	rule := *p.Contexts
	name := text(entry["name"])
	if !dnsLabel.MatchString(name) {
		return fmt.Errorf("name %q is not an Application name", name)
	}
	if c := text(entry["capability"]); c != served {
		return fmt.Errorf("capability %q, want %s", c, served)
	}
	if c := text(entry["contract"]); c != "v1" {
		return fmt.Errorf("contract %q, want v1", c)
	}
	alias := text(entry["alias"])
	if !aliasRule.MatchString(alias) {
		return fmt.Errorf("alias %q is not an alias", alias)
	}
	consumer, ok := orDict(entry["consumer"]).(map[string]interface{})
	if !ok {
		return fmt.Errorf("consumer is not a map")
	}
	ns := text(consumer["namespace"])
	if !dnsLabel.MatchString(ns) {
		return fmt.Errorf("consumer.namespace %q is not a namespace", ns)
	}
	if section != "" && section != ns {
		return fmt.Errorf("consumer.namespace %q is not the section's namespace %s", ns, section)
	}
	if d := text(consumer["database"]); served == "object-storage" && d != "" && !dnsLabel.MatchString(d) {
		return fmt.Errorf("consumer.database %q is not the name of a database", d)
	}
	b, ok := orDict(entry["binding"]).(map[string]interface{})
	if !ok {
		return fmt.Errorf("binding is not a map")
	}
	// ns and alias passed the two rules above, so neither holds a character a pattern reads.
	path := text(b["path"])
	want := stem(ns, contextTier(served, consumer), alias)
	if !regexp.MustCompile("^" + want + "/" + rule.Epoch + "$").MatchString(path) {
		return fmt.Errorf("binding.path %q is not %s/e<N>", path, want)
	}
	if rule.RetentionLimit == "" {
		return nil
	}
	versioning := false
	if v, has := entry["versioning"]; has {
		bv, isBool := v.(bool)
		if !isBool {
			return fmt.Errorf("versioning %v is not true or false", v)
		}
		versioning = bv
	}
	var days int64
	if v, has := entry["retentionDays"]; has {
		var r float64
		switch n := v.(type) {
		case float64:
			r = n
		case int:
			r = float64(n)
		case int64:
			r = float64(n)
		default:
			return fmt.Errorf("retentionDays %v is not a number", v)
		}
		if r < 0 || r != float64(int64(r)) {
			return fmt.Errorf("retentionDays %v is not a whole number of days, 0 or more", v)
		}
		if r > 255 {
			return fmt.Errorf("retentionDays %v is more than 255, %s", v, rule.RetentionLimit)
		}
		days = int64(r)
	}
	if rule.Exclusive && versioning && days > 0 {
		return fmt.Errorf("versioning true with retentionDays %d is not offered: a bucket that keeps every version does not expire objects; choose one", days)
	}
	return nil
}

// CheckBeforeCommit is CheckContext of entry as the commit writes it: the commit replaces the pending epoch of
// the binding path ContextEntry writes by an epoch of the Organization, of the shape e<N> the chart requires.
func CheckBeforeCommit(r *Resolved, implementation, consumerNS string, entry map[string]interface{}) error {
	if r == nil {
		return CheckContext(implementation, entry)
	}
	committed := make(map[string]interface{}, len(entry))
	for k, v := range entry {
		committed[k] = v
	}
	if b, ok := entry["binding"].(map[string]interface{}); ok && b["path"] == r.pendingPath(consumerNS) {
		nb := make(map[string]interface{}, len(b))
		for k, v := range b {
			nb[k] = v
		}
		nb["path"] = r.path(consumerNS, "e1")
		committed["binding"] = nb
	}
	return CheckContext(implementation, committed)
}

// empty is the template function default's test: a value it replaces.
func empty(v interface{}) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case int:
		return x == 0
	case int64:
		return x == 0
	case map[string]interface{}:
		return len(x) == 0
	case []interface{}:
		return len(x) == 0
	}
	return false
}

// text is the chart's toString (v | default ""); orDict is its (v | default dict).
func text(v interface{}) string {
	if empty(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func orDict(v interface{}) interface{} {
	if empty(v) {
		return map[string]interface{}{}
	}
	return v
}
