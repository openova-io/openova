package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clientgofeatures "k8s.io/client-go/features"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natspub"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/oidcprovider"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgconsole"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providersapi"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	// Side-effect import: registers every CloudProvider adapter
	// (hetzner, huawei) against internal/providers/registry at
	// init() time. The wipe handler resolves the adapter of a
	// deployment with providers.Get().
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/realmclient"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sessionkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/userstanding"
)

func main() {
	port := env("PORT", "8080")
	corsOrigin := env("CORS_ORIGIN", "*")

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// #4071 — disable client-go's WatchListClient feature gate BEFORE any
	// client / informer is constructed.
	//
	// Root cause: client-go v0.36 ships WatchListClient as a Beta gate that
	// is DEFAULT-ON from v1.35 (see k8s.io/client-go/features). With it on,
	// the reflector's primary path is the streaming watch-list
	// (`?sendInitialEvents=true&resourceVersionMatch=NotOlderThan&watch=true`)
	// instead of the classic LIST+WATCH. On the Sovereign chroot's k3s
	// apiserver this streaming-list path intermittently returns
	// `the server could not find the requested resource` for freshly-served
	// CRDs (apps.openova.io/applications, orgs.openova.io/organizations,
	// catalyst.openova.io/{blueprints,environments}, dr.openova.io/{continuums,
	// cnpgpairs}, sandbox.openova.io/sandboxes). The reflector logs
	// `reflector.go "Failed to watch"` and retries the SAME failing streaming
	// path forever — it never falls through to the plain LIST+WATCH that the
	// apiserver serves perfectly (verified live on omantel.biz: a direct
	// `GET /apis/apps.openova.io/v1/applications` returns 200 with items, yet
	// the in-process informer 404s on every retry). A pod restart does NOT fix
	// it because every fresh reflector re-takes the same broken streaming path.
	// Net effect: the Application/Org/Blueprint/Environment informers never
	// sync → the console Apps view shows every platform app PENDING, and
	// user-installed apps (agenity/WordPress) never reach Ready through the
	// k8scache SSE stream either.
	//
	// Disabling the gate forces the reflector back to LIST+WATCH (the path
	// proven working against this apiserver), recovering WITHOUT a restart on
	// the next reflector relist. Set programmatically so the fix travels with
	// the binary and protects every fresh prov regardless of chart env wiring;
	// an operator can still re-enable via KUBE_FEATURE_WatchListClient=true.
	startProcess(log)

	h := handler.New(log)

	// #4706 — turn on the external console-reachability gate: markPhase1Done
	// will not flip a converged deployment to "ready" until its console URL
	// actually answers, so the operator is never redirected to a TCP-dead
	// console under a false-green "ready" pill.
	h.EnableConsoleReachabilityGate()

	// OpenBao client — wired whenever CATALYST_OPENBAO_ADDR is set.
	//
	// #3374: the client serves TWO consumers with different credential
	// needs:
	//   (a) the bare-URL SSO shim (HandleOpenBaoSSOInit) calls ONLY the
	//       unauthenticated /v1/auth/<mount>/oidc/auth_url login-flow
	//       endpoint — an address alone is sufficient. On-Sovereign
	//       Pods set just CATALYST_OPENBAO_ADDR (bp-catalyst-platform
	//       api.openbaoAddr); without it the shim silently degraded to
	//       the one-click deep-link on every Sovereign (measured live).
	//   (b) the handover-archive receiver (ReceiveTofuArchive) seals to
	//       KV-v2 and additionally requires CATALYST_OPENBAO_TOKEN; it
	//       still returns 503 ("not handover target") when the token is
	//       absent — same external semantics as before.
	// Catalyst-Zero leaves both unset: client nil, receiver 503, shim
	// falls back to the deep-link.
	if addr := os.Getenv("CATALYST_OPENBAO_ADDR"); addr != "" {
		token := os.Getenv("CATALYST_OPENBAO_TOKEN")
		obClient := openbao.New(addr, token)

		// #3376 — Sovereign handover-archive receiver auth. On a Sovereign
		// no long-lived static token is injected (that would be a secret
		// at rest with no rotation); instead bp-openbao's auth-bootstrap
		// Job binds a `catalyst-api` Kubernetes-auth role + a write policy
		// on `secret/catalyst/*` to this pod's ServiceAccount. When
		// CATALYST_OPENBAO_K8S_AUTH_ROLE is set we log in via that role to
		// mint a short-lived Vault token, then re-login on a TTL-driven
		// cadence so ReceiveTofuArchive can seal the phase0 archive at
		// handover. Without this the receiver 503s and the cutover (and
		// therefore the tenant-Org funnel) never un-gates.
		if role := strings.TrimSpace(os.Getenv("CATALYST_OPENBAO_K8S_AUTH_ROLE")); role != "" && token == "" {
			authMount := os.Getenv("CATALYST_OPENBAO_K8S_AUTH_MOUNT") // "" → "kubernetes"
			saPath := os.Getenv("CATALYST_OPENBAO_K8S_SA_TOKEN_PATH") // "" → default
			ttl, lerr := obClient.LoginKubernetes(context.Background(), authMount, role, saPath)
			if lerr != nil {
				// Non-fatal: the SSO auth_url shim still works ADDR-only,
				// and a transient OpenBao-not-yet-ready window self-heals
				// on the next re-login tick. Log loudly per PRINCIPLES #3.
				log.Error("openbao: kubernetes login failed (handover-archive receiver stays 503 until re-login succeeds)",
					"addr", addr, "role", role, "err", lerr,
				)
			} else {
				log.Info("openbao: kubernetes login succeeded — handover-archive receiver enabled",
					"addr", addr, "role", role, "leaseTTLSeconds", ttl,
				)
			}
			// Re-login loop: refresh the token before the lease expires.
			// A zero/short TTL falls back to a 5-minute cadence; we always
			// refresh at min(ttl/2, ...) so a missed tick never strands the
			// receiver with an expired token.
			go func() {
				for {
					sleep := 5 * time.Minute
					if ttl > 60 {
						sleep = time.Duration(ttl/2) * time.Second
					}
					time.Sleep(sleep)
					nttl, rerr := obClient.LoginKubernetes(context.Background(), authMount, role, saPath)
					if rerr != nil {
						log.Error("openbao: kubernetes re-login failed (will retry)",
							"addr", addr, "role", role, "err", rerr,
						)
						continue
					}
					ttl = nttl
				}
			}()
		}

		h.SetOpenBao(obClient)
		if strings.TrimSpace(obClient.Token) != "" {
			log.Info("openbao: handover-archive receiver + SSO auth_url enabled",
				"addr", addr,
			)
		} else {
			log.Info("openbao: SSO auth_url enabled (no token — handover-archive receiver disabled)",
				"addr", addr,
			)
		}
	}

	// Handover JWT signer (issue #605) — RSA-2048 keypair lifecycle.
	// CATALYST_HANDOVER_SIGNER_PATH must point at a writable path on the
	// PVC; if absent the signer is nil and MintHandoverToken returns 503.
	// The chart sets it on a parent and on a Sovereign: each signs with its own key.
	//
	// Backwards-compat: legacy env name CATALYST_HANDOVER_KEY_PATH is read
	// as a fallback. Renamed (Kyverno deny-plaintext-secret-env, 2026-06-03)
	// because the substring "KEY" matches Kyverno's secret-shaped regex
	// `(?i)(PASSWORD|TOKEN|KEY|SECRET)`, and a plaintext `value:` on such
	// an env name registers as a policy violation even though the value is
	// just a filesystem path. New chart emits only CATALYST_HANDOVER_SIGNER_PATH.
	keyPath := os.Getenv("CATALYST_HANDOVER_SIGNER_PATH")
	if keyPath == "" {
		keyPath = os.Getenv("CATALYST_HANDOVER_KEY_PATH")
	}
	if keyPath != "" {
		pubKeyPath := env("CATALYST_HANDOVER_PUBKEY_PATH", keyPath+".pub.jwk")
		// #2940 (Pillar 5): the mothership-default literal lives in exactly one
		// place — handoverjwt.DefaultIssuer() — which reads
		// CATALYST_HANDOVER_JWT_ISSUER and falls back to the Catalyst-Zero
		// origin only when unset. Passing the resolved value (rather than a
		// second hardcoded mothership console URL here) keeps the
		// per-Sovereign override seam honoured and avoids a drift-prone
		// duplicate tether literal. Empty env → DefaultIssuer() → mothership
		// origin (Catalyst-Zero byte-unchanged).
		issuer := handoverjwt.DefaultIssuer()
		signer, err := handoverjwt.LoadOrGenerate(keyPath, pubKeyPath, issuer, 5*time.Minute)
		if err != nil {
			log.Warn("handoverjwt: keypair init failed; MintHandoverToken will return 503",
				"err", err,
			)
		} else {
			h.SetHandoverSigner(signer)
			log.Info("handoverjwt: signer ready", "issuer", issuer)
			// #4114 — publish the runtime signer's ACTUAL public JWK into
			// the catalyst-handover-jwt-public Secret so every off-pod
			// consumer (the agenity openova-mcp's RS256 bearer verifier,
			// any future federation peer) verifies session bearers against
			// the SAME key catalyst-api signs with. LoadOrGenerate may
			// have minted a fresh keypair (cloud-init seeded only the
			// public Secret, not the private PEM at keyPath), leaving the
			// published Secret stale + mismatched → openova-mcp rejected
			// every genuine bearer. Self-healing: PATCH on each boot.
			if pubJWK, jwkErr := signer.PublicJWK(); jwkErr == nil {
				publishHandoverPubkey(context.Background(), log, pubJWK)
			} else {
				log.Warn("handoverjwt: PublicJWK failed; published Secret may be stale (#4114)", "err", jwkErr)
			}
		}
	}

	// Keycloak auth config (issue #608), wired when CATALYST_KC_ADDR is set;
	// without it (CI) RequireSession lets every request through.
	ended, standing := endedsessions.FromEnvironment(log), auth.NewStanding(userstanding.FromEnvironment().Refusal, endSupportSessions)
	if kcAddr := os.Getenv("CATALYST_KC_ADDR"); kcAddr != "" {
		authCfg, ownSigned := sessionCheck(kcAddr, h.GetHandoverSigner())
		authCfg.Ended, authCfg.EndRealmSessions, authCfg.Standing = ended, endRealmSessions, standing
		h.SetAuthConfig(authCfg)
		go publishSessionCheck(context.Background(), log, authCfg.Verifier, jobauth.InCluster)
		log.Info("auth: Keycloak session gate enabled", "addr", kcAddr, "realm", authCfg.Realm, "client", authCfg.ClientID, "ownSigner", ownSigned)
	}

	// PIN-auth openova-realm Keycloak client (issue #688, replaces #614 magic-link), wired
	// when a client secret is found: the env on Catalyst-Zero, the mounted file on a Sovereign.
	if secret, err := realmclient.CodeSecret(); err != nil {
		log.Warn("pin-auth: no openova KC client; the PIN endpoints answer 503", "error", err)
	} else {
		addr := env("CATALYST_OPENOVA_KC_ADDR", env("CATALYST_KC_ADDR", "http://keycloak-zero.keycloak-zero.svc.cluster.local"))
		realm := env("CATALYST_OPENOVA_KC_REALM", "openova")
		clientID := env("CATALYST_OPENOVA_KC_SA_CLIENT_ID", "catalyst-zero-server")
		h.SetOpenovaKC(keycloak.New(addr, realm, clientID, secret))
		log.Info("pin-auth: openova KC client ready",
			"addr", addr,
			"realm", realm,
		)
	}

	// EPIC-3 slice T2 (#1098) — Keycloak composite catalog-tier
	// realm-role bootstrap. Gated by KEYCLOAK_BOOTSTRAP_TIER_ROLES
	// (default false) so existing Sovereigns + the contabo mothership
	// continue to start unchanged; opt in via the chart's catalyst-api
	// Deployment env on the Sovereigns where the catalog-tier system
	// is the source of UX truth.
	//
	// Why a goroutine: Keycloak may not be ready when catalyst-api
	// starts (Flux reconciles bp-keycloak in parallel with
	// bp-catalyst-platform). Blocking the HTTP listener on a Keycloak
	// availability probe violates ADR-0001 §2 event-driven principle.
	// Instead the bootstrap polls for KC readiness with capped backoff
	// (5 attempts, ~30s total) and gives up — the next catalyst-api
	// restart picks the bootstrap up again. Re-runs are no-ops once
	// the realm-role chain is in place (idempotency anchor in
	// EnsureTierRealmRoles).
	// KC_BOOTSTRAP_TIER_ROLES (preferred) / KEYCLOAK_BOOTSTRAP_TIER_ROLES
	// (legacy, kept for backward-compat). Renamed (Kyverno
	// deny-plaintext-secret-env, 2026-06-03) — the substring "KEY" in
	// KEYCLOAK matches Kyverno's secret-shaped regex
	// `(?i)(PASSWORD|TOKEN|KEY|SECRET)` and made the boolean
	// `value: "false"` register as a plaintext-secret PolicyViolation.
	if envBool("KC_BOOTSTRAP_TIER_ROLES", envBool("KEYCLOAK_BOOTSTRAP_TIER_ROLES", false)) {
		// Reuse the same SA credentials wired above for /auth/handover
		// (CATALYST_KC_ADDR + CATALYST_KC_REALM + CATALYST_KC_SA_CLIENT_ID
		// + the client secret file of SEC-224). If any is missing it logs
		// and skips: opting into the bootstrap without credentials is a
		// config bug, not an infra outage, and must not crashloop catalyst-api.
		kcAddr := os.Getenv("CATALYST_KC_ADDR")
		kcRealm := env("CATALYST_KC_REALM", "sovereign")
		kcSAClient := os.Getenv("CATALYST_KC_SA_CLIENT_ID")
		kcSASecret, kcSAErr := secretfile.ServerClientSecret()
		if kcAddr == "" || kcSAClient == "" || kcSAErr != nil {
			log.Warn("kc-bootstrap: KEYCLOAK_BOOTSTRAP_TIER_ROLES=true but CATALYST_KC_ADDR/SA_CLIENT_ID or the catalyst-api-server client secret file incomplete; skipping tier-role bootstrap", "kcAddrSet", kcAddr != "", "saClientIDSet", kcSAClient != "", "error", kcSAErr)
		} else {
			bootstrapKC := keycloak.New(kcAddr, kcRealm, kcSAClient, kcSASecret)
			// Tied to a fresh background context — the goroutine's
			// lifetime is the catalyst-api process. ctx (line ~213
			// below) is reserved for the k8scache informer wiring.
			go runTierRoleBootstrap(context.Background(), log, bootstrapKC, kcRealm)
		}
	}

	// Multi-zone PowerDNS client (issue #827, parent epic #825). Wired
	// only on Sovereign-side catalyst-api Pods that have
	// CATALYST_POWERDNS_API_URL + CATALYST_POWERDNS_API_KEY set. Used
	// by POST /api/v1/sovereign/parent-domains/{name}/zone (the
	// admin-console add-domain flow #829). Catalyst-Zero (contabo)
	// leaves both env vars unset; the endpoint then returns 503
	// "powerdns_not_wired" and the admin console UI hides the
	// add-domain button.
	//
	// CATALYST_POWERDNS_API_URL — defaults to the in-cluster Service
	// FQDN of the Sovereign's own PowerDNS so a stock catalyst-api Pod
	// running in catalyst-system reaches powerdns.powerdns.svc:8081
	// without per-pod URL configuration. CATALYST_POWERDNS_API_KEY
	// MUST come from the Reflector-mirrored powerdns-api-credentials
	// Secret (see clusters/_template/bootstrap-kit/05a-reflector.yaml).
	if pdnsKey := os.Getenv("CATALYST_POWERDNS_API_KEY"); pdnsKey != "" {
		pdnsURL := env("CATALYST_POWERDNS_API_URL", "http://powerdns.powerdns.svc.cluster.local:8081")
		pdnsServerID := env("CATALYST_POWERDNS_SERVER_ID", "localhost")
		h.SetPowerDNSZoneClient(powerdns.New(pdnsURL, pdnsKey, pdnsServerID))
		log.Info("powerdns: zone client ready",
			"addr", pdnsURL,
			"serverID", pdnsServerID,
		)
	}

	// K8s data-plane (issue #321) — informer cache + SSE + disk
	// snapshot. Wired only when at least one kubeconfig is mountable;
	// in test/CI without a real cluster the catalyst-api still
	// serves every other endpoint and /healthz returns plain "ok"
	// per the legacy contract.
	ctx := context.Background()
	srv := &http.Server{Addr: ":" + port, ReadHeaderTimeout: 10 * time.Second} // serves once every route is wired, below
	homeCore := mustHomeCoreClient(log)
	var orgWatch orgconsole.Source // the Organization console index's events; set once the cache runs
	k8sFactory, err := k8scache.FactoryFromEnv(ctx, log, homeCore)
	if err != nil {
		log.Warn("k8scache: factory init failed; data plane disabled",
			"err", err,
		)
	} else if k8sFactory != nil {
		if err := k8sFactory.Start(ctx); err != nil {
			log.Warn("k8scache: factory start failed; data plane disabled",
				"err", err,
			)
		} else {
			setK8sCache(srv, log, h, ended, k8sFactory, k8scache.NewSARCache(), env("CATALYST_K8SCACHE_USER_HEADER", "X-Forwarded-User"))
			orgWatch = k8sFactory
			log.Info("k8scache: data plane started",
				"sovereigns", len(k8sFactory.Clusters()),
			)
			// #4000 — durable self-heal of secondary-region kubeconfigs.
			// FactoryFromEnv just loaded every <depID>-<region>.yaml from
			// disk VERBATIM (LoadClustersFromDir applies no rewrite). On a
			// chroot whose secondary kubeconfig still carries the unroutable
			// PUBLIC EIP (cloud-init predating #3991, or a restart re-reading
			// the un-rewritten on-disk file), the secondary region's
			// informers never sync → every per-app Topology placement
			// collapses to a false `singleton`. Probe each secondary, and
			// where the server host is an unreachable EIP, heal it to a
			// reachable private SAN read off the apiserver cert, persist, and
			// re-register. Async so the dial probes never delay readiness;
			// a no-op on a healthy/mothership env.
			go h.SelfHealSecondaryKubeconfigsOnDisk(log)
			// G95.1 (Refs #2642) — wire the ExecStreamFactory so the
			// /api/v1/sovereigns/{id}/k8s/exec/{ns}/{pod}/{container}
			// WebSocket handler can actually dial the apiserver's
			// pods/exec subresource. Pre-G95.1 SetExecStreamFactory was
			// only called from tests; the production handler's
			// execStreamFactoryGet() returned nil → handler responded
			// 503 → browser saw an empty terminal (the symptom founder
			// reported). The factory builds a remotecommand SPDY
			// executor per call against the cluster's rest.Config
			// captured by k8scache at registration time + bridges its
			// duplex stdin/stdout into the io.ReadWriteCloser the
			// pump-loop expects. Stderr is multiplexed into the same
			// stdout pipe (xterm.js renders both streams in the same
			// terminal — the convention the chepherd reference
			// implementation uses, mirrored here).
			h.SetExecStreamFactory(newExecStreamFactory(k8sFactory, log))
			// EPIC-1 #1096 slice S — compliance score aggregator. Wired
			// AFTER k8sCache because runWatch subscribes to the
			// Factory's SSE fanout. Its outputs are the stream and the
			// Prometheus gauges; the history is the daily snapshot in Git
			// (CMP-131, wired with the posture routes).
			compliance := handler.NewComplianceHandler(
				handler.ComplianceConfig{RuntimeNATSURL: os.Getenv("CATALYST_NATS_URL"), UsageURL: env("CATALYST_MIMIR_URL", defaultMimirURL)}, // rule R (CMP-101), memory-efficiency (CMP-170)
				log,
				k8sFactory,
			)
			startCompliance(ctx, log, compliance, os.Getenv)
			h.SetComplianceHandler(compliance)
			log.Info("compliance: aggregator started")

			// Wave 5.65b (#2337, #1096) — custom evaluator Engine.
			// HPA-effective / OTel-injected / Hubble-flows-seen /
			// image-via-Harbor-proxy / Crossplane-managed-by-flux —
			// emit synthetic PolicyReport-like rows alongside Kyverno
			// PolicyReports so the scorecard aggregator treats them
			// uniformly. Engine subscribes to Factory SSE for trigger
			// re-evaluations + ticks for full sweeps.
			if err := wireEvaluatorEngine(ctx, log, k8sFactory, compliance.WaitReady); err != nil {
				log.Warn("evaluators: engine wire-up failed; custom evaluators disabled",
					"err", err,
				)
			} else {
				log.Info("evaluators: engine started",
					"evaluators", []string{"hpa", "otel", "hubble", "harbor", "flux"},
				)
			}
		}
	}

	// EPIC-2 #1097 slice I — live install flow. The catalog client is
	// the proxy hop catalyst-api uses to fetch Blueprints from
	// catalyst-catalog (slice L, #1148). Per
	// docs/INVIOLABLE-PRINCIPLES.md #4 the URL is env-overridable
	// (CATALYST_CATALOG_URL); the in-cluster service FQDN is the
	// production default. Wiring here is unconditional — when the
	// catalog upstream is down the handlers surface 502/503 with a
	// clear "catalog upstream" detail rather than 500.
	// Wrap the upstream HTTP catalog client with an in-cluster Blueprint
	// CR fallback (qa-loop iter-8 Fix #40). The wrapper consults
	// catalyst-catalog first (paths a + b: public mirror, sovereign
	// mirror) and falls back to in-cluster `blueprints.catalyst.openova.io`
	// CR lookups (path c: chart-shipped fixtures, qa-fixtures Blueprint
	// CRs, operator-curated CRs). Per
	// docs/INVIOLABLE-PRINCIPLES.md #1 (target-state) all three paths are
	// first-class — the chart's Blueprint CRs are not a "stub for now",
	// they are the canonical seam for chart-shipped fixtures the operator
	// expects to install with `bp-<name>` literally.
	upstreamCatalog := handler.NewCatalogClientFromEnv()
	homeDyn := mustHomeDynamicClient(log)
	h.SetCatalogClient(handler.NewChainedCatalogClient(upstreamCatalog, homeDyn))
	log.Info("catalog: client wired",
		"url", env("CATALYST_CATALOG_URL", "http://catalyst-catalog.openova-system.svc.cluster.local:8080"),
		"clusterFallback", homeDyn != nil,
	)

	// Issue #2470 — periodic janitor that purges abandoned wreckage from
	// the catalyst-api-deployments PVC. Without this, failed deployments
	// leave kubeconfigs + tofu workdirs + records on disk, which causes
	// the mothership's helmwatch.Bridge to keep presenting OLD CA-signed
	// client certs to (potentially-recycled-IP) Sovereign apiservers,
	// flooding them with x509 cert-auth errors and breaking watch event
	// delivery cluster-wide. Full RCA in handler/janitor.go header +
	// session-2026-05-27 record.
	tofuWorkDir := env("CATALYST_TOFU_WORKDIR", "/var/lib/catalyst/tofu")
	h.StartJanitor(context.Background(), tofuWorkDir)

	// #4635 — level-triggered sovereignty-cutover reconciler. Edge-triggered
	// fires (the cutover Helm hook + the handover-seal path) are fire-once; if
	// one loses its timing race or the engine wedges, nothing re-fires it and
	// the Sovereign sits sealed-but-uncut. This reconciler idempotently keeps
	// the engine running while the handover seal exists and the durable
	// cutover-complete seal does not — no give-up deadline. Dormant on
	// operator-gated Sovereigns (fireCutoverOnHandover=false, #4061).
	h.StartCutoverReconciler(context.Background())

	// Issue #1753 (slice G3b) — bp-mimir (slot 23) query-frontend URL
	// for the Pod metrics sparkline. Per docs/INVIOLABLE-PRINCIPLES.md
	// #4 the URL is env-overridable; empty disables the mimir path and
	// the Pod metrics handler falls back to the metrics-server single
	// point so clusters without bp-mimir still render (degraded).
	mimirURL := env("CATALYST_MIMIR_URL", defaultMimirURL)
	h.SetMimirURL(mimirURL)
	log.Info("mimir: query-frontend url wired",
		"url", mimirURL,
	)

	// EPIC-2 #1097 slice T+O+P — Blueprint publishing + Curate.
	// Per ADR-0001 §4.3 Gitea is the source-of-truth for Blueprints;
	// the publish + curate handlers are thin wrappers over the unified
	// Gitea client. Per docs/INVIOLABLE-PRINCIPLES.md #4 the URL +
	// token are env-overridable. When either is unset (CI without a
	// Gitea backend) the wired client stays nil and the handlers
	// surface 503 ("gitea-not-wired") rather than panic.
	if gc := handler.NewGiteaClientFromEnv(); gc != nil {
		h.SetGiteaClient(gc)
		log.Info("gitea: client wired",
			"url", env("CATALYST_GITEA_URL", ""),
		)
	} else {
		log.Info("gitea: client not wired (CATALYST_GITEA_URL or CATALYST_GITEA_TOKEN unset); /blueprints/* will return 503")
	}

	// ── G117.3 (#2742) — endpoint read + Application-instance wiring.
	// Wires the EndpointPrecheckDeps bundle the endpoint_handler.go
	// handlers consume.
	// G117.3d #2780 — RegionsCounter wires Sovereign.spec.regions as the
	// truth-source for multi-region topology selection. Falls back to
	// SOVEREIGN_REGIONS env when the dynamic client is unwired or the
	// Sovereign CRD is absent (chroot dev surface).
	var regionsCounter func(ctx context.Context) (int, error)
	if dynCfg, derr := rest.InClusterConfig(); derr == nil {
		if dynClient, dcerr := dynamic.NewForConfig(dynCfg); dcerr == nil {
			regionsCounter = func(ctx context.Context) (int, error) {
				return handler.CountSovereignRegions(ctx, dynClient)
			}
		}
	}
	h.SetEndpointPrecheckDeps(handler.EndpointPrecheckDeps{
		SovereignFQDN:  env("SOVEREIGN_FQDN", ""),
		RegionsCounter: regionsCounter,
	})
	log.Info("g117.3: endpoint deps wired",
		"sovereignFQDN", env("SOVEREIGN_FQDN", ""),
		"regionsCounter", regionsCounter != nil,
	)

	// The audit Bus: the ring buffer that the audit listings read, the
	// SSE fan-out of the audit streams, and, when CATALYST_NATS_URL is
	// set, the publisher of the subject catalyst.audit.recorded.v1. The
	// ring is filled from the stream at start. See newAuditBusFromEnv.
	h.SetAuditBus(startAuditBus(log))

	// CATALYST_ORG_JWT_SECRET — bridge secret for /api/v1/org/* proxies
	// (PR #1625 follow-up). The chart's api-deployment.yaml feeds this
	// via secretKeyRef on `org-services-secrets/JWT_SECRET`, mirrored from the
	// `org-services` namespace into `catalyst-system` by emberstack/reflector
	// (annotation block on chart/templates/org-services/org-services-secrets.yaml).
	// ProxyOrgBilling uses these bytes to mint a short-lived HS256
	// token the Organization gateway will accept (the operator's RS256 session
	// is rejected by the gateway's HMAC-only validator).
	//
	// Empty env on a Sovereign without marketplace
	// (ingress.marketplace.enabled=false) — ProxyOrgBilling surfaces
	// 503 `org-jwt-bridge-unwired` so the FE renders an actionable
	// message rather than the silent 401 the pre-bridge state produced.
	if orgSecret := os.Getenv("CATALYST_ORG_JWT_SECRET"); orgSecret != "" {
		h.SetOrgJWTSecret([]byte(orgSecret))
		log.Info("org: HS256 bridge secret wired",
			// NEVER log the secret value (INVIOLABLE-PRINCIPLES.md #10).
			"bytes", len(orgSecret),
		)
	} else {
		log.Info("org: HS256 bridge secret unset — /api/v1/org/* proxies return 503 until org-services-secrets is reflected into catalyst-system")
	}

	// #5352 — pprof diagnostics, gated behind CATALYST_PPROF_ENABLED (default off).
	// catalyst-api OOMs periodically on some Sovereigns (RSS grows to the 4Gi
	// limit → OOMKilled, observed 28× on one Sovereign). pprof isn't exposed, so the
	// unbounded allocation can't be located. Enable this flag TRANSIENTLY
	// (kubectl set env / values override) to capture `go tool pprof .../debug/pprof/heap`,
	// find the growth (k8scache Indexer / SSE fanout buffers / deployment cache),
	// then turn it back off. Do NOT leave enabled in production — it exposes
	// process internals on /debug/pprof.
	pprofEnabled := env("CATALYST_PPROF_ENABLED", "false") == "true"
	if pprofEnabled {
		log.Warn("pprof diagnostics ENABLED at /debug/pprof (CATALYST_PPROF_ENABLED=true) — transient OOM diagnosis only; do not leave on in production")
	}

	// G113 #2725 Option B Step 2 (2026-06-02): OIDC IDP provider routes.
	// Keycloak's identity-broker federates catalyst-api as an external
	// OIDC IdP into the sovereign realm under alias `catalyst-pin`.
	// After PIN-verify drops `catalyst_session`, catalyst-ui redirects
	// the browser through the broker — which performs an OIDC roundtrip
	// against THESE 5 endpoints — and KC drops a realm session cookie
	// on auth.<sov-fqdn>. Every subsequent per-app SSO redirect then
	// succeeds silently. See internal/oidcprovider/provider.go.
	//
	// Wired only when CATALYST_OIDC_PROVIDER_ENABLED=true AND the
	// handoverSigner is loaded AND the catalyst-pin client secret file is
	// mounted (internal/secretfile); otherwise routes are absent and KC's
	// broker call would 404 (the realm IDP entry has the same gate, so
	// install-order isn't a problem).
	tenants := handler.NewTenantIndex()
	var oidcProv *oidcprovider.Provider
	if os.Getenv("CATALYST_OIDC_PROVIDER_ENABLED") == "true" {
		issuerURL := env("CATALYST_OIDC_PROVIDER_ISSUER_URL", "")
		// G113-followup: chart used to template the issuer from
		// .Values.sovereign.fqdn which is nil (the path doesn't exist
		// in values.yaml — the real Sovereign FQDN arrives via the
		// sovereign-fqdn ConfigMap on the SOVEREIGN_FQDN env). When
		// CATALYST_OIDC_PROVIDER_ISSUER_URL is empty but SOVEREIGN_FQDN
		// is set, derive `https://api.<fqdn>` here so the chart can
		// drop the broken templated value entirely.
		if fqdn := os.Getenv("SOVEREIGN_FQDN"); issuerURL == "" && fqdn != "" {
			issuerURL = "https://api." + fqdn
		}
		clientSecret := secretfile.ReadOrWarn(secretfile.ClientSecretKey, log.Warn)
		if signer := h.GetHandoverSigner(); signer != nil && issuerURL != "" && clientSecret != "" {
			oidcProv = newOIDCProvider(issuerURL, clientSecret, signer, ended, standing, tenants, k8sFactory, log)
			log.Info("oidc-provider: routes wired", "issuer", issuerURL)
		} else {
			log.Warn("oidc-provider: env set but signer / issuer / secret missing — routes NOT wired",
				"has_signer", signer != nil, "has_issuer", issuerURL != "", "has_secret", clientSecret != "")
		}
	}

	// The Organization console index — host → Organization, read by
	// /tenant/discover and the Org scope. It is derived from the Organization
	// objects and the pipeline records, never stored (CTL-207 deleted the
	// flat-file tenant registry, the second store of the same answer).
	h.SetTenantIndex(tenants)
	{
		dir := os.Getenv("CATALYST_DEPLOYMENTS_DIR")
		if dir == "" {
			dir = "/var/lib/catalyst/deployments"
		}

		// User-provision-state store (ADR-0003 §3.4). Hosted in the
		// same directory; a missing dir is non-fatal — the Organization user
		// endpoints surface 503 instead.
		if ups, err := store.NewUserProvisionStore(dir); err != nil {
			log.Warn("user-provision-store: init failed; /org/users will return 503",
				"err", err,
			)
		} else {
			// The user-create hook issues no per-user LLM gateway key and
			// writes no per-user key Secret: Keycloak and the created event
			// are its only steps.
			deps := handler.OrgDeps{
				UserProvisionStore: ups,
			}
			// Organization realm Keycloak client — uses the SA token from the
			// existing bp-keycloak ExternalSecret pipeline.
			if saToken := os.Getenv("CATALYST_ORG_KC_SA_TOKEN"); saToken != "" {
				deps.KeycloakClient = handler.OrgKeycloakDirectClient{SAToken: saToken}
				log.Info("org-users: Organization realm Keycloak client wired")
			}
			h.SetOrgDeps(deps)
		}

		// Organization tenant provisioning pipeline (issue #804) — same
		// directory as the user-provision store. Wires the values of the
		// initial Applications and the BYO CNAME check (net.LookupCNAME);
		// no overlay is written (CTL-208).
		if orgTenantStore, err := store.NewOrganizationProvisionStore(dir); err != nil {
			log.Warn("org-tenant-store: init failed; /org/tenants will return 503",
				"err", err,
			)
		} else {
			tdeps := handler.OrganizationDeps{
				Store:            orgTenantStore,
				OTECHFQDN:        os.Getenv("CATALYST_OTECH_FQDN"),
				OTECHIngressIPv4: os.Getenv("CATALYST_OTECH_INGRESS_IPV4"),
				// Multi-domain Sovereign pool (epic #825 / MD-3 #828).
				// Sourced from CATALYST_ORG_POOL_DOMAINS; empty falls to the
				// deployment record (poolDomainsForOrgCreate).
				ParentDomains: handler.LoadOrganizationParentDomainsFromEnv(),
				MaxRetryCount: 5,
			}
			// The values of the initial Applications — chart versions read
			// from env per Inviolable Principle 4. Empty values fall back to "*".
			tdeps.GitOps = handler.DefaultOrganizationGitOpsWriter{
				ChartVersions: handler.OrganizationChartVersions{
					WordPress: os.Getenv("CATALYST_ORG_BP_WORDPRESS_VER"),
					Stalwart:  os.Getenv("CATALYST_ORG_BP_STALWART_VER"),
					Agenity:   os.Getenv("CATALYST_ORG_BP_AGENITY_VER"),
				},
			}
			// DNS check — the BYO CNAME validator of the pipeline. The pipeline
			// writes no DNS record: the organization-controller is the one writer
			// of an Organization's names (CTL-202, condition DNSReady).
			tdeps.DNS = handler.DefaultOrganizationDNSChecker{}
			// The pipeline checks no identity client: the organization-controller
			// registers the Organization's console callback (CTL-203, condition
			// IdentityReady).
			h.SetOrganizationDeps(tdeps)
			log.Info("org-tenant: pipeline wired",
				"otech_fqdn", tdeps.OTECHFQDN,
				"max_retry", tdeps.MaxRetryCount,
			)
		}
	}

	// #4179 (criterion 4d) — rebuild the Organization console index from the
	// Organization objects (the one object both doors create) so a funnel
	// Org's console host is a tenant_kind=org host and /auth/org-handover
	// accepts its session; the same pass promotes the pipeline records held at
	// tenant_registered. Async + best-effort: never blocks readiness. No poll:
	// one pass at start, then one per burst of Organization and namespace
	// events of the informer cache (one pass only when the cache is not wired).
	go orgconsole.Run(context.Background(), orgWatch, h.ReconcileOrgConsolesOnce)

	// #6027 — the CREDENTIAL of the per-region console writes. The
	// organization-controller can only write into a peer region if a kubeconfig
	// for it exists in-cluster, as
	// `<cutover-ns>/cutover-secondary-kubeconfigs`. Until this loop existed the
	// only thing that ever wrote that Secret was runCutover — one call site, in
	// one file — so a 2-region Sovereign that had not run the operator-gated
	// self-sovereignty cutover held no credential for its own peer region, and
	// every per-Org console host answered only the share of the shared EIP's
	// round-robin that landed in region A. Measured on a test Sovereign: the Secret
	// NotFound in both regions, region B carrying zero per-Org listeners
	// against five pairs in region A. Same shape as #6015 one layer down, and
	// the same remedy: give the step its own level-triggered owner instead of
	// hanging it off an unrelated milestone. Chroot-only, no-op on a
	// single-region Sovereign, and idempotent to the point of writing nothing
	// once converged.
	go h.RunSecondaryKubeconfigSecretMaterializer(context.Background())

	// The routes are registered in routes.go and the routes_<concern>.go files.
	r := buildRouter(routeDeps{
		corsOrigin:   corsOrigin,
		log:          log,
		h:            h,
		ctx:          ctx,
		pprofEnabled: pprofEnabled,
		oidcProv:     oidcProv,
	})

	// TBD-V13 (issue #2016) — on-startup cutover resume, after the restored deployments' work starts (resume.go).
	//
	// The Self-Sovereignty Cutover engine runs as an in-process goroutine
	// spawned by HandleCutoverStart / HandleCutoverInternalTrigger. If
	// catalyst-api restarts mid-cutover (Pod evict, OOM, image bump), the
	// goroutine dies; the durable status ConfigMap records the in-flight
	// state but nothing auto-fires the engine on the fresh Pod. The
	// chart's Helm auto-trigger Job only runs on post-install/post-upgrade
	// hooks — it does NOT re-fire on a catalyst-api restart after the
	// chart is already installed.
	//
	// ResumeInterruptedCutover reads the status ConfigMap and, if a
	// cutover is in-flight, resets the in-flight step row and spawns
	// runCutover again. It is a no-op when the cutover is complete,
	// never started, or the chart is not installed.
	//
	// Wired BEFORE ListenAndServe so a startup-resume race against a
	// stale auto-trigger Job retry hitting the HTTP edge is serialised
	// through the in-process running flag (tryStartRun).
	resumeAfterRestart(ctx, h)

	// #5642 — always-on, loopback-ONLY pprof. catalyst-api OOMKills on a
	// ~60-minute metronome on one Sovereign and the retaining allocation cannot be
	// named without a heap profile of the LEAKING process. The pre-existing
	// CATALYST_PPROF_ENABLED flag above cannot supply one: it is read at
	// process start, so turning it on rolls the Pod and destroys the heap
	// that was about to be profiled. This listener is up from boot, is a
	// separate mux on its own listener (unreachable through the public
	// router on :8080), and binds 127.0.0.1 — no Service port, no ingress,
	// no NodePort. `kubectl port-forward` into the Pod's netns is the only
	// way in. See cmd/api/pprof_loopback.go for the full rationale.
	if ln, pprofErr := startLoopbackPprof(log, env("CATALYST_PPROF_LOOPBACK_ADDR", defaultPprofLoopbackAddr)); pprofErr != nil {
		log.Warn("pprof loopback listener not started — heap profiles unavailable on this Pod (#5642)", "err", pprofErr)
	} else if ln != nil {
		log.Info("pprof loopback listener ready — capture with: kubectl -n catalyst-system port-forward pod/$POD 6060:6060 (#5642)",
			"addr", ln.Addr().String())
	}

	// #5767 — graceful shutdown. This was a bare http.ListenAndServe, so
	// SIGTERM killed the process where it stood. That is not a cosmetic
	// gap: restoreFromStore's orphan-release goroutine calls pdm.Release,
	// THEN clears the dep's PDM pointers, THEN persists. Killed between the
	// first and last step it leaves an on-disk record still claiming a
	// reservation that no longer exists in PDM — the exact #489
	// "every Pod restart permanently locks a subdomain" symptom that
	// goroutine exists to prevent. A rolling restart is the most common
	// event in this platform's life, so the fix for #489 was itself
	// killable by the routine case.
	//
	// Order matters: Shutdown FIRST (stop accepting, drain in-flight
	// requests), then join the orphan releases. Draining first would let a
	// new request spawn work after we had already waited.
	srv.Handler = r
	drained := make(chan struct{})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		defer close(drained)
		drainOnSignal(sigCh, srv, h, &h.Provisioning, func(ctx context.Context) bool { return handler.StopLinkLoops(ctx, h) }, defaultDrainBudget, log)
	}()

	log.Info("catalyst api listening", "port", port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server error", "err", err)
		os.Exit(1)
	}
	// ErrServerClosed is the normal path out of a signalled shutdown, not a
	// failure — wait for the drain goroutine before returning so the process
	// does not exit while it is still joining.
	<-drained
	log.Info("catalyst api stopped cleanly")
}

