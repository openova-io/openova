package binding

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// The projection is a trust boundary: a Context in an Organization's repository reaches a shared document only
// when it is one of that Organization. Its consumer namespace is the Organization's (OrganizationNamespace), its
// binding path lies under that namespace's own prefix and it meets every rule of the chart (CheckContext, whose
// cases are the one source of the chart's helper and of this package), and of a contested key or binding path
// its record is the older. A Context that fails is left out and never stops the others: one render serves every
// Context of a shared section. The projection then admits the Contexts the instance has room for (admit) and
// checks the whole document (CheckDocument) before it writes it, so a projected document always renders.

// OrganizationNamespace is the one consumer namespace of Organization org: the namespace the install route
// writes its Applications' Contexts with, and the only one Trusted accepts in org's section.
func OrganizationNamespace(org string) string { return org }

// Refused is a binding Trusted leaves out of the projection, with the reason.
type Refused struct {
	SharedBinding
	Reason string
}

// Trusted splits bs, the bindings of Organization org's repository, into those its section may hold and those it
// refuses, both in the order of bs. A key (<consumer namespace>/<name>/<alias>) has one holder, and so has a
// binding path where the chart gives one path one consumer (OneBindingPerStem): of the claimants the OLDER record
// keeps it (older: the lower epoch of its binding path, epochs are never reused) and every other is refused, so
// the order of the repository's files never decides. A second key whose bucket none of the accepted Contexts makes
// is refused too: it would stop the whole section.
func Trusted(org string, bs []SharedBinding) ([]SharedBinding, []Refused) {
	reason := make([]string, len(bs))
	var rank []int
	for i, b := range bs {
		if want := OrganizationNamespace(org); b.Namespace != want {
			reason[i] = fmt.Sprintf("consumer.namespace %q is not the namespace of Organization %s", b.Namespace, want)
			continue
		}
		if reserved(b) {
			reason[i] = fmt.Sprintf("the alias %s on %s is the platform's own", b.Alias, b.Implementation)
			continue
		}
		if err := CheckContext(b.Implementation, b.Context); err != nil {
			reason[i] = fmt.Sprintf("the chart of %s refuses it: %v", b.Implementation, err)
			continue
		}
		rank = append(rank, i)
	}
	sort.SliceStable(rank, func(x, y int) bool { return older(bs[rank[x]], bs[rank[y]]) })
	keys, stems := map[string]SharedBinding{}, map[string]SharedBinding{}
	for _, i := range rank {
		b := bs[i]
		key, stem := contextKey(b.Context)
		if holder, taken := keys[b.Implementation+" "+key]; taken {
			reason[i] = fmt.Sprintf("the Context %s is listed twice; the older record, of %s, keeps it", key, holder.Application)
			continue
		}
		if holder, taken := stems[b.Implementation+" "+stem]; taken && oneBindingPerStem(b.Implementation) {
			reason[i] = fmt.Sprintf("the Context %s is bound to %s, the binding of the Context of %s, whose record is older: two consumers of one binding path read each other's credentials", key, stem, holder.Application)
			continue
		}
		keys[b.Implementation+" "+key], stems[b.Implementation+" "+stem] = b, b
	}
	for _, i := range rank {
		b := bs[i]
		if reason[i] != "" || !secondKey(b) {
			continue
		}
		of := bucketKey(b.Context)
		if maker, ok := keys[b.Implementation+" "+of]; !ok || secondKey(maker) || replicatedPart(maker) {
			key, _ := contextKey(b.Context)
			reason[i] = fmt.Sprintf("the Context %s: no Context %s makes a bucket in this Organization", key, of)
		}
	}
	var ok []SharedBinding
	var refused []Refused
	for i, b := range bs {
		if reason[i] != "" {
			refused = append(refused, Refused{b, reason[i]})
			continue
		}
		ok = append(ok, b)
	}
	return ok, refused
}

// older reports whether a's record is older than b's: the lower epoch of its binding path (the last segment,
// e<N>; one that is none counts as the newest), then the Application's name, then the alias.
func older(a, b SharedBinding) bool {
	if ea, eb := epochOf(a), epochOf(b); ea != eb {
		return ea < eb
	}
	if a.Application != b.Application {
		return a.Application < b.Application
	}
	return a.Alias < b.Alias
}

func epochOf(b SharedBinding) uint64 {
	bind, _ := b.Context["binding"].(map[string]interface{})
	p := text(bind["path"])
	seg := p[strings.LastIndex(p, "/")+1:]
	n, err := strconv.ParseUint(strings.TrimPrefix(seg, "e"), 10, 64)
	if !strings.HasPrefix(seg, "e") || err != nil {
		return math.MaxUint64
	}
	return n
}

// oneBindingPerStem reports whether the chart of implementation gives one binding path one consumer.
func oneBindingPerStem(implementation string) bool {
	p, _, ok, err := contextRule(implementation)
	return err == nil && ok && p.Contexts.OneBindingPerStem
}

// secondKey reports whether b asks for a second key of another Context's bucket (isSecondKey).
func secondKey(b SharedBinding) bool {
	p, _, ok, err := contextRule(b.Implementation)
	return err == nil && ok && isSecondKey(*p.Contexts, b.Context)
}

// replicatedPart reports whether b asks for a part of the replicated bucket (isReplicatedPart).
func replicatedPart(b SharedBinding) bool {
	p, _, ok, err := contextRule(b.Implementation)
	return err == nil && ok && isReplicatedPart(*p.Contexts, b.Context)
}

// Write answers r with the JSON body of the handlers' refusals.
func (r *Refusal) Write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	status := fmt.Sprintf("%d", r.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": r.Code, "error": r.Code, "message": r.Message, "detail": r.Message,
		"status": status, "httpStatus": status, "applied": false})
}

// Error makes r an error, so a removal that fails can travel where an error is expected.
func (r *Refusal) Error() string { return r.Code + ": " + r.Message }
