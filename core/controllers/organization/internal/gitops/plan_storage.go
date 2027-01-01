package gitops

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
)

// ─── The storage of the Organization's namespace, counted against its plan ──
//
// The host `<slug>` namespace holds volumes of three kinds, and a
// ResourceQuota cannot tell them apart (a storage term has no scope):
//
//   - what the platform runs there: the vCluster's own data volume and the
//     volumes of the per-Organization platform stack;
//   - what every Organization is given without choosing it: the website's
//     database and the mail server, at the size their charts order;
//   - what the customer orders: a larger website, another Application, a
//     claim synced out of the vCluster.
//
// On a Sovereign of more than one region each website's database has further
// copies that the platform adds (ADR-0054). They belong to the second kind at
// the size they really have, for every website (Inputs.PlatformStandbys).
//
// plan-storage is therefore sized by the rule plan-quota and platform-quota
// already follow for pods: the plan's disk as sold, plus the first two kinds
// at the figure of the source that creates each volume. What is left for the
// third kind is exactly the disk the plan sells. It is an object of its own
// because plan-quota and platform-quota are scoped by PriorityClass, and
// Kubernetes admits only pod resources under a scope.
//
// The in-vCluster quota app-storage stays: it refuses a claim where the
// Application that made it runs, this one bounds the namespace as a whole.
// Lowering the figure deletes nothing: only a NEW or a larger claim is refused
// while the namespace is above it.
const (
	// PlanStorageQuotaName is the host ResourceQuota of the namespace's storage.
	PlanStorageQuotaName = "plan-storage"
	planStorageQuotaDoc  = "planstorage.yaml"
)

// volumesOf sums the volumes of the workloads of stack.
func volumesOf(stack []platformStackWorkload) resource.Quantity {
	var sum resource.Quantity
	for _, w := range stack {
		for _, v := range w.Volumes {
			sum.Add(mustQuantity(v))
		}
	}
	return sum
}

// platformStorage is what the platform's own volumes hold in the namespace:
// the vCluster's and the stack's, with the rows of the optional releases that
// run (retiringIn). When the namespace's pods could not be listed every
// optional release counts, so the figure never falls below volumes in use.
func platformStorage(in Inputs) resource.Quantity {
	optional := retiringIn(in)
	if in.CreditUnknown {
		optional = optionalReleases()
	}
	stack, _ := modelledPlatform(optional)
	sum := volumesOf(stack)
	sum.Add(vclusterPodOverhead.Storage)
	return sum
}

// planStorageHard is requests.storage of plan-storage: planDisk (quotaDiskFor:
// the package's disk, or the grow ceiling) plus the platform's volumes plus
// the given applications' volumes. text states the terms for the annotation.
func planStorageHard(planDisk string, in Inputs) (hard, text string) {
	platform := platformStorage(in)
	given := volumesOf(includedStack)
	if in.PairedRegions {
		given.Add(standbyStorage(in.PlatformStandbys))
	}
	sum := mustQuantity(planDisk)
	sum.Add(platform)
	sum.Add(given)
	text = fmt.Sprintf("plan=%s platform=%s given=%s", planDisk, platform.String(), given.String())
	if live := in.LivePlanStorageHard["requests.storage"]; in.PairedRegions && in.StandbysUnknown && live != "" {
		if floor := mustQuantity(live); floor.Cmp(sum) > 0 {
			return floor.String(), text + " held at the live figure"
		}
	}
	return sum.String(), text
}

// standbyStorage is the room for the copies of the websites' databases that
// the platform adds: what they hold, and never less than those of the one
// website every Organization is given, which may not run yet.
func standbyStorage(live resource.Quantity) resource.Quantity {
	first := volumesOf(includedStackIn(true))
	first.Sub(volumesOf(includedStack))
	if live.Cmp(first) > 0 {
		return live
	}
	return first
}

const planStorageQuotaTemplate = `# The storage of this Organization's namespace, counted against its plan: the
# plan's disk, plus the volumes the platform runs here (the vCluster's and the
# platform stack's) and the volumes of the website and mail server every
# Organization is given, each at the size its chart orders. What remains for
# what the customer orders is the disk the plan sells. Unscoped, because
# Kubernetes counts storage only in a quota without a scope.
#   {{ .PlanStorageText }}
apiVersion: v1
kind: ResourceQuota
metadata:
  name: {{ .PlanStorageQuotaName }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/plan: {{ .PlanSlug | labelValue }}
    openova.io/managed-by: catalyst
  annotations:
    openova.io/quota-formula: "the plan's disk + the platform's own volumes + the volumes of what every Organization is given"
    openova.io/storage-terms: {{ .PlanStorageText | quote }}
    openova.io/overage-mode: {{ .EffectiveOverageMode | quote }}
{{- if .OverageStoppedUntil }}
    openova.io/overage-stopped-until: {{ .OverageStoppedUntil | quote }}
{{- end }}
spec:
  hard:
    requests.storage: "{{ .PlanStorageHard }}"
`

// includedStackIn is includedStack on a Sovereign of one region (paired
// false) or of several, where the website's database runs pairedStandbys
// further instances (ADR-0054).
func includedStackIn(paired bool) []platformStackWorkload {
	if !paired {
		return includedStack
	}
	stack := append([]platformStackWorkload(nil), includedStack...)
	for _, p := range includedStack {
		if p.Name == websiteDatabasePod {
			for range pairedStandbys {
				stack = append(stack, p)
			}
		}
	}
	return stack
}
