package gitops

// The organization-controller sizes an Organization from the committed offer
// (BSS-103): the package its plan slug names in the offer document the
// Reconciler passes as Inputs.Offer, the offer's smallest package for a slug
// the offer does not sell, and the package's grow block for grow mode. Every
// expected figure below is worked out by hand from the document the test
// publishes, never read back from the render.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// planQuotaTable, growCeilingPlan and planQuota keep the older tests of this
// package reading the default offer the way they did before the offer became
// an input: the per-slug quota of every default package, the largest default
// package and the cap of a slug in the default offer.
var planQuotaTable = func() map[string]PlanQuota {
	table := map[string]PlanQuota{}
	for _, p := range offer.Default().Packages {
		table[p.Slug] = quotaOf(p)
	}
	return table
}()

const growCeilingPlan = "xl"

func planQuota(planSlug string) PlanQuota { return planQuotaIn(nil, planSlug) }

// publishedOffer is the default offer changed by mutate, hashed again and
// parsed, as the BSS publish step would commit it.
func publishedOffer(t *testing.T, mutate func(doc map[string]any)) *offer.Document {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(offer.Default().Raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offer.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	doc["content_hash"] = h
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	d, err := offer.Parse(b)
	if err != nil {
		t.Fatalf("the published variant does not parse: %v", err)
	}
	return d
}

// offerPkg is the package with the sku in a decoded offer document.
func offerPkg(t *testing.T, doc map[string]any, sku string) map[string]any {
	t.Helper()
	for _, p := range doc["packages"].([]any) {
		if m := p.(map[string]any); m["sku"] == sku {
			return m
		}
	}
	t.Fatalf("no package %s in the offer", sku)
	return nil
}

func setShape(t *testing.T, doc map[string]any, sku, vcpu, mem, disk string) {
	t.Helper()
	offerPkg(t, doc, sku)["shape"] = map[string]any{"vcpu": vcpu, "memory_gb": mem, "disk_gb": disk}
}

func setGrow(t *testing.T, doc map[string]any, sku string, allowed bool, ceiling map[string]any) {
	t.Helper()
	offerPkg(t, doc, sku)["grow"] = map[string]any{"allowed": allowed, "ceiling": ceiling, "overage_rates": []any{}}
}

func renderOffer(t *testing.T, d *offer.Document, plan, mode, cpu, mem, disk string) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
		OverageMode: mode, GrowCeilingCPU: cpu, GrowCeilingMemory: mem, GrowCeilingDisk: disk, Offer: d, OpenBaoListenerStage: "tls"})
	if err != nil {
		t.Fatalf("Render(plan=%q mode=%q): %v", plan, mode, err)
	}
	return out
}

func storageHard(t *testing.T, out map[string][]byte) string {
	t.Helper()
	var d storageQuotaDoc
	raw, ok := out["vcluster/apps/"+appStorageQuotaDoc]
	if !ok {
		t.Fatalf("no vcluster/apps/%s rendered", appStorageQuotaDoc)
	}
	if err := yaml.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d.Spec.Hard["requests.storage"]
}