// defaultMimirURL is the query frontend of the metrics store of the API's own
// region: the Pod metrics sparkline and the measure memory-efficiency
// (CMP-170) read it unless CATALYST_MIMIR_URL names another.
const defaultMimirURL = "http://mimir-query-frontend.mimir.svc.cluster.local:8080"

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// pubkeyPublishDecision is the outcome of the guard that decides whether the
// runtime signer's pubkey may overwrite the catalyst-handover-jwt-public
// Secret. Pure + table-testable (no cluster) — see main_test.go.
type pubkeyPublishDecision int

const (
	// pubkeyPublishWrite — the Secret's current value differs from ours and it
	// is safe to overwrite (mothership / Catalyst-Zero, or the Sovereign Secret
	// is empty/absent so there is no injected key to clobber).
	pubkeyPublishWrite pubkeyPublishDecision = iota
	// pubkeyPublishAlreadyCurrent — the Secret already carries our exact JWK.
	pubkeyPublishAlreadyCurrent
	// pubkeyPublishPreserveInjected — this is a Sovereign and the Secret already
	// holds a DIFFERENT key (the mothership-injected inbound-handover key).
	// Preserve it; publishing our local-signer key here would break owner
	// handover (#4450).
	pubkeyPublishPreserveInjected
)

// decidePubkeyPublish is the pure core of publishHandoverPubkey's write guard
// (#4450). Given the runtime signer's JWK, the Secret's current value (nil when
// the key is absent / Secret missing) and whether this process is a Sovereign
// (SOVEREIGN_FQDN set), it decides whether to overwrite.
//
// Why the Sovereign guard exists (#4450 root cause):
//
//	cloud-init seeds catalyst-handover-jwt-public with the MOTHERSHIP's public
//	key (the key the inbound owner-handover JWT must verify against — read by
//	auth_handover.go). On a Sovereign the local handoverSigner is a SEPARATE,
//	self-generated keypair (the mothership never shares its private key —
//	sovereignty). #4114 added an unconditional per-boot PATCH that published the
//	LOCAL signer's pubkey over the injected mothership key, so every
//	mothership-signed owner handover 401'd "invalid token". The local signer's
//	pubkey already reaches its real consumer (agenity openova-mcp) via openbao
//	(seedMCPBearer → secret/catalyst/agenity/<slug>/mcp-bearer), so the Secret
//	mirror is not needed on a Sovereign — preserve the injected key there.
//
// On the mothership (SOVEREIGN_FQDN empty) the Secret IS the local signer's
// mirror, so the original #4114 self-heal still applies: overwrite when stale.
// handoverSignersJWKSKey is the ADDITIVE key on the same
// catalyst-handover-jwt-public Secret that carries the full SET of RS256 public
// keys able to sign a bearer on this Sovereign, as an RFC 7517 JWKS.
//
// Why a set exists at all (#5175, UAT rows 212/213):
//
//	`public.jwk` holds exactly ONE key, and decidePubkeyPublish below
//	guarantees at most one signer's key ever occupies it on a Sovereign — the
//	mothership-injected inbound-handover key is deliberately preserved there
//	(#4450). But that Secret is also what off-pod verifiers read, and every
//	bearer a caller actually presents is signed by a catalyst-api's OWN
//	handoverjwt signer (HandlePinVerify / org_handover / org_enter_org /
//	seedMCPBearer all route through SignCustomClaims). Those signers are
//	self-generated by LoadOrGenerate from a key file on a per-Pod RWO PVC, so a
//	multi-region Sovereign has one per catalyst-api and none of them can take
//	`public.jwk` without breaking owner handover.
//
//	catalyst-api itself is immune because auth_handover.go verifies against a
//	CANDIDATE list — the mounted key, then its own (#4101, added after a single
//	pinned key rejected every Enter-org token with "crypto/rsa: verification
//	error"). Off-pod verifiers had no equivalent, so bp-openova-mcp refused
//	genuine Org-scoped bearers 3/3 with that same error while catalyst-api
//	answered 200 for the byte-identical string.
//
// This key is ADDITIVE: it never touches `public.jwk`, and each catalyst-api
// Pod adds its own key if absent. What leaves it again: a key that the renewal
// replaced (internal/sessionkey), and the parent's once the installation is
// released (signerSet).
const handoverSignersJWKSKey = "signers.jwks"

