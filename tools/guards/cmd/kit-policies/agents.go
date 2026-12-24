package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// agentCeiling is the CPU, in millicores, that the per-machine agents of the
// kit may ask for on one machine together: little more than a quarter of a
// machine of 2 CPUs. What the agents ask for no other Pod can have, on every
// machine of the Sovereign, used or not.
//
// The rule for one agent: its CPU request is three times the highest use read
// from the running Pods, rounded up to 5m, at least 10m for a container and
// never raised by the rule alone (the Cilium agent keeps its 100m). Falco keeps
// 100m too: its use grows with the load of the other Pods, and without CPU it
// drops events. The first numbers rest on two readings, minutes apart, of an
// installation without a product: read again when products run. A request limits
// nothing; it decides where a Pod fits and what share it gets on a busy machine,
// so three times leaves an agent its share when the machine is busier than it
// was at the reading. The memory request is never below the highest use. An
// agent that needs more is read first, and the ceiling rises in the change that
// says what was read.
const agentCeiling = 550

// agent is one DaemonSet that puts a Pod on every machine.
type agent struct {
	name  string // namespace/name
	where string // the kit file of its release
	milli int
}

// machineAgents are the DaemonSets of the render that run on every machine,
// the largest request first. A DaemonSet held to chosen machines by a
// nodeSelector or a required node affinity is not one of them. An affinity that
// only leaves machines out (NotIn, DoesNotExist: a virtual node, the control
// plane) chooses none, nor does the label kubernetes.io/os: every machine is
// Linux.
func machineAgents(releases []release) ([]agent, error) {
	var out []agent
	for _, r := range releases {
		for _, o := range r.objects {
			if str(o["kind"]) != "DaemonSet" {
				continue
			}
			spec := dig(o, "spec", "template", "spec")
			if chosenMachines(spec) {
				continue
			}
			name := str(dig(o, "metadata", "namespace")) + "/" + str(dig(o, "metadata", "name"))
			milli, err := podCPU(spec)
			if err != nil {
				return nil, fmt.Errorf("%s: DaemonSet %s: %v", r.file, name, err)
			}
			out = append(out, agent{name: name, where: r.file, milli: milli})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].milli != out[j].milli {
			return out[i].milli > out[j].milli
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

func chosenMachines(spec any) bool {
	selector, _ := dig(spec, "nodeSelector").(obj)
	for label := range selector {
		if label != "kubernetes.io/os" {
			return true
		}
	}
	// The terms are alternatives: one that chooses nothing admits every machine.
	terms := list(dig(spec, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"))
	for _, term := range terms {
		if !choosingTerm(term) {
			return false
		}
	}
	return len(terms) > 0
}

func choosingTerm(term any) bool {
	for _, e := range list(dig(term, "matchExpressions")) {
		operator := str(dig(e, "operator"))
		if str(dig(e, "key")) != "kubernetes.io/os" && operator != "NotIn" && operator != "DoesNotExist" {
			return true
		}
	}
	return len(list(dig(term, "matchFields"))) > 0
}

// podCPU is the CPU the scheduler sets aside for a Pod: its containers and
// sidecars (init containers that keep running) together, or, where that is
// more, one init container with the sidecars started before it.
func podCPU(spec any) (int, error) {
	sidecars, peak := 0, 0
	for _, c := range list(dig(spec, "initContainers")) {
		milli, err := containerCPU(c)
		if err != nil {
			return 0, err
		}
		if str(dig(c, "restartPolicy")) == "Always" {
			sidecars += milli
			milli = 0
		}
		peak = max(peak, sidecars+milli)
	}
	sum := sidecars
	for _, c := range list(dig(spec, "containers")) {
		milli, err := containerCPU(c)
		if err != nil {
			return 0, err
		}
		sum += milli
	}
	return max(sum, peak), nil
}

// containerCPU is the CPU request of a container in millicores. Kubernetes
// takes the limit for a request that is not written.
func containerCPU(c any) (int, error) {
	q := dig(c, "resources", "requests", "cpu")
	if q == nil {
		q = dig(c, "resources", "limits", "cpu")
	}
	if q == nil {
		return 0, nil
	}
	text := strings.TrimSpace(fmt.Sprint(q))
	number, unit := text, 1000.0
	if n, ok := strings.CutSuffix(text, "m"); ok {
		number, unit = n, 1
	}
	v, err := strconv.ParseFloat(number, 64)
	if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("container %s: the CPU quantity %q cannot be read", str(dig(c, "name")), text)
	}
	return int(math.Ceil(v * unit)), nil
}

// checkAgents returns the sum of the agents and, above the ceiling, the
// finding that names each of them.
func checkAgents(agents []agent, ceiling int) (int, []string) {
	sum := 0
	var asks []string
	for _, a := range agents {
		sum += a.milli
		asks = append(asks, fmt.Sprintf("%s %dm (%s)", a.name, a.milli, a.where))
	}
	if sum <= ceiling {
		return sum, nil
	}
	return sum, []string{fmt.Sprintf("kit-policies: AGENTS the Pods that run on every machine ask for %dm CPU together, above the ceiling of %dm: %s", sum, ceiling, strings.Join(asks, ", "))}
}