// renderDigest is the sha256 of a render: every file name and its bytes, in
// file-name order, each followed by a NUL.
func renderDigest(out map[string][]byte) string {
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write(out[k])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// podSecurityLabels are the three lines the Organization namespace gained after
// the digests below were taken (CMP-068).
var podSecurityLabels = []string{
	"    pod-security.kubernetes.io/enforce: baseline\n",
	"    pod-security.kubernetes.io/enforce-version: latest\n",
	"    pod-security.kubernetes.io/warn: restricted\n",
}

// withoutPodSecurityLabels is a copy of a render with each of the three lines
// removed once from vcluster/namespace.yaml. It fails the test when the
// namespace does not carry each line exactly once, so a digest of the copy
// proves the render is the older bytes plus exactly those three lines.
func withoutPodSecurityLabels(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	ns := string(out["vcluster/namespace.yaml"])
	for _, l := range podSecurityLabels {
		if n := strings.Count(ns, l); n != 1 {
			t.Fatalf("vcluster/namespace.yaml carries %q %d times, want once", strings.TrimSpace(l), n)
		}
		ns = strings.Replace(ns, l, "", 1)
	}
	cp["vcluster/namespace.yaml"] = []byte(ns)
	return cp
}

// listenerTLSEdits are the edits SEC-330 made to the rendered bytes, each a
// pair of the text the render carries now and the text it carried before:
// the store's netpol egress moved to the TLS listener, 8202, and the
// Organization's SecretStore dials https and trusts the listener CA.
var listenerTLSEdits = [][2]string{
	{"    # library (platform/secrets-lib) log in and write at OpenBao on the ports\n" +
		"    # it serves at the listener stage (SEC-330, storetls.ServedPorts): the plain\n" +
		"    # 8200 and the TLS 8202 at the two transitional stages, where a chart pinned\n" +
		"    # before the stage still dials 8200, and 8202 alone at tls. They dial it\n" +
		"    # here at openbao.openbao.svc and at a peer at openbao-<peer>.openbao.svc,\n" +
		"    # which ClusterMesh routes to that region's server Pods. The cluster label term\n",
		"    # library (platform/secrets-lib) log in and write at OpenBao on 8200, here\n" +
			"    # at openbao.openbao.svc and at a peer at openbao-<peer>.openbao.svc, which\n" +
			"    # ClusterMesh routes to that region's server Pods. The cluster label term\n"},
	{"# only the stage's ports. The pods the vCluster syncs", "# only 8200. The pods the vCluster syncs"},
	{"- port: \"8202\"\n              protocol: TCP", "- port: \"8200\"\n              protocol: TCP"},
	{"      server: \"https://openbao.openbao.svc.cluster.local:8202\"\n" +
		"      caProvider:\n        type: ConfigMap\n        name: openbao-listener-trust\n        key: ca.crt\n",
		"      server: \"http://openbao.openbao.svc.cluster.local:8200\"\n"},
}

// listenerTrustDoc starts the mirror ConfigMap SEC-330 appended to the
// Organization's store file, the last document of that file and of its copy.
const listenerTrustDoc = "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: openbao-listener-trust\n"

// withoutListenerTLS returns a copy of out with the SEC-330 edits undone in
// every file that carries them (the region baseline trees copy the host
// files, addRegionBaselineTrees). It fails when an edit or the ConfigMap
// document is not in the render, so a digest of the copy proves the render is
// the older bytes plus exactly those edits.
func withoutListenerTLS(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	for _, e := range listenerTLSEdits {
		n := 0
		for k, v := range cp {
			if c := strings.Count(string(v), e[0]); c > 0 {
				n += c
				cp[k] = []byte(strings.ReplaceAll(string(v), e[0], e[1]))
			}
		}
		if n == 0 {
			t.Fatalf("the render does not carry %q", e[0])
		}
	}
	n := 0
	for k, v := range cp {
		if i := strings.Index(string(v), listenerTrustDoc); i >= 0 {
			n++
			cp[k] = v[:i]
		}
	}
	if n == 0 {
		t.Fatal("no file carries the listener trust Certificate")
	}
	return cp
}

// agentRuntimeEdits are the edits the agent runtime's own release (AIP-622)
// made to the bytes of an Organization without one, each a pair of the text the
// render carries now and the text it carried before: the callers rule admits
// the Substrate's egress gateway instead of all of ate-system, and the platform
// class recognises the runtime's pods.
var agentRuntimeEdits = [][2]string{
	{"    # only: catalyst-api, ops-records, and the Substrate's egress gateway in\n" +
		"    # ate-system, through which the agents call. The workers of every\n" +
		"    # Organization run in ate-system too and are not admitted. The install's\n",
		"    # only: catalyst-api, ops-records, and the agent substrate in ate-system,\n" +
			"    # the callers rule measured by test T10 of that spike. The install's\n"},
	{"            k8s:io.kubernetes.pod.namespace: ate-system\n            k8s:app: atenet-egress\n",
		"            k8s:io.kubernetes.pod.namespace: ate-system\n"},
	{"  bp-openclaw, bp-agenity, bp-kagent, oidc-gate and their Helm hook Jobs).\n" +
		"  Scopes the Organization namespace's platform-quota; plan-quota carries every\n" +
		"  other pod.\n",
		"  bp-openclaw, bp-agenity, oidc-gate and their Helm hook Jobs). Scopes the\n" +
			"  Organization namespace's platform-quota; plan-quota carries every other pod.\n"},
	{", 'bp-kagent']", "]"},
	{"\n        variables.labels[?'cnpg.io/cluster'].orValue('').endsWith('bp-kagent-postgres') ||", ""},
}

// withoutAgentRuntime returns a copy of out with agentRuntimeEdits undone. It
// fails when an edit is not in the render.
func withoutAgentRuntime(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	for _, e := range agentRuntimeEdits {
		n := 0
		for k, v := range cp {
			if c := strings.Count(string(v), e[0]); c > 0 {
				n += c
				cp[k] = []byte(strings.ReplaceAll(string(v), e[0], e[1]))
			}
		}
		if n == 0 {
			t.Fatalf("the render does not carry %q", e[0])
		}
	}
	return cp
}

// clusterDNSPeers are the lines that bind the DNS egress rule of the
// Organization's NetworkPolicy to the DNS pods; the older rule was the bare
// port list with the comment dnsAnyAddress.
const clusterDNSPeers = "    # DNS resolution: the DNS pods of the cluster and of the virtual cluster,\n" +
	"    # and no other address.\n" +
	"    - to:\n" +
	"        - namespaceSelector:\n" +
	"            matchLabels:\n" +
	"              kubernetes.io/metadata.name: kube-system\n" +
	"          podSelector:\n" +
	"            matchLabels:\n" +
	"              k8s-app: kube-dns\n" +
	"        - namespaceSelector:\n" +
	"            matchLabels:\n" +
	"              kubernetes.io/metadata.name: kube-system\n" +
	"          podSelector:\n" +
	"            matchLabels:\n" +
	"              k8s-app: vcluster-kube-dns\n" +
	"      ports:\n"

const dnsAnyAddress = "    # DNS resolution (cluster CoreDNS).\n    - ports:\n"

// withoutClusterDNSPeers returns a copy of out with that one edit undone in
// every file that carries it. It fails when no file does, so a digest of the
// copy proves the render is the older bytes plus exactly that edit.
func withoutClusterDNSPeers(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	n := 0
	for k, v := range out {
		n += strings.Count(string(v), clusterDNSPeers)
		cp[k] = []byte(strings.ReplaceAll(string(v), clusterDNSPeers, dnsAnyAddress))
	}
	if n == 0 {
		t.Fatal("no file binds the DNS egress rule to the DNS pods")
	}
	return cp
}

// agentPodExclusion is what the shared definition of the customer's components
// added to the Policy that stamps the platform class: an agent Pod gets none.
// The render holds the retiring releases too, whose own exclusion stood there
// before.
const agentPodExclusion = "orValue('') in ['agent-pod', 'per-user-pod'])"

const retiringExclusion = "orValue('') in ['per-user-pod'])"

// withoutAgentPodExclusion returns a copy of out with that one entry
// undone. It fails unless the render carries it exactly once.
func withoutAgentPodExclusion(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	n := 0
	for k, v := range out {
		n += strings.Count(string(v), agentPodExclusion)
		cp[k] = []byte(strings.ReplaceAll(string(v), agentPodExclusion, retiringExclusion))
	}
	if n != 1 {
		t.Fatalf("the agent Pods are left out of the platform scope %d times, want once", n)
	}
	return cp
}

// withoutAgentPodNetwork returns a copy of out without the two documents of the
// agent Pod's network (SEC-627) and their lines in the index of the host-side
// tree. It fails unless the shared tree and the other regions' copy carry each
// exactly once.
func withoutAgentPodNetwork(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := maps.Clone(out)
	for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
		index := dir + "/kustomization.yaml"
		for _, doc := range []string{agentPodFenceDoc, agentPodWorkspaceDoc} {
			line := "  - " + doc + "\n"
			if _, ok := cp[dir+"/"+doc]; !ok || strings.Count(string(cp[index]), line) != 1 {
				t.Fatalf("%s: %s is not rendered and indexed exactly once", dir, doc)
			}
			delete(cp, dir+"/"+doc)
			cp[index] = []byte(strings.Replace(string(cp[index]), line, "", 1))
		}
	}
	return cp
}

