package controller

// SEC-330 — the controller renders an Organization at the listener stage it
// is given (env OPENBAO_LISTENER_STAGE), not only at the stage its address
// would suggest: at both-clients-tls the address is the TLS one, yet the
// server still serves both ports and a pinned chart still dials plain, so the
// Organization's egress opens both.

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

func TestReconcile_OrganizationEgressFollowsTheGivenStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stage string
		want  []int
	}{
		{"both-clients-tls", []int{8200, 8202}},
		{"tls", []int{8202}},
	} {
		r, gs, _ := makeReconciler(t, sampleOrg())
		r.OpenBaoAddr = "https://openbao.openbao.svc.cluster.local:8202"
		r.OpenBaoListenerStage = tc.stage
		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "acme"},
		}); err != nil {
			t.Fatalf("stage %s: reconcile: %v", tc.stage, err)
		}
		const key = "acme/catalyst-tenant/vcluster/host-apps/ciliumnetworkpolicy.yaml"
		f, ok := gs.files[key]
		if !ok {
			t.Fatalf("stage %s: the controller wrote no %s", tc.stage, key)
		}
		if got := storeEgressOf(t, f.content); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("stage %s: the Organization's egress to the store opens %v, want %v", tc.stage, got, tc.want)
		}
	}
}

// An Organization the controller wrote before SEC-330 lives on in its
// repository exactly as the code on main rendered it. The three files that
// code wrote differently are the fixture at the end of this file, copied
// from one reconcile, on main at merge base 08d786aa60, of the same funnel
// Organization this test builds (byte for byte but for the policy's comment
// lines); its 29 other files are byte for byte what this code writes. The
// next reconcile must give the
// Keycloak release the stage, the egress in both trees the stage's ports,
// and the stores in both trees the stage's address and the listener's trust.
func TestReconcile_ExistingOrganizationGetsTheStageAndItsEgress(t *testing.T) {
	t.Parallel()
	const (
		hostApps = "acme/catalyst-tenant/vcluster/host-apps/"
		baseline = "acme/catalyst-tenant/vcluster/region-baseline/host-apps/"
	)
	written := map[string]string{
		hostApps + "bp-keycloak.yaml":         mainKeycloakRelease,
		hostApps + "ciliumnetworkpolicy.yaml": mainStoreEgress,
		baseline + "ciliumnetworkpolicy.yaml": mainStoreEgress,
		hostApps + "eso-stores.yaml":          mainStores,
		baseline + "eso-stores.yaml":          mainStores,
	}

	// The fixture is the old code's: no stage, the store's egress at 8200
	// alone, the store dialled plain and trusting no listener certificate.
	if got := keycloakStageOf(t, []byte(mainKeycloakRelease)); got != "" {
		t.Fatalf("the fixture's Keycloak release carries the stage %q: not main's", got)
	}
	if got := storeEgressOf(t, []byte(mainStoreEgress)); !reflect.DeepEqual(got, []int{8200}) {
		t.Fatalf("the fixture's egress to the store opens %v: not main's [8200]", got)
	}
	if server, trust := storeOf(t, []byte(mainStores)); server != "http://openbao.openbao.svc.cluster.local:8200" || trust != "" {
		t.Fatalf("the fixture's store dials %q trusting %q: not main's", server, trust)
	}

	for _, tc := range []struct {
		stage, addr string
		egress      []int
	}{
		{"both-clients-plain", "http://openbao.openbao.svc.cluster.local:8200", []int{8200, 8202}},
		{"both-clients-tls", "https://openbao.openbao.svc.cluster.local:8202", []int{8200, 8202}},
		{"tls", "https://openbao.openbao.svc.cluster.local:8202", []int{8202}},
	} {
		org := sampleOrg()
		org.Labels = map[string]string{orgSourceLabel: orgSourceFunnel, orgTenantIDLabel: "org-9c21"}
		org.Spec.SovereignRef = "sovereign.example"
		r, gs, _ := makeReconciler(t, org)
		r.OrgKeycloakChartVersion = "1.5.33"
		r.OpenBaoListenerStage = tc.stage
		r.OpenBaoAddr = tc.addr
		gs.orgs["acme"] = gitea.Org{ID: 42, Username: "acme", FullName: "ACME Corp"}
		gs.repos["acme/catalyst-tenant"] = gitea.Repo{ID: 7, Name: "catalyst-tenant", FullName: "acme/catalyst-tenant", DefaultBranch: "main"}
		n := 0
		for key, content := range written {
			n++
			gs.files[key] = fileEntry{sha: "main-" + strconv.Itoa(n), content: []byte(content)}
		}

		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "acme"},
		}); err != nil {
			t.Fatalf("stage %s: reconcile: %v", tc.stage, err)
		}

		if gs.updateFiles != len(written) {
			t.Errorf("stage %s: the reconcile updated %d files, want the %d the old code wrote differently", tc.stage, gs.updateFiles, len(written))
		}
		for key, content := range written {
			if string(gs.files[key].content) == content {
				t.Errorf("stage %s: %s is still as the old code wrote it", tc.stage, key)
			}
		}
		if got := keycloakStageOf(t, gs.files[hostApps+"bp-keycloak.yaml"].content); got != tc.stage {
			t.Errorf("stage %s: the Keycloak release carries the stage %q", tc.stage, got)
		}
		for _, tree := range []string{hostApps, baseline} {
			if got := storeEgressOf(t, gs.files[tree+"ciliumnetworkpolicy.yaml"].content); !reflect.DeepEqual(got, tc.egress) {
				t.Errorf("stage %s: %s egress to the store opens %v, want %v", tc.stage, tree, got, tc.egress)
			}
			if server, trust := storeOf(t, gs.files[tree+"eso-stores.yaml"].content); server != tc.addr || trust != "openbao-listener-trust" {
				t.Errorf("stage %s: %s store dials %q trusting %q, want %q trusting openbao-listener-trust", tc.stage, tree, server, trust, tc.addr)
			}
		}
	}
}