// maxPublishedSigners bounds the JWKS so repeated key regeneration (a wiped
// PVC, a re-provisioned region) cannot grow the Secret without limit. Oldest
// entries are dropped first; the set is ordered oldest→newest.
const maxPublishedSigners = 8

// mergeSignerJWKS folds `add` (one RSA JWK, as produced by
// handoverjwt.Signer.PublicJWK) into `existing` (a JWKS document, possibly
// empty/absent/garbage) and reports whether the document changed.
//
// Pure + table-testable, no cluster. Identity is the (n, e) pair, which is the
// key itself — `use`/`alg`/`kid` differences never create a duplicate entry.
// An unparseable `existing` is REPLACED rather than propagated: a corrupt
// mirror must not permanently wedge publication.
func mergeSignerJWKS(existing, add []byte) (updated []byte, changed bool, err error) {
	var addKey map[string]any
	if uErr := json.Unmarshal(add, &addKey); uErr != nil {
		return nil, false, fmt.Errorf("signers.jwks: added key is not JSON: %w", uErr)
	}
	n, _ := addKey["n"].(string)
	e, _ := addKey["e"].(string)
	if n == "" || e == "" {
		return nil, false, errors.New("signers.jwks: added key has no n/e")
	}

	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if len(existing) > 0 {
		// A parse failure leaves doc.Keys nil — start clean rather than fail.
		_ = json.Unmarshal(existing, &doc)
	}
	for _, k := range doc.Keys {
		kn, _ := k["n"].(string)
		ke, _ := k["e"].(string)
		if kn == n && ke == e {
			return existing, false, nil
		}
	}
	doc.Keys = append(doc.Keys, addKey)
	if len(doc.Keys) > maxPublishedSigners {
		doc.Keys = doc.Keys[len(doc.Keys)-maxPublishedSigners:]
	}
	out, mErr := json.Marshal(doc)
	if mErr != nil {
		return nil, false, fmt.Errorf("signers.jwks: marshal: %w", mErr)
	}
	return out, true, nil
}