// withoutPlanStorage returns a copy of out without the quota of the namespace's
// storage (SVC-672), its line in the index, and the two texts that name it: the
// annotation of app-storage and the note of a grow ceiling. It fails unless the
// quota is rendered and indexed exactly once and app-storage names it.
func withoutPlanStorage(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	const index, line = "vcluster/kustomization.yaml", "  - " + planStorageQuotaDoc + "\n"
	if _, ok := out["vcluster/"+planStorageQuotaDoc]; !ok || strings.Count(string(out[index]), line) != 1 {
		t.Fatalf("%s is not rendered and indexed exactly once", planStorageQuotaDoc)
	}
	back := strings.NewReplacer(
		"the host namespace as a whole is counted by "+PlanStorageQuotaName,
		"the platform stack's volumes live on the host namespace and are not counted",
		`#   usage above the headline is billed in arrears by BSS; the namespace's
#   storage is counted by `+PlanStorageQuotaName+"\n",
		`#   usage above the headline is billed in arrears by BSS; no storage cap
#   here (the platform stack's own volumes share this namespace) - the
#   customer's application storage is capped inside the vCluster
#   (apps/storagequota.yaml)
`)
	cp, named := make(map[string][]byte, len(out)), 0
	for k, v := range out {
		if k == "vcluster/"+planStorageQuotaDoc {
			continue
		}
		named += strings.Count(string(v), "counted by "+PlanStorageQuotaName+"\"")
		cp[k] = []byte(back.Replace(string(v)))
	}
	if named == 0 {
		t.Fatalf("app-storage does not name %s", PlanStorageQuotaName)
	}
	cp[index] = []byte(strings.Replace(string(cp[index]), line, "", 1))
	return cp
}

// agentCeilingEdits are the places of the synced-pods policy that name the
// agent Pods' class beside the platform's (CTL-826), each with the text it
// replaced.
var agentCeilingEdits = [][2]string{
	{OrgPlatformPriorityClassName + " or " + OrgAgentPriorityClassName + ".", OrgPlatformPriorityClassName + "."},
	{"!(object.spec.?priorityClassName.orValue('') in ['" + OrgPlatformPriorityClassName + "', '" + OrgAgentPriorityClassName + "'])",
		"object.spec.?priorityClassName.orValue('') != '" + OrgPlatformPriorityClassName + "'"},
}

// withoutAgentCeiling returns a copy of out without the agent Pods' ceiling
// (CTL-826): its document, its line in the index of the boundary tree, and its
// class in the synced-pods policy. It fails unless each of them is there.
func withoutAgentCeiling(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	const index, line = "vcluster/kustomization.yaml", "  - " + agentCeilingDoc + "\n"
	cp := maps.Clone(out)
	if _, ok := cp["vcluster/"+agentCeilingDoc]; !ok || strings.Count(string(cp[index]), line) != 1 {
		t.Fatalf("%s is not rendered and indexed exactly once", agentCeilingDoc)
	}
	delete(cp, "vcluster/"+agentCeilingDoc)
	cp[index] = []byte(strings.Replace(string(cp[index]), line, "", 1))
	for _, e := range agentCeilingEdits {
		n := 0
		for k, v := range cp {
			if c := strings.Count(string(v), e[0]); c > 0 {
				n += c
				cp[k] = []byte(strings.ReplaceAll(string(v), e[0], e[1]))
			}
		}
		if n == 0 {
			t.Fatalf("the synced-pods policy does not say %q", e[0])
		}
	}
	return cp
}

// wrapperHead is what the wrapper chart added to the virtual cluster's values:
// the one key every value lies below.
const wrapperHead = `    # The Blueprint chart wraps the upstream chart as its subchart
    # vcluster: every value below belongs to that subchart.
    vcluster:
`

// chartNameNote is the comment above the release's chart name.
const chartNameNote = `      # The upstream chart's name is also the name of the Blueprint chart over it.
      # helm-controller uninstalls a release whose chart name changes, and with
      # it the virtual cluster and its volumes: never change this line.
`

// withoutWrapperChart takes the wrapper chart out of the virtual cluster's
// release: its two comments, and every value two columns to the left. So the
// digests also hold that the wrapper changed no value and nothing above the
// values, the release's identity included.
func withoutWrapperChart(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	const file = "vcluster/vcluster.yaml"
	head, values, ok := strings.Cut(string(out[file]), wrapperHead)
	if !ok || strings.Count(head, chartNameNote) != 1 {
		t.Fatal("the virtual cluster's release does not install the wrapper chart with its values below the key vcluster")
	}
	lines := strings.SplitAfter(values, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if !strings.HasPrefix(l, "      ") {
			t.Fatalf("%s: %q lies outside the key vcluster", file, l)
		}
		lines[i] = l[2:]
	}
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	cp[file] = []byte(strings.Replace(head, chartNameNote, "", 1) + strings.Join(lines, ""))
	return cp
}

// notificationEgress is the rule that opens the way to the notification service
// (SVC-612).
const notificationEgress = `    # THE NOTIFICATION SERVICE (SVC-612): a product of the Organization sends
    # its own notices with the token of its service account in this namespace.
    # Only the service's Pods, only its port, in the primary region behind a
    # global Service. It is no entry of agentPlaneServices on purpose: the
    # service checks a token at the API server of the host, which knows no
    # token of a vCluster, so the organization fence keeps denying the way to
    # the pods the vCluster syncs.
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: notification
            k8s:app.kubernetes.io/name: notification
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
`

// withoutNotificationEgress returns a copy of out without that rule in every
// file that carries it. It fails when no file does.
func withoutNotificationEgress(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	n := 0
	for k, v := range out {
		n += strings.Count(string(v), notificationEgress)
		cp[k] = []byte(strings.ReplaceAll(string(v), notificationEgress, ""))
	}
	if n == 0 {
		t.Fatal("no file opens the way to the notification service")
	}
	return cp
}