// storeEgressOf returns the ports a CiliumNetworkPolicy's egress opens to
// the store's namespace.
func storeEgressOf(t *testing.T, content []byte) []int {
	t.Helper()
	var doc struct {
		Spec struct {
			Egress []struct {
				ToEndpoints []struct {
					MatchLabels map[string]string `json:"matchLabels"`
				} `json:"toEndpoints"`
				ToPorts []struct {
					Ports []struct {
						Port string `json:"port"`
					} `json:"ports"`
				} `json:"toPorts"`
			} `json:"egress"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		t.Fatalf("egress: %v", err)
	}
	var got []int
	for _, rule := range doc.Spec.Egress {
		if len(rule.ToEndpoints) != 1 || rule.ToEndpoints[0].MatchLabels["k8s:io.kubernetes.pod.namespace"] != "openbao" {
			continue
		}
		for _, tp := range rule.ToPorts {
			for _, p := range tp.Ports {
				n, err := strconv.Atoi(p.Port)
				if err != nil {
					t.Fatalf("egress: port %q", p.Port)
				}
				got = append(got, n)
			}
		}
	}
	return got
}

// keycloakStageOf returns the listener stage a Keycloak release hands its
// chart.
func keycloakStageOf(t *testing.T, content []byte) string {
	t.Helper()
	var doc struct {
		Spec struct {
			Values struct {
				Global struct {
					Stage string `json:"openbaoListenerStage"`
				} `json:"global"`
			} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		t.Fatalf("keycloak release: %v", err)
	}
	return doc.Spec.Values.Global.Stage
}

// storeOf returns the address the SecretStore dials and the ConfigMap it
// trusts the listener's certificate from.
func storeOf(t *testing.T, content []byte) (server, trust string) {
	t.Helper()
	for _, part := range strings.Split(string(content), "\n---\n") {
		var doc struct {
			Kind string `json:"kind"`
			Spec struct {
				Provider struct {
					Vault struct {
						Server     string `json:"server"`
						CAProvider struct {
							Name string `json:"name"`
						} `json:"caProvider"`
					} `json:"vault"`
				} `json:"provider"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(part), &doc); err != nil {
			t.Fatalf("stores: %v", err)
		}
		if doc.Kind == "SecretStore" {
			return doc.Spec.Provider.Vault.Server, doc.Spec.Provider.Vault.CAProvider.Name
		}
	}
	t.Fatalf("stores: no SecretStore")
	return "", ""
}

// The fixture: three files as the controller on main (merge base
// 08d786aa60) wrote them for the funnel Organization above.