func decidePubkeyPublish(pubJWK, current []byte, isSovereign bool) pubkeyPublishDecision {
	if current != nil && string(current) == string(pubJWK) {
		return pubkeyPublishAlreadyCurrent
	}
	// A non-empty, DIFFERENT existing value on a Sovereign is the
	// mothership-injected inbound-handover key — never clobber it.
	if isSovereign && len(current) > 0 {
		return pubkeyPublishPreserveInjected
	}
	return pubkeyPublishWrite
}

// patchHandoverSecret is the one write of the published keys: at the start of
// the process (patchPublicKeys) and when the session key is renewed
// (internal/sessionkey). It names the Secret itself, so it writes no other.
func patchHandoverSecret(ctx context.Context, cs kubernetes.Interface, patch []byte) error {
	ns, name, _ := sessionkey.Target()
	_, err := cs.CoreV1().Secrets(ns).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	return err
}

// signerSet is the document signers.jwks this process publishes when it
// starts: stored with own added, and changed says whether it differs from
// stored. published is the key in public.jwk, on a Sovereign its parent's. It
// belongs to the set until the release (gate nil), leaves it afterwards, and is
// neither added nor taken out while the release state cannot be read.
func signerSet(stored, published, own []byte, gate error) (set []byte, changed bool, err error) {
	set = stored
	if len(published) > 0 && gate == nil {
		if seeded, _, sErr := mergeSignerJWKS(set, published); sErr == nil {
			set = seeded
		}
	}
	if errors.Is(gate, released.ErrReleased) {
		set = withoutSignerJWK(set, published)
	}
	if set, _, err = mergeSignerJWKS(set, own); err != nil {
		return nil, false, err
	}
	return set, !bytes.Equal(set, stored), nil
}