// provisioningRule is the right of the provisioning service in the
// Organization's namespace, one Secret by name; provisioningRuleBefore is
// the text that the digests below were taken with.
const (
	provisioningRule = `    # The one Secret the funnel reads here: it waits, by get, until the
    # vCluster has written its kubeconfig (region_local.go, its only
    # producer). It writes no Secret through the API.
    resources: ["secrets"]
    resourceNames: ["tenant-SLUG-kubeconfig"]
    verbs: ["get"]
`
	provisioningRuleBefore = `    # Read only. The funnel writes no Secret through the API: it only waits
    # for tenant-<slug>-kubeconfig (written by the vCluster, region_local.go,
    # its only producer). The funnel's own copy of this Role (provisioning
    # gitops.go) grants the same verbs.
    resources: ["secrets"]
    verbs: ["get", "list", "watch"]
`
	// provisioningMirrorRead is its right to the copy in flux-system.
	provisioningMirrorRead = `---
# The provisioning service waits until the copy in flux-system holds the
# kubeconfig: it may get this one Secret there, and no other.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: provisioning-tenant-SLUG-kubeconfig
  namespace: flux-system
  labels:
    openova.io/organization: SLUG
    openova.io/managed-by: catalyst
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["tenant-SLUG-kubeconfig"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: provisioning-tenant-SLUG-kubeconfig
  namespace: flux-system
  labels:
    openova.io/organization: SLUG
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: provisioning-tenant-SLUG-kubeconfig
subjects:
  - kind: ServiceAccount
    name: provisioning
    namespace: org-services
`
)

// withoutNamedSecretReads returns a copy of out with the rights of the
// provisioning service to Secrets as they were. It fails when a file lacks one.
func withoutNamedSecretReads(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	named, mirror := 0, 0
	slug := string(regexp.MustCompile(`tenant-([a-z0-9-]+)-kubeconfig`).FindSubmatch(out["vcluster/"+kubeconfigMirrorDoc])[1])
	role, copied := strings.ReplaceAll(provisioningRule, "SLUG", slug), strings.ReplaceAll(provisioningMirrorRead, "SLUG", slug)
	for k, v := range out {
		named += strings.Count(string(v), role)
		mirror += strings.Count(string(v), copied)
		cp[k] = []byte(strings.ReplaceAll(strings.ReplaceAll(string(v), role, provisioningRuleBefore), copied, ""))
	}
	if named == 0 || mirror != 1 {
		t.Fatalf("the right to the kubeconfig by name stands %d times in the Organization's namespace and %d times in flux-system", named, mirror)
	}
	return cp
}

// withoutKindLabel returns a copy of out without the namespace's label of the
// Organization's kind, which it requires once, as a customer's.
func withoutKindLabel(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	const file, label = "vcluster/namespace.yaml", "    openova.io/organization-kind: customer\n"
	if n := strings.Count(string(out[file]), label); n != 1 {
		t.Fatalf("%s carries the label of the kind %d times, want once", file, n)
	}
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	cp[file] = []byte(strings.Replace(string(out[file]), label, "", 1))
	return cp
}

// withoutModelTrialFence takes the fence of the model trial (AIP-620) out of both
// host-apps trees and their indexes, and requires it in each of the four places.
func withoutModelTrialFence(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := maps.Clone(out)
	for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
		doc, index, entry := dir+"/"+modelTrialFenceDoc, dir+"/kustomization.yaml", "  - "+modelTrialFenceDoc+"\n"
		if _, ok := cp[doc]; !ok || strings.Count(string(cp[index]), entry) != 1 {
			t.Fatalf("%s is not rendered and listed once in %s", modelTrialFenceDoc, dir)
		}
		delete(cp, doc)
		cp[index] = []byte(strings.Replace(string(cp[index]), entry, "", 1))
	}
	return cp
}

// withoutDatabaseArchive takes the way from the databases to their backups
// (SOV-689) out of both host-apps trees and their indexes, and requires it in
// each of the four places.
func withoutDatabaseArchive(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := maps.Clone(out)
	for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
		doc, index, entry := dir+"/"+databaseArchiveDoc, dir+"/kustomization.yaml", "  - "+databaseArchiveDoc+"\n"
		if _, ok := cp[doc]; !ok || strings.Count(string(cp[index]), entry) != 1 {
			t.Fatalf("%s is not rendered and listed once in %s", databaseArchiveDoc, dir)
		}
		delete(cp, doc)
		cp[index] = []byte(strings.Replace(string(cp[index]), entry, "", 1))
	}
	return cp
}

// withoutControllerSecretReads takes the controller's own rights to an
// Organization's Secrets (SEC-670) out of the boundary tree and its index, and
// requires them there.
func withoutControllerSecretReads(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := maps.Clone(out)
	doc, index, entry := "vcluster/"+controllerSecretsRBACDoc, "vcluster/kustomization.yaml", "  - "+controllerSecretsRBACDoc+"\n"
	if _, ok := cp[doc]; !ok || strings.Count(string(cp[index]), entry) != 1 {
		t.Fatalf("%s is not rendered and listed once", doc)
	}
	delete(cp, doc)
	cp[index] = []byte(strings.Replace(string(cp[index]), entry, "", 1))
	return cp
}

