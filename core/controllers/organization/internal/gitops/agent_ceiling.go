package gitops

import (
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"
)

// The ceiling of an Organization's agent Pods inside its plan (CTL-826,
// ADR-0051 condition 5).
//
// An agent Pod counts in the customer's plan: it carries no platform class, so
// plan-quota (scoped NotIn the platform class) charges it like every other Pod
// of the customer. On its own that lets agents fill the plan, and the next Pod
// of the customer's own Applications, also a restart, is refused. So a second
// quota, agent-quota, counts the agent Pods alone and stops them earlier.
//
// How it holds:
//   - A ResourceQuota selects Pods by PriorityClass and not by label, so agent
//     Pods carry a class of their own, OrgAgentPriorityClassName. plan-quota is
//     not changed: a Pod with this class is counted in both, and is admitted
//     only where both have room.
//   - Nothing stamps the class. The admission policy of agent Pods
//     (platform/kyverno-policies, agent-pod-admission) refuses an agent Pod
//     without exactly this class, so none stands outside the ceiling. A Pod
//     synced out of the vCluster may not carry it (org-platform-scope-synced-pods).
//   - A Pod over the ceiling is refused at creation with "exceeded quota:
//     agent-quota" and the figures. Nothing queues in the cluster: to wait for
//     room and to try again is a requirement on the program that starts agents,
//     and the present one (Agenity) calls once and ends the run. A smaller plan
//     ends no running agent; a new one is admitted once there is room again.
//   - The Pod count is an upper bound. Agents reach it only with small
//     requests: 41m and 170Mi each, with limits of 250m and 512Mi, on every
//     plan of the default offer (TestAgentCeiling_RequestsThatReachTheCount).
//
// The figures follow from the package's shape and are no field of the offer:
// so every package, also one a sovereign-admin sells, has a ceiling inside its
// quota, and a change of the plan changes it with the same render.
const (
	// OrgAgentPriorityClassName is the class every agent Pod carries. The
	// admission policy of agent Pods names the same class
	// (TestAgentCeiling_AdmissionPolicyRequiresTheClass).
	OrgAgentPriorityClassName = "catalyst-org-agent"

	// orgAgentPriorityValue is below the default 0 of the customer's
	// Applications: on a full node an Application goes first. It is above the
	// cluster-autoscaler's cutoff (-10), under which a waiting Pod adds no node.
	orgAgentPriorityValue = -1

	// AgentResourceQuotaName is the ResourceQuota that holds the ceiling.
	AgentResourceQuotaName = "agent-quota"

	// agentCeilingDoc holds the class and the quota together: either one
	// without the other bounds nothing.
	agentCeilingDoc = "agent-ceiling.yaml"

	// agentCeilingShare: the ceiling is the plan's own term divided by this.
	agentCeilingShare = 2

	// agentCeilingBytesPerPod: one Pod for each 512Mi of the memory ceiling,
	// which is one for each GiB of the plan's headline.
	agentCeilingBytesPerPod = 512 << 20
)

// agentCeiling is agent-quota's hard cap.
type agentCeiling struct {
	Pods string
	quotaHard
}

// agentCeilingOf is the ceiling of one plan: half of the plan's own term, the
// headline on limits and the guaranteed share on requests, rounded down. It
// reads the plan as sold: neither the overage mode nor what plan-quota adds for
// the given applications and the platform raises it.
func agentCeilingOf(q PlanQuota) agentCeiling {
	mem := mustQuantity(q.MemLimit)
	pods := mem.Value() / agentCeilingShare / agentCeilingBytesPerPod
	return agentCeiling{
		Pods: strconv.FormatInt(max(pods, 1), 10),
		quotaHard: quotaHard{
			RequestsCPU:    agentCPUShare(q.CPURequest),
			RequestsMemory: agentMemoryShare(q.MemRequest),
			LimitsCPU:      agentCPUShare(q.CPULimit),
			LimitsMemory:   agentMemoryShare(q.MemLimit),
		},
	}
}

func agentCPUShare(s string) string {
	q := mustQuantity(s)
	return resource.NewMilliQuantity(q.MilliValue()/agentCeilingShare, resource.DecimalSI).String()
}

func agentMemoryShare(s string) string {
	q := mustQuantity(s)
	mib := q.Value() / agentCeilingShare >> 20
	return resource.NewQuantity(mib<<20, resource.BinarySI).String()
}

const agentCeilingTemplate = `# The ceiling of this Organization's agent Pods inside its plan: a class every
# agent Pod carries and a quota that counts that class alone. {{ .ResourceQuotaName }}
# counts the same Pods, so an agent needs room in both and the rest of the plan
# stays with the customer's Applications.
#
# The class is cluster-scoped and rendered with the SAME bytes by every
# Organization's boundary tree; never pruned, so tearing one Organization down
# cannot remove it from under the others.
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: {{ .AgentPriorityClass }}
  labels:
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-agent-ceiling
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
value: {{ .AgentPriorityValue }}
globalDefault: false
preemptionPolicy: Never
description: >-
  Agent Pods of an Organization. Scopes the Organization namespace's
  {{ .AgentQuotaName }}. Below the customer's own Applications; never preempts.
---
apiVersion: v1
kind: ResourceQuota
metadata:
  name: {{ .AgentQuotaName }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/plan: {{ .PlanSlug | labelValue }}
    openova.io/managed-by: catalyst
    openova.io/quota-scope: agents
  annotations:
    openova.io/quota-formula: "half of the purchased plan (headline on limits, guaranteed share on requests); one Pod per GiB of the plan's memory"
    kustomize.toolkit.fluxcd.io/force: enabled
spec:
  scopeSelector:
    matchExpressions:
      - scopeName: PriorityClass
        operator: In
        values:
          - {{ .AgentPriorityClass }}
  hard:
    pods: "{{ .AgentCeiling.Pods }}"
    requests.cpu: "{{ .AgentCeiling.RequestsCPU }}"
    requests.memory: "{{ .AgentCeiling.RequestsMemory }}"
    limits.cpu: "{{ .AgentCeiling.LimitsCPU }}"
    limits.memory: "{{ .AgentCeiling.LimitsMemory }}"
`