// withoutSignerJWK returns the key set without the key of one.
func withoutSignerJWK(set, one []byte) []byte {
	var key struct{ N, E string }
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if json.Unmarshal(one, &key) != nil || key.N == "" || json.Unmarshal(set, &doc) != nil {
		return set
	}
	kept := slices.DeleteFunc(slices.Clone(doc.Keys), func(k map[string]any) bool { return k["n"] == key.N && k["e"] == key.E })
	if len(kept) == len(doc.Keys) {
		return set
	}
	doc.Keys = kept
	out, err := json.Marshal(doc)
	if err != nil {
		return set
	}
	return out
}

// publishHandoverPubkey PATCHes the catalyst-handover-jwt-public Secret's
// public.jwk with the runtime signer's ACTUAL public JWK so off-pod
// consumers verify session bearers against the same key catalyst-api signs
// with (#4114). Best-effort: a failure (no in-cluster config, RBAC denied,
// Secret absent) is logged, never fatal — the handover signer still works
// in-process; only the published mirror lags. The Secret name/namespace are
// the chart defaults, overridable via env for non-standard installs.
//
// #4450: on a Sovereign the Secret holds the MOTHERSHIP-injected public key
// (the inbound owner-handover verification key), NOT a mirror of the local
// signer — so the write is gated by decidePubkeyPublish to preserve it. See
// that function's doc for the full root-cause.
func publishHandoverPubkey(ctx context.Context, log *slog.Logger, pubJWK []byte) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Warn("handoverjwt: no in-cluster config; skipping pubkey publish (#4114)", "err", err)
		return
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Warn("handoverjwt: clientset build failed; skipping pubkey publish (#4114)", "err", err)
		return
	}
	writeHandoverPubkey(ctx, log, cs, pubJWK)
}