// TestRender_DefaultOfferIsByteIdentical: a Sovereign with no published offer
// (Inputs.Offer nil) and one whose committed offer is the default document
// render the same bytes for every plan and mode, and those bytes are the ones
// the controller rendered before the offer became an input: each digest below
// was taken from the render at 90b8d922d7, the commit before BSS-103, with the
// one later change to those bytes applied: the Organization's SecretStore on
// external-secrets.io/v1 instead of v1beta1 (SEC-262). So moving to the
// committed offer changes nothing until an offer is published. The
// digest is taken without the namespace's three pod security labels, which came
// later (CMP-068); withoutPodSecurityLabels requires each of them once. It is
// also taken without the store's listener TLS, which came later (SEC-330);
// withoutListenerTLS requires each of its edits. It is taken without the
// DNS pods the egress rule for port 53 is bound to, which came later as well;
// withoutClusterDNSPeers requires them. It is taken without the wrapper chart
// of the virtual cluster; withoutWrapperChart requires it. It is taken
// without the label of the Organization's kind; withoutKindLabel requires it.
// It is taken without the exclusion of the agent Pods from the platform scope;
// withoutAgentPodExclusion requires it. It is taken without the two documents
// of the agent Pod's network; withoutAgentPodNetwork requires them. It is taken
// without the rule to the notification service (SVC-612);
// withoutNotificationEgress requires it. It is taken with the rights of the
// provisioning service to Secrets as they were; withoutNamedSecretReads requires
// the named ones. It is taken without the quota of the namespace's storage
// (SVC-672); withoutPlanStorage requires it. It is taken without the fence of the
// model trial; withoutModelTrialFence requires it. It is taken without the
// agent Pods' ceiling (CTL-826); withoutAgentCeiling requires it. It is taken
// without the controller's own rights to Secrets (SEC-670);
// withoutControllerSecretReads requires them. It is taken without the way from
// the databases to their backups; withoutDatabaseArchive requires it. Last, an
// Organization may have an agent runtime; withoutAgentRuntime requires what that
// changed for one without.
func TestRender_DefaultOfferIsByteIdentical(t *testing.T) {
	t.Parallel()
	committed, err := offer.Parse(offer.Default().Raw)
	if err != nil {
		t.Fatal(err)
	}
	if committed == offer.Default() {
		t.Fatal("vacuity: the committed copy is the default pointer itself")
	}
	for _, c := range []struct{ plan, mode, cpu, mem, disk, digest string }{
		{"s", OverageModeCapped, "", "", "", "3bf65c5f52bd51bf2cc39428d54bd58e8ad6b439b27158d1b87c91712bcad2e9"},
		{"s", OverageModeGrow, "", "", "", "d8c8347f285acf337dc7a51a1f0871a4cba8358e54b15b93a88c5ffe2f3bc094"},
		{"s", OverageModeGrow, "3", "6Gi", "40Gi", "05894793cddd3aac88a6996dff25b4ad40ea7505320f9f0efa452789404c6c37"},
		{"m", OverageModeCapped, "", "", "", "de60b85e24785dfcf9cbd411cfe5e041d19d33fa6976f372d83b87c1c64b5c71"},
		{"m", OverageModeGrow, "", "", "", "fe61f0fea8847fca1c8cbe9bccc5e8fe7959d693780c3f3cee3498a205255039"},
		{"m", OverageModeGrow, "3", "6Gi", "40Gi", "55cee989e211e64857b2d6790e859ea9051dba87c71873cfff927d7b91670b42"},
		{"l", OverageModeCapped, "", "", "", "a80f82c30380a9ce8f93ef4fefc3815fa42ec170e1da6cd7cd3a7ea810e8db14"},
		{"l", OverageModeGrow, "", "", "", "3c0e125ab91183a14a28666d9cd3f40eed63563112f531241923f1492a925ee6"},
		{"l", OverageModeGrow, "3", "6Gi", "40Gi", "1aff679cb657182eb3832426770665c466e54578cb70880fd507ec10cf4b0e45"},
		{"xl", OverageModeCapped, "", "", "", "a87e9c558583ec009edc0eb51c0f9da4fe7b74505eb5a57c17936daeaf14f85f"},
		{"xl", OverageModeGrow, "", "", "", "d979f0c3ed16890727da879a86f0bca86032cf5e6b8a43693b4ef47d9957d5f3"},
		{"xl", OverageModeGrow, "3", "6Gi", "40Gi", "82e2da950380f72f42c8a226ccc402735b13c827b878d5db221477c884bf37a1"},
		{"", OverageModeCapped, "", "", "", "d960b137be0e0778ab8700b1c0c2d95e92992a299ce146095cf50cf64ad649c8"},
		{"", OverageModeGrow, "", "", "", "e4309d9403f8e7bd10a86f870c00d0679a97476521a4aa7e6d53b544a90fcf9e"},
		{"", OverageModeGrow, "3", "6Gi", "40Gi", "66a7a9ad713feb33b54fa5529e9b52168e3a9736c5a773cc886752397c6be53f"},
		{"flexi", OverageModeCapped, "", "", "", "09d6b3e37f16ff5fa191d47e1442a5b47dfc27ddd95b02bf6edcb241e47de5ea"},
		{"flexi", OverageModeGrow, "", "", "", "09d6b3e37f16ff5fa191d47e1442a5b47dfc27ddd95b02bf6edcb241e47de5ea"},
		{"flexi", OverageModeGrow, "3", "6Gi", "40Gi", "7473f43611fba3ac9082d5b8666e9dca805e1f2ac5adbac0652739717a61d89f"},
		{"zz", OverageModeCapped, "", "", "", "5a43a77c4f9b04fe5412e18a4cb7fed91fcc4a02c8b6f372f5b1dc3878ea0511"},
		{"zz", OverageModeGrow, "", "", "", "4d57e4bc42a0351de3effeb480fea251b29dce3c302a3099e51783d9c8988b8a"},
		{"zz", OverageModeGrow, "3", "6Gi", "40Gi", "8f35315bf9ff6f2e424630e720eae0b9cabdf5787f225176234042bb86eab568"},
	} {
		a := renderOffer(t, nil, c.plan, c.mode, c.cpu, c.mem, c.disk)
		b := renderOffer(t, committed, c.plan, c.mode, c.cpu, c.mem, c.disk)
		if len(a) == 0 || !reflect.DeepEqual(a, b) {
			t.Errorf("plan %q mode %q ceiling %q: the render with the default document differs from the one without an offer", c.plan, c.mode, c.cpu)
		}
		if got := renderDigest(withoutAgentRuntime(t, withoutAgentPodNetwork(t, withoutAgentPodExclusion(t, withoutWrapperChart(t, withoutClusterDNSPeers(t, withoutListenerTLS(t, withoutPodSecurityLabels(t, withoutKindLabel(t, withoutNotificationEgress(t, withoutNamedSecretReads(t, withoutPlanStorage(t, withoutAgentCeiling(t, withoutModelTrialFence(t, withoutControllerSecretReads(t, withoutDatabaseArchive(t, a)))))))))))))))); got != c.digest {
			t.Errorf("plan %q mode %q ceiling %q: render digest %s, want %s (the bytes before BSS-103)", c.plan, c.mode, c.cpu, got, c.digest)
		}
	}
	rq := parseRQ(t, renderOffer(t, nil, "m", OverageModeCapped, "", "", ""))
	if got := rq.Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=2 memory=4Gi" {
		t.Errorf("default m plan-cap = %q, want cpu=2 memory=4Gi (default-offer.json M)", got)
	}
}