// mainKeycloakRelease is the Keycloak release the controller on main wrote
// for this Organization before SEC-330: it carries no listener stage.
const mainKeycloakRelease = `# The per-Organization Keycloak (realm org-<slug>), moved from the org-tenants
# overlay by CTL-208 with the same name, namespace and values.
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bp-keycloak
  namespace: acme
  labels:
    catalyst.openova.io/org-tenant: "org-9c21"
    catalyst.openova.io/org-subdomain: acme
  # Holds the realm: no Kustomization prunes it (a rollback of the hand-over
  # would); the Organization's deletion removes it with its namespace.
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
spec:
  interval: 10m
  chart:
    spec:
      chart: bp-keycloak
      version: "1.5.33"
      sourceRef:
        kind: HelmRepository
        name: bp-keycloak
        namespace: flux-system
  install:
    timeout: 15m
  upgrade:
    timeout: 15m
    cleanupOnFail: true
  valuesFrom:
    - kind: Secret
      name: org-tenant-smtp-credentials
      valuesKey: smtp-user
      targetPath: smtp.user
      optional: true
    - kind: Secret
      name: org-tenant-smtp-credentials
      valuesKey: smtp-pass
      targetPath: smtp.password
      optional: true
  values:
    # requests == limits: the Organization namespace admits Guaranteed pods only.
    keycloak:
      resources:
        requests:
          cpu: "1"
          memory: 2Gi
        limits:
          cpu: "1"
          memory: 2Gi
      postgresql:
        primary:
          resources:
            requests:
              cpu: 500m
              memory: 512Mi
            limits:
              cpu: 500m
              memory: 512Mi
      keycloakConfigCli:
        resources:
          requests:
            cpu: 250m
            memory: 256Mi
          limits:
            cpu: 250m
            memory: 256Mi
    sovereignFQDN: acme.sovereign.example
    sovereignRealm:
      enabled: true
    gateway:
      enabled: true
      host: keycloak.acme.sovereign.example
      parentRef:
        # The per-Organization Keycloak is served by the console gateway.
        name: cilium-gateway-console
        namespace: kube-system
        sectionName: ""
    # Outbound realm email: the Sovereign's MAIL_MODE relay; local and none render no host.
    smtp:
      host: mail.openova.io
      port: "587"
      from: noreply@acme.sovereign.example
      ssl: "false"
      starttls: "true"
      auth: "true"
    realmConfig:
      tenant:
        enabled: true
        subdomain: acme
        realmName: org-acme
        displayName: "ACME Corp"
        adminEmail: "ceo@acme.com"
        groups:
          - org-admin
          - org-user
        clients:
          - id: catalyst-ui
            publicClient: true
            redirectURIs:
              - https://console.acme.sovereign.example/*
          - id: wordpress
            publicClient: false
            redirectURIs:
              - https://wordpress.acme.sovereign.example/*
          - id: openclaw
            publicClient: false
            redirectURIs:
              - https://openclaw.acme.sovereign.example/*
          - id: stalwart
            publicClient: false
            redirectURIs:
              - https://mail.acme.sovereign.example/*
        parentDomain: sovereign.example
`

// mainStoreEgress is the CiliumNetworkPolicy the controller on main wrote
// in both trees: its rule to the store opens 8200 alone. Its comment lines
// are dropped: they name test Sovereigns, which a test may not hold, and a
// comment is no part of the object the cluster holds.
const mainStoreEgress = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: allow-gateway-and-apiserver
  namespace: apps
  labels:
    openova.io/organization: acme
    openova.io/managed-by: catalyst
    catalyst.openova.io/component: org-vcluster-gateway-netpol
spec:
  endpointSelector: {}
  ingress:
    - fromEntities:
        - ingress
        - remote-node
    - fromEndpoints:
        - {}
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: flux-system
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: cnpg-system
      toPorts:
        - ports:
            - port: "8000"
              protocol: TCP
            - port: "9187"
              protocol: TCP
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: catalyst-system
            k8s:app.kubernetes.io/name: catalyst-api
      toPorts:
        - ports:
            - port: "8083"
              protocol: TCP
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: ops-records
            k8s:app.kubernetes.io/name: ops-records
      toPorts:
        - ports:
            - port: "8083"
              protocol: TCP
    - fromEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: ate-system
      toPorts:
        - ports:
            - port: "8083"
              protocol: TCP
  egress:
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: kube-system
            k8s-app: kube-dns
      toPorts:
        - ports:
            - port: "53"
              protocol: UDP
            - port: "53"
              protocol: TCP
    - toEntities:
        - kube-apiserver
      toPorts:
        - ports:
            - port: "443"
              protocol: TCP
            - port: "6443"
              protocol: TCP
    - toEndpoints:
        - {}
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: openbao
            k8s:app.kubernetes.io/name: openbao
            k8s:component: server
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8200"
              protocol: TCP
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: model-gateway
            k8s:catalyst.openova.io/model-plane: gateway
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: catalyst-system
            k8s:app.kubernetes.io/instance: openova-mcp
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
    - toEndpoints:
        - matchLabels:
            k8s:io.kubernetes.pod.namespace: catalyst-system
            k8s:app.kubernetes.io/name: catalyst-api
          matchExpressions:
            - key: io.cilium.k8s.policy.cluster
              operator: Exists
      toPorts:
        - ports:
            - port: "8080"
              protocol: TCP
`

// mainStores is the SecretStore file the controller on main wrote in both
// trees: the store dials plain 8200 and trusts no listener certificate.
const mainStores = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: eso-reader
  namespace: acme
  labels:
    openova.io/organization: acme
    openova.io/managed-by: catalyst
    app.kubernetes.io/component: eso-reader
automountServiceAccountToken: false
---
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata:
  name: openbao
  namespace: acme
  labels:
    openova.io/organization: acme
    openova.io/managed-by: catalyst
spec:
  provider:
    vault:
      server: "http://openbao.openbao.svc.cluster.local:8200"
      path: secret
      version: v2
      auth:
        kubernetes:
          mountPath: kubernetes
          role: eso-ns
          serviceAccountRef:
            name: eso-reader
`