// writeHandoverPubkey reads the Secret and sets the entries that are not
// current, all with one write.
func writeHandoverPubkey(ctx context.Context, log *slog.Logger, cs kubernetes.Interface, pubJWK []byte) {
	entries := map[string][]byte{}
	ns, name, key := sessionkey.Target()

	// A Sovereign always carries SOVEREIGN_FQDN; the mothership / Catalyst-Zero
	// leaves it empty (see api-deployment.yaml line ~798).
	isSovereign := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != ""

	var current []byte
	var currentJWKS []byte
	if cur, getErr := cs.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{}); getErr == nil {
		if existing, ok := cur.Data[key]; ok {
			current = existing
		}
		if existing, ok := cur.Data[handoverSignersJWKSKey]; ok {
			currentJWKS = existing
		}
	}

	// Publish the SIGNER SET first, and unconditionally: its correctness does
	// not depend on which way the `public.jwk` decision below goes. See
	// handoverSignersJWKSKey for why one key is not enough, and signerSet for
	// the place of the key in `public.jwk` (#4450) in it.
	set, changed, mErr := signerSet(currentJWKS, current, pubJWK, released.From(func() (kubernetes.Interface, error) { return cs, nil })(ctx))
	if mErr != nil {
		log.Warn("handoverjwt: could not build the published signer set; off-pod verifiers keep the single-key view (#5175)",
			"secret", ns+"/"+name, "err", mErr)
	} else if changed {
		entries[handoverSignersJWKSKey] = set
	}

	switch decidePubkeyPublish(pubJWK, current, isSovereign) {
	case pubkeyPublishAlreadyCurrent:
		// Skip the write — avoids a needless write + Reloader bounce on every restart.
		log.Info("handoverjwt: published pubkey already current (#4114)", "secret", ns+"/"+name)
	case pubkeyPublishPreserveInjected:
		// #4450: preserve the mothership-injected inbound-handover key on a
		// Sovereign — overwriting it 401's every owner-handover JWT. The local
		// signer's pubkey reaches openova-mcp via openbao (seedMCPBearer), not
		// this Secret, so no consumer is regressed.
		log.Info("handoverjwt: preserving mothership-injected handover pubkey; not publishing local signer key (#4450)",
			"secret", ns+"/"+name)
	default:
		entries[key] = pubJWK
	}

	if len(entries) == 0 {
		return
	}
	names := slices.Sorted(maps.Keys(entries))
	if pErr := patchPublicKeys(ctx, cs, entries); pErr != nil {
		log.Warn("handoverjwt: publish PATCH failed; off-pod consumers may verify against a stale key (#4114, #5175)",
			"secret", ns+"/"+name, "entries", names, "err", pErr)
		return
	}
	log.Info("handoverjwt: published this signer's public key (#4114, #5175)", "secret", ns+"/"+name, "entries", names)
}