// TestRender_PublishedOfferSizesThePlanQuota: a published shape of M (3 vCPU,
// 6 GB, 60 GB) sizes M's plan term, its guaranteed share (3000m/6, 6Gi/3)
// and its app-storage cap; the other packages keep theirs. The quota's
// spec.hard is the plan term (500m / 2048Mi requests, 3000m / 6144Mi limits)
// plus the CoreDNS budget (20m / 64Mi, 1000m / 170Mi) plus the included
// credit of the default classes (449m / 1409Mi, 2625m / 4096Mi). The
// LimitRange default limit is the headline over eight (3000m/8 = 375m,
// 6144Mi/8 = 768Mi) and the default request that over the overcommit ratio,
// rounded up (375m/6 = 63m, 768Mi/3 = 256Mi).
func TestRender_PublishedOfferSizesThePlanQuota(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) { setShape(t, doc, "plan.m", "3", "6", "60") })
	out := renderOffer(t, d, "m", OverageModeCapped, "", "", "")
	rq := parseRQ(t, out)
	for k, want := range map[string]string{
		"openova.io/plan-cap":               "cpu=3 memory=6Gi",
		"openova.io/plan-guaranteed-cpu":    "500m",
		"openova.io/plan-guaranteed-memory": "2048Mi",
	} {
		if got := rq.Metadata.Annotations[k]; got != want {
			t.Errorf("published m %s = %q, want %q", k, got, want)
		}
	}
	for k, want := range map[string]string{
		"requests.cpu":    "969m",
		"requests.memory": "3521Mi",
		"limits.cpu":      "6625m",
		"limits.memory":   "10410Mi",
	} {
		if got := rq.Spec.Hard[k]; got != want {
			t.Errorf("published m spec.hard %s = %q, want %q", k, got, want)
		}
	}
	lr := parseLR(t, out)
	if len(lr.Spec.Limits) == 0 {
		t.Fatal("published m: the LimitRange has no limits")
	}
	if got := lr.Spec.Limits[0].DefaultRequest; got["cpu"] != "63m" || got["memory"] != "256Mi" {
		t.Errorf("published m LimitRange defaultRequest = %v, want cpu 63m memory 256Mi", got)
	}
	if got := lr.Spec.Limits[0].Default; got["cpu"] != "375m" || got["memory"] != "768Mi" {
		t.Errorf("published m LimitRange default = %v, want cpu 375m memory 768Mi", got)
	}
	if got := storageHard(t, out); got != "60Gi" {
		t.Errorf("published m requests.storage = %q, want 60Gi", got)
	}
	if got := parseRQ(t, renderOffer(t, d, "l", OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=4 memory=8Gi" {
		t.Errorf("published l plan-cap = %q, want the unchanged cpu=4 memory=8Gi", got)
	}
}

// TestRender_UnknownSlugTakesTheSmallestPackage: a slug the offer does not
// sell (and an empty one) is sized as the offer's smallest package — the
// cheapest, which a published offer may make L — never a literal "s".
func TestRender_UnknownSlugTakesTheSmallestPackage(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "0.990" })
	for _, c := range []struct {
		d          *offer.Document
		plan, want string
	}{
		{nil, "zz", "cpu=1 memory=2Gi"},
		{nil, "", "cpu=1 memory=2Gi"},
		{d, "zz", "cpu=4 memory=8Gi"},
		{d, "", "cpu=4 memory=8Gi"},
		{d, "s", "cpu=1 memory=2Gi"},
	} {
		got := parseRQ(t, renderOffer(t, c.d, c.plan, OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]
		if got != c.want {
			t.Errorf("offer published=%t plan %q plan-cap = %q, want %q", c.d != nil, c.plan, got, c.want)
		}
	}
}

// TestPlanKnown: the slug is in the offer after EffectivePlan (flexi reads
// as s); empty and unknown slugs are not.
func TestPlanKnown(t *testing.T) {
	t.Parallel()
	// The published offer sells plan.big where the default offer sells plan.l.
	d := publishedOffer(t, func(doc map[string]any) {
		offerPkg(t, doc, "plan.l")["sku"] = "plan.big"
		features, _ := doc["features"].([]any)
		for _, f := range features {
			cells, _ := f.(map[string]any)["cells"].(map[string]any)
			if c, ok := cells["plan.l"]; ok {
				cells["plan.big"] = c
				delete(cells, "plan.l")
			}
		}
	})
	for plan, want := range map[string][2]bool{ // {published, default}
		"m": {true, true}, " M ": {true, true}, "flexi": {true, true}, "xl": {true, true},
		"big": {true, false}, "l": {false, true}, "": {false, false}, "zz": {false, false}, "plan.m": {false, false},
	} {
		if got := PlanKnown(d, plan); got != want[0] {
			t.Errorf("PlanKnown(published, %q) = %t, want %t", plan, got, want[0])
		}
		if got := PlanKnown(nil, plan); got != want[1] {
			t.Errorf("PlanKnown(default, %q) = %t, want %t", plan, got, want[1])
		}
	}
}

// TestPlanForOrganizationIn_InternalTakesTheTopPackage: an internal
// Organization with no plan is sized at the committed offer's top package (the
// highest price), never a literal "xl" the offer may not sell. Under an offer
// that sells plan.big where the default sells plan.xl, it names "big", which
// the offer knows and which renders XL's 8 vCPU / 16 GB; a customer with no
// plan and any Organization with a plan keep their own slug.
func TestPlanForOrganizationIn_InternalTakesTheTopPackage(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) {
		offerPkg(t, doc, "plan.xl")["sku"] = "plan.big"
		features, _ := doc["features"].([]any)
		for _, f := range features {
			cells, _ := f.(map[string]any)["cells"].(map[string]any)
			if c, ok := cells["plan.xl"]; ok {
				cells["plan.big"] = c
				delete(cells, "plan.xl")
			}
		}
	})
	if PlanKnown(d, "xl") {
		t.Fatal("vacuity: the published offer still sells xl")
	}
	for _, c := range []struct {
		d                *offer.Document
		kind, plan, want string
	}{
		{d, "internal", "", "big"},
		{d, " Internal ", "  ", "big"},
		{nil, "internal", "", "xl"},
		{d, "customer", "", ""},
		{d, "internal", "m", "m"},
		{d, "customer", "zz", "zz"},
	} {
		if got := PlanForOrganizationIn(c.d, c.kind, c.plan); got != c.want {
			t.Errorf("PlanForOrganizationIn(published=%t, %q, %q) = %q, want %q", c.d != nil, c.kind, c.plan, got, c.want)
		}
	}
	slug := PlanForOrganizationIn(d, "internal", "")
	if !PlanKnown(d, slug) {
		t.Errorf("PlanKnown(published, %q) = false, want true", slug)
	}
	if got := parseRQ(t, renderOffer(t, d, slug, OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=8 memory=16Gi" {
		t.Errorf("internal Organization plan-cap = %q, want the top package's cpu=8 memory=16Gi", got)
	}
}

// admittedPlanSlugs are slugs the Organization definition admits, among them
// the ones a bare YAML scalar reads as a number, a bool or nothing, and the
// longest one (31 characters).
var admittedPlanSlugs = []string{"s", "xl", "100", "true", "null", "a-b", "a" + strings.Repeat("b-", 14) + "cd", "y", "1e3", "m"}

// crdPlanSlugPattern is the planSlug pattern of every version of the
// Organization definition the chart installs, compiled.
func crdPlanSlugPattern(t *testing.T) []*regexp.Regexp {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "products", "catalyst", "chart", "crds", "organization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									PlanSlug struct {
										Pattern string `json:"pattern"`
									} `json:"planSlug"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	var out []*regexp.Regexp
	for _, v := range crd.Spec.Versions {
		p := v.Schema.OpenAPIV3Schema.Properties.Spec.Properties.PlanSlug.Pattern
		if p == "" {
			t.Fatalf("version %s of the Organization definition has no planSlug pattern", v.Name)
		}
		out = append(out, regexp.MustCompile(p))
	}
	if len(out) == 0 {
		t.Fatal("the Organization definition has no version")
	}
	return out
}

// TestCRDPlanSlugPattern_AdmitsOnlyLabelValues: the definition's own planSlug
// pattern refuses a slug that is not a label value — a trailing dash, a
// leading dash, an underscore, 32 characters — and admits every slug of the
// table, each of which is a label value.
func TestCRDPlanSlugPattern_AdmitsOnlyLabelValues(t *testing.T) {
	t.Parallel()
	for _, re := range crdPlanSlugPattern(t) {
		for _, bad := range []string{"zz-", "-zz", "z_z", "Zz", "a" + strings.Repeat("b", 31)} {
			if re.MatchString(bad) {
				t.Errorf("pattern %s admits %q", re, bad)
			}
		}
		for _, ok := range admittedPlanSlugs {
			if !re.MatchString(ok) {
				t.Errorf("pattern %s refuses %q", re, ok)
			}
			if errs := validation.IsValidLabelValue(ok); len(errs) > 0 {
				t.Errorf("admitted slug %q is not a label value: %v", ok, errs)
			}
		}
	}
}

// TestRender_PlanSlugNotALabelValueWritesNothing: Render returns an
// InvalidPlanLabelError naming the slug, and no file, when the label it would
// stamp is not a label value: a slug the Organization named (a resource
// admitted before the definition's pattern was tightened), the offer's
// smallest package an unknown slug falls to, or the top package an internal
// Organization with no plan takes. The same offer renders a package it sells
// whose slug is a label value.
func TestRender_PlanSlugNotALabelValueWritesNothing(t *testing.T) {
	t.Parallel()
	rename := func(from, to string) *offer.Document {
		raw := bytes.ReplaceAll(offer.Default().Raw, []byte(`"`+from+`"`), []byte(`"`+to+`"`))
		return publishedOffer(t, func(doc map[string]any) {
			renamed := map[string]any{}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&renamed); err != nil {
				t.Fatal(err)
			}
			for k, v := range renamed {
				doc[k] = v
			}
		})
	}
	smallestPro, topDash := rename("plan.s", "plan.pro-"), rename("plan.xl", "plan.top-")
	for _, c := range []struct {
		name, slug, want string
		d                *offer.Document
	}{
		{"named_by_the_organization", "zz-", "zz-", nil},
		{"the_smallest_package_an_unknown_slug_falls_to", "zz", "pro-", smallestPro},
		{"the_smallest_package_no_slug_falls_to", "", "pro-", smallestPro},
		{"the_top_package_an_internal_organization_takes", PlanForOrganizationIn(topDash, "internal", ""), "top-", topDash},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: c.slug,
				SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", Offer: c.d, OpenBaoListenerStage: "tls"})
			var bad *InvalidPlanLabelError
			if !errors.As(err, &bad) || bad.Slug != c.want {
				t.Fatalf("Render(plan=%q) error = %v, want an InvalidPlanLabelError naming %q", c.slug, err, c.want)
			}
			if !strings.Contains(err.Error(), `"`+c.want+`"`) {
				t.Errorf("the error %q does not name the slug %q", err, c.want)
			}
			if out != nil {
				t.Errorf("Render(plan=%q) returned %d files with the error", c.slug, len(out))
			}
		})
	}
	if out := renderOffer(t, smallestPro, "m", OverageModeCapped, "", "", ""); out["vcluster/resourcequota.yaml"] == nil {
		t.Fatal("the offer with plan.pro- does not render plan m: the fixture proves nothing")
	}
}

// TestRender_PlanLabelIsAlwaysAString: the CRD admits slugs such as "100",
// "true" or "null", which a bare YAML scalar reads as a number, a bool or
// nothing. Every rendered openova.io/plan label decodes as the slug string
// itself (a number or a bool fails the decode into a string map) and is a
// label value, and a slug of the default offer stays bare.
func TestRender_PlanLabelIsAlwaysAString(t *testing.T) {
	t.Parallel()
	files := []string{"vcluster/resourcequota.yaml", "vcluster/limitrange.yaml", "vcluster/platformquota.yaml", "vcluster/apps/" + appStorageQuotaDoc}
	for _, slug := range append(admittedPlanSlugs, "") {
		out := renderOffer(t, nil, slug, OverageModeCapped, "", "", "")
		for _, f := range files {
			raw, ok := out[f]
			if !ok {
				t.Fatalf("slug %q: no %s rendered", slug, f)
			}
			j, err := yaml.YAMLToJSON(raw)
			if err != nil {
				t.Fatalf("slug %q %s: %v", slug, f, err)
			}
			var doc struct {
				Metadata struct {
					Labels map[string]string `json:"labels"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(j, &doc); err != nil {
				t.Errorf("slug %q %s: the labels do not decode as strings: %v", slug, f, err)
				continue
			}
			if got, ok := doc.Metadata.Labels["openova.io/plan"]; !ok || got != slug {
				t.Errorf("slug %q %s: openova.io/plan = %q (present %t), want %q", slug, f, got, ok, slug)
			} else if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
				t.Errorf("slug %q %s: openova.io/plan is not a label value: %v", slug, f, errs)
			}
		}
	}
	if !bytes.Contains(renderOffer(t, nil, "m", OverageModeCapped, "", "", "")["vcluster/resourcequota.yaml"], []byte("\n    openova.io/plan: m\n")) {
		t.Error("the default slug m no longer renders as a bare label")
	}
	if !strings.Contains(string(renderOffer(t, nil, "100", OverageModeCapped, "", "", "")["vcluster/resourcequota.yaml"]), "openova.io/plan: \"100\"") {
		t.Error("the slug 100 does not render quoted")
	}
}