// patchPublicKeys sets the given entries of the Secret of public keys and
// leaves every other entry as it is.
func patchPublicKeys(ctx context.Context, cs kubernetes.Interface, entries map[string][]byte) error {
	patch, err := json.Marshal(map[string]any{"data": entries})
	if err != nil {
		return err
	}
	return patchHandoverSecret(ctx, cs, patch)
}

// startProcess is main's first action: configureProcess, then the reader of
// this parent's own variables document (flux-system/sovereign-variables),
// wired over the one shared in-cluster client (jobauth.InCluster) the
// installation documents are read with too, built only after the
// WatchListClient gate is off (SOV-810). A process that cannot build that
// client refuses to start and says what is missing: it never runs as a parent
// without a document.
func startProcess(log *slog.Logger) {
	configureProcess(log)
	if err := provisioner.WireOwnVariablesFrom(jobauth.InCluster); err != nil {
		log.Error("catalyst-api refuses to start: the reader of this parent's own variables document is not wired", "error", err)
		os.Exit(2)
	}
	if err := signinmail.CheckRelay(context.Background()); err != nil {
		log.Error("catalyst-api refuses to start: the mail relay's Secret is not the mounted one", "error", err)
		os.Exit(2)
	}
}

// configureProcess is the first step of startProcess, main's first action: it
// parses the command line, --cloud-credentials-dir among it
// (provisioner.RegisterFlags, CLD-106), and then disables the WatchListClient
// gate before any client is built (#4071).
func configureProcess(log *slog.Logger) {
	provisioner.RegisterFlags(flag.CommandLine)
	flag.Parse()
	wireInstallations()
	disableWatchListClient(log)
}

// wireInstallations makes the engine read the installation documents of the
// parent through the reader of the providers routes (CLD-162): by name for the
// effective profile, as a list for a deployment whose record names none.
func wireInstallations() {
	provisioner.WireInstallations(providersapi.FromCluster(jobauth.InCluster))
}

// disableWatchListClient turns OFF the client-go WatchListClient feature gate
// so every reflector built by this process uses the classic LIST+WATCH path
// instead of the streaming watch-list (#4071 — see the call site in main for
// the full root-cause analysis).
//
// The default client-go feature-gate implementation (k8s.io/client-go/features
// FeatureGates()) is an *envVarFeatureGates, whose concrete type carries a
// `Set(Feature, bool) error` method that takes precedence over both the
// built-in default and the KUBE_FEATURE_* env var. We type-assert to that
// method set (the exported Gates interface only declares Enabled) and Set the
// gate to false. The Set MUST happen before the first Enabled() read — i.e.
// before any client/informer is constructed — because the env-var snapshot is
// loaded exactly once on the first Enabled() call. configureProcess, the first
// step of main's first action, calls this before any client is built, so the
// ordering holds.
//
// If the assertion ever fails (a future client-go swaps the default gate
// implementation), fall back to the supported env-var mechanism so the gate is
// still disabled; both are honoured by client-go's own resolution order.
func disableWatchListClient(log *slog.Logger) {
	type settableGates interface {
		Set(clientgofeatures.Feature, bool) error
	}
	if g, ok := clientgofeatures.FeatureGates().(settableGates); ok {
		if err := g.Set(clientgofeatures.WatchListClient, false); err != nil {
			log.Warn("client-go: failed to disable WatchListClient via Set; falling back to env var",
				"err", err)
			_ = os.Setenv("KUBE_FEATURE_WatchListClient", "false")
			return
		}
		log.Info("client-go: WatchListClient feature gate disabled (reflectors use classic LIST+WATCH) — #4071")
		return
	}
	// Default gate implementation not settable — use the env-var mechanism,
	// which client-go reads on the first Enabled() call.
	_ = os.Setenv("KUBE_FEATURE_WatchListClient", "false")
	log.Info("client-go: WatchListClient disabled via KUBE_FEATURE_WatchListClient env var — #4071")
}

// envInt returns the parsed integer value of an env var, or fallback
// when unset / unparseable / non-positive. Used for bounded numeric
// runtime knobs (ring sizes, page limits, etc.) where a non-positive
// or unparseable value is always wrong.
func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := fmt.Sscanf(v, "%d", new(int))
	if err != nil || n != 1 {
		return fallback
	}
	// Re-parse via Sscanf into a real int (Sscanf above only verified
	// parse-ability with a throwaway target).
	var out int
	if _, err := fmt.Sscanf(v, "%d", &out); err != nil || out <= 0 {
		return fallback
	}
	return out
}

// startAuditBus returns the audit Bus of the API with its sender running: it
// delivers the records that the stream has not confirmed yet.
func startAuditBus(log *slog.Logger) *audit.Bus {
	bus := newAuditBusFromEnv(log)
	go bus.RunSender(context.Background())
	return bus
}

// newAuditBusFromEnv builds the audit Bus of the API. The capacity of its
// ring buffer is CATALYST_AUDIT_RING_CAPACITY (default
// audit.DefaultRingCapacity). With a publisher (see
// newRBACAuditPublisherFromEnv) every audit event goes to the JetStream
// stream, and natspub.NewAuditBus fills the ring at start with the newest
// events that the stream holds, so a restart of the Pod loses no listed
// event. An event waits in the folder CATALYST_AUDIT_OUTBOX_DIR, by default
// on the volume of the API, until the stream has confirmed it. Without a
// publisher the Bus runs in process only.
func newAuditBusFromEnv(log *slog.Logger) *audit.Bus {
	ringCap := envInt("CATALYST_AUDIT_RING_CAPACITY", audit.DefaultRingCapacity)
	outbox := env("CATALYST_AUDIT_OUTBOX_DIR", "/var/lib/catalyst/audit-outbox")
	return natspub.NewAuditBus(newRBACAuditPublisherFromEnv(log), ringCap, outbox, log)
}

// auditEventSource is the `source` attribute of every audit event:
// catalyst-api/<SOVEREIGN_FQDN>/<SOVEREIGN_PRIMARY_REGION>. A variable that
// is not set is written as "-".
func auditEventSource(getenv func(string) string) string {
	part := func(name string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return "-"
	}
	return "catalyst-api/" + part("SOVEREIGN_FQDN") + "/" + part("SOVEREIGN_PRIMARY_REGION")
}

// newRBACAuditPublisherFromEnv returns the publisher of the audit events
// (subject catalyst.audit.recorded.v1, contract C3) when CATALYST_NATS_URL
// is set, and nil when it is not. With nil the audit Bus runs in process
// only: the audit listing reports the transport `in-process`, and
// audit.Bus.PublishStrict fails. When NATS cannot be reached at start, the
// publisher connects later: until then the events of Publish wait in the
// outbox and PublishStrict fails.
func newRBACAuditPublisherFromEnv(log *slog.Logger) *natspub.AuditPublisher {
	url := os.Getenv("CATALYST_NATS_URL")
	if url == "" {
		return nil
	}
	source := auditEventSource(os.Getenv)
	p, err := natspub.NewAuditPublisher(url, source, log)
	if err != nil {
		log.Error("audit: NATS publisher init failed; audit events are kept in process only", "url", url, "err", err)
		return nil
	}
	log.Info("audit: NATS publisher wired", "url", url, "subject", natspub.AuditSubject, "source", source)
	return p
}

// envBool returns the parsed boolean value of an env var, or fallback
// when unset / unparseable. Truthy values: 1, t, T, true, TRUE, True.
func envBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "t", "T", "true", "TRUE", "True":
		return true
	case "0", "f", "F", "false", "FALSE", "False":
		return false
	default:
		return fallback
	}
}