// TestRender_GrowBlockOfTheOffer: grow mode reads the package's grow block.
func TestRender_GrowBlockOfTheOffer(t *testing.T) {
	t.Parallel()
	t.Run("allowed_with_ceilings", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) {
			setGrow(t, doc, "plan.m", true, map[string]any{"vcpu": "6", "memory_gb": "12", "disk_gb": "120"})
		})
		out := renderOffer(t, d, "m", OverageModeGrow, "", "", "")
		if got := parseRQ(t, out).Metadata.Annotations["openova.io/grow-ceiling"]; got != "cpu=6 memory=12Gi" {
			t.Errorf("grow-ceiling = %q, want the grow block's cpu=6 memory=12Gi", got)
		}
		if got := storageHard(t, out); got != "120Gi" {
			t.Errorf("requests.storage = %q, want the grow block's 120Gi", got)
		}
		cpu, mem, grow := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "100", "100Gi")
		if cpu != "6" || mem != "12Gi" || !grow {
			t.Errorf("a ceiling above the block = %s %s %t, want 6 12Gi true", cpu, mem, grow)
		}
	})
	t.Run("unset_dimension_is_derived", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { setGrow(t, doc, "plan.m", true, map[string]any{"vcpu": "6"}) })
		cpu, mem, _ := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "", "")
		disk, _ := quotaDiskFor(d, planQuotaIn(d, "m"), OverageModeGrow, "")
		if cpu != "6" || mem != "16Gi" || disk != "250Gi" {
			t.Errorf("m grows to %s %s %s, want 6 (block) 16Gi 250Gi (the XL headline)", cpu, mem, disk)
		}
	})
	t.Run("not_allowed", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { setGrow(t, doc, "plan.m", false, map[string]any{}) })
		rq := parseRQ(t, renderOffer(t, d, "m", OverageModeGrow, "", "", ""))
		if got := rq.Metadata.Annotations["openova.io/overage-mode"]; got != OverageModeCapped {
			t.Errorf("overage-mode = %q, want capped (the grow block refuses grow)", got)
		}
		if _, ok := rq.Metadata.Annotations["openova.io/grow-ceiling"]; ok {
			t.Error("a grow-ceiling annotation rendered for a package that may not grow")
		}
		cpu, mem, grow := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "8", "16Gi")
		disk, growDisk := quotaDiskFor(d, planQuotaIn(d, "m"), OverageModeGrow, "250Gi")
		if cpu != "2" || mem != "4Gi" || grow || disk != "50Gi" || growDisk {
			t.Errorf("not allowed = %s %s %t %s %t, want 2 4Gi false 50Gi false", cpu, mem, grow, disk, growDisk)
		}
		// A spend-limit stop has nothing to hold on a package that may not grow.
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: "m",
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
			OverageMode: OverageModeGrow, OverageStoppedUntil: "2026-12-31T00:00:00Z", Offer: d, OpenBaoListenerStage: "tls"})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := parseRQ(t, out).Metadata.Annotations["openova.io/overage-stopped-until"]; ok {
			t.Errorf("overage-stopped-until = %q rendered for a package that may not grow", got)
		}
	})
	t.Run("top_package_price_tie_goes_to_the_later_sku", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "13.990" })
		xc, xm, _ := quotaLimitsFor(d, planQuotaIn(d, "xl"), OverageModeGrow, "", "")
		if xc != "16" || xm != "32Gi" {
			t.Errorf("xl grows to %s %s; want 16 32Gi (twice XL: on equal prices plan.xl, the later sku, is the top package)", xc, xm)
		}
	})
	t.Run("ceiling_below_the_headline", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) {
			setGrow(t, doc, "plan.l", true, map[string]any{"vcpu": "2", "memory_gb": "4", "disk_gb": "10"})
		})
		cpu, mem, _ := quotaLimitsFor(d, planQuotaIn(d, "l"), OverageModeGrow, "", "")
		disk, _ := quotaDiskFor(d, planQuotaIn(d, "l"), OverageModeGrow, "")
		if cpu != "4" || mem != "8Gi" || disk != "100Gi" {
			t.Errorf("l grows to %s %s %s, want its own headline 4 8Gi 100Gi", cpu, mem, disk)
		}
	})
	t.Run("top_package_from_the_offer", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "20.000" })
		lc, lm, _ := quotaLimitsFor(d, planQuotaIn(d, "l"), OverageModeGrow, "", "")
		xc, xm, _ := quotaLimitsFor(d, planQuotaIn(d, "xl"), OverageModeGrow, "", "")
		if lc != "8" || lm != "16Gi" || xc != "8" || xm != "16Gi" {
			t.Errorf("l (top) grows to %s %s, xl to %s %s; want 8 16Gi (twice L) and 8 16Gi (XL's own headline over L's)", lc, lm, xc, xm)
		}
	})
}