// runTierRoleBootstrap waits for Keycloak to become reachable, then
// runs EnsureTierRealmRoles with capped backoff. Errors are logged and
// the goroutine exits — the next catalyst-api restart will pick the
// bootstrap up again. Re-runs are idempotent no-ops.
//
// Backoff: 5 attempts at 0s, 5s, 10s, 20s, 40s = ~75s total wall-clock
// at worst. Combined with the 30s Keycloak readiness wait, the bootstrap
// has up to ~105s to converge before the goroutine gives up. The
// Keycloak-config-cli Job (chart-install-time) is the orthogonal
// lifecycle and runs separately.
func runTierRoleBootstrap(ctx context.Context, log *slog.Logger, kc *keycloak.Client, realm string) {
	if err := waitForKeycloak(ctx, kc, 30*time.Second); err != nil {
		log.Error("kc-bootstrap: KC not reachable, skipping tier-role bootstrap",
			"err", err,
		)
		return
	}

	delays := []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}
	var lastErr error
	for i, d := range delays {
		if d > 0 {
			select {
			case <-ctx.Done():
				log.Warn("kc-bootstrap: context cancelled during backoff",
					"attempt", i+1,
				)
				return
			case <-time.After(d):
			}
		}
		err := kc.EnsureTierRealmRoles(ctx, realm)
		if err == nil {
			log.Info("kc-bootstrap: tier-role bootstrap converged",
				"attempt", i+1,
				"realm", realm,
			)
			return
		}
		lastErr = err
		log.Warn("kc-bootstrap: tier-role ensure failed; will retry",
			"attempt", i+1,
			"err", err,
		)
	}
	log.Error("kc-bootstrap: tier-role bootstrap gave up after all retries",
		"realm", realm,
		"err", lastErr,
	)
}

// runBakeTimeOwnerSeed converges D21 (the owner's UserAccess grant) when
// catalyst-api boots on a chroot Sovereign (TBD-A34 / issue #1891):
// without it D21 converged only after a PIN-login + handover, which a
// zero-touch verification probe cannot drive. It commits the grant's
// file through deps, the access routes' dependencies (CTL-210);
// setK8sCache starts it once the informer cache is wired.
//
// Skip conditions:
//   - deps is nil (no informer cache; CI / smoke / local dev).
//   - SOVEREIGN_FQDN env is empty (mother mode; contabo Catalyst-Zero).
//   - OPERATOR_EMAIL env is empty (chroot but orgEmail not yet stamped
//     into the sovereign-fqdn ConfigMap; the next Pod restart picks
//     it up once the orchestrator overlay writer commits).
//
// Retry: until it succeeds or ctx, the server's context, ends (SOV-658).
// The informer's first sync, the Git service and its token can each come
// many minutes after this process on a fresh installation, and a seed that
// gave up left the owner out of the user list until the hand-over sign-in.
// The wait doubles from settingRetryFirst to settingRetryMax, as the
// setting adoption's does, plus up to a fifth of jitter.
// Per docs/INVIOLABLE-PRINCIPLES.md #10 the email is logged at Info;
// nothing else (no JWTs, no secrets) is logged.
//
// Idempotency: EnsureOwnerUserAccess folds a grant that exists to nil,
// so this is safe to run before, after, or alongside the
// auth_handover.go-fired path.
func runBakeTimeOwnerSeed(ctx context.Context, log *slog.Logger, deps func(context.Context) (intent.Deps, error)) {
	if deps == nil {
		log.Info("user-access: bake-time owner seed skipped — no informer cache (no access dependencies)")
		return
	}
	fqdn := strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))
	if fqdn == "" {
		log.Info("user-access: bake-time owner seed skipped — SOVEREIGN_FQDN unset (mother mode)")
		return
	}
	email := strings.TrimSpace(os.Getenv("OPERATOR_EMAIL"))
	if email == "" {
		log.Info("user-access: bake-time owner seed skipped — OPERATOR_EMAIL unset (orgEmail not yet stamped on chroot)",
			"sovereignFQDN", fqdn,
		)
		return
	}

	wait := settingRetryFirst
	for attempt := 1; ; attempt++ {
		err := handler.EnsureOwnerUserAccess(ctx, deps, email, fqdn)
		if err == nil {
			// Per docs/INVIOLABLE-PRINCIPLES.md #10 the email is the
			// only operator-derived value logged here.
			log.Info("user-access: owner auto-seeded at bake-time (TBD-A34)",
				"attempt", attempt,
				"email", email,
				"sovereignFQDN", fqdn,
			)
			return
		}
		pause := wait + rand.N(wait/5+1) //nolint:gosec // spreads retries, guards nothing
		log.Warn("user-access: bake-time owner seed failed; will retry",
			"attempt", attempt,
			"retryIn", pause.String(),
			"err", err,
		)
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			log.Warn("user-access: bake-time owner seed stopped with the server before it succeeded",
				"attempt", attempt,
			)
			return
		case <-t.C:
		}
		if wait *= 2; wait > settingRetryMax {
			wait = settingRetryMax
		}
	}
}

// waitForKeycloak polls the Keycloak service-account token endpoint
// until it returns a token (KC is up) or the timeout elapses. The
// catalyst-api may start before Keycloak's HelmRelease finishes
// reconciling on a fresh Sovereign — this poll keeps the bootstrap
// goroutine quiet until KC is reachable, avoiding a flood of 5xx logs.
func waitForKeycloak(ctx context.Context, kc *keycloak.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	tick := 2 * time.Second
	var lastErr error
	for time.Now().Before(deadline) {
		// EnsureTierRealmRoles is idempotent on a populated realm but
		// expensive on a clean one — for the readiness check we only
		// need a single GET to confirm KC is up. The simplest path is
		// to call ListRealmRoles which exercises serviceAccountToken
		// then a single Admin GET.
		_, err := kc.ListRealmRoles(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tick):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("keycloak readiness timeout: %w", lastErr)
	}
	return fmt.Errorf("keycloak readiness timeout (no error captured)")
}

// #3985: the legacy `/api/v1/org/*` deprecatedAlias machinery (added by
// #3383 as a one-release bridge, Sunset 01 Jul 2026) has been REMOVED.
// Only the canonical `/api/v1/org/*` + `/api/v1/organizations` routes
// remain; the marketplace SPA + funnel walk now call the canonical paths
// directly.

// pathOnlyLogFormatter implements chi's middleware.LogFormatter so the
// access log line includes r.URL.Path but never the query string. The
// chroot Sovereign Console SPA appends `?access_token=<jwt>` to
// EventSource URLs (see auth/session.go ReadSessionToken) because the
// browser EventSource API cannot carry an Authorization header. Using
// chi's DefaultLogFormatter would emit r.RequestURI verbatim and leak
// the access token to stdout. Credential hygiene per CLAUDE.md §10.
type pathOnlyLogFormatter struct{}

// NewLogEntry captures the per-request fields we want to log AT request
// start time, mirroring chi's DefaultLogFormatter contract but stripping
// the query string entirely.
func (pathOnlyLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	return &pathOnlyLogEntry{
		method: r.Method,
		path:   r.URL.Path,
		proto:  r.Proto,
		remote: r.RemoteAddr,
		start:  time.Now(),
	}
}

type pathOnlyLogEntry struct {
	method string
	path   string
	proto  string
	remote string
	start  time.Time
}

// Write is invoked by chi.middleware.RequestLogger when the response
// has been fully sent. The function signature matches the LogEntry
// interface exactly — extra args are intentionally discarded.
func (e *pathOnlyLogEntry) Write(status, bytes int, _ http.Header, elapsed time.Duration, _ interface{}) {
	slog.Default().Info("http",
		"method", e.method,
		"path", e.path,
		"proto", e.proto,
		"status", status,
		"bytes", bytes,
		"elapsedMs", elapsed.Milliseconds(),
		"remote", e.remote,
	)
}

// Panic is invoked by chi.middleware.Recoverer when a downstream handler
// panics; the path-only contract still applies.
func (e *pathOnlyLogEntry) Panic(v interface{}, _ []byte) {
	slog.Default().Error("http panic",
		"method", e.method,
		"path", e.path,
		"panic", v,
	)
}

// mustHomeCoreClient returns a typed kubernetes.Interface for the
// catalyst-api's own (home) cluster. Used to read the optional
// kinds-registry ConfigMap. A nil return value disables ConfigMap
// loading — the default kinds registry is sufficient.
//
// In production the catalyst-api Pod runs with a ServiceAccount that
// has `get` on ConfigMaps in the catalyst namespace; out-of-cluster
// (CI, smoke test) the in-cluster config build fails and we return
// nil + a warn log.
func mustHomeCoreClient(log *slog.Logger) kubernetes.Interface {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Info("k8scache: in-cluster config unavailable; kinds ConfigMap loading disabled",
			"err", err,
		)
		return nil
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Warn("k8scache: home core client build failed",
			"err", err,
		)
		return nil
	}
	return c
}

// mustHomeDynamicClient returns a dynamic.Interface for the catalyst-api's
// own (home / chroot) cluster. Used by the catalog cluster-fallback shim
// (qa-loop iter-8 Fix #40) to read in-cluster Blueprint CRs when the
// upstream catalyst-catalog returns 404. Returns nil on out-of-cluster
// (CI / smoke) where in-cluster config is unavailable; the chained
// catalog client degrades to upstream-only behaviour without panic.
func mustHomeDynamicClient(log *slog.Logger) dynamic.Interface {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Info("catalog: in-cluster dynamic client unavailable; cluster fallback disabled",
			"err", err,
		)
		return nil
	}
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Warn("catalog: home dynamic client build failed; cluster fallback disabled",
			"err", err,
		)
		return nil
	}
	return c
}
