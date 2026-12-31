// AIP-204 — the writer of an Organization's agent space.
//
// Kit slot 86 installs the agent platform (bp-kagent) in cluster mode once in
// every region: one Substrate API (ate-system/api), one router and one
// credential provider. Each Organization runs its own agent controller,
// <slug>/kagent-controller, and that controller may act only inside the
// Substrate space ("atespace") named after the Organization. This file is the
// one writer of that space and of everything that ties the Organization's
// controller to it:
//
//   - the space <slug> on the Substrate API and the editor grant of
//     user:spiffe://cluster.local/ns/<slug>/sa/kagent-controller in its
//     access policy "default";
//   - the record ate-system/agent-space-names (slug -> Organization uid, or
//     "retired" once the Organization is removed: a space name is never
//     reused);
//   - the router's caller list and its per-Organization rule
//     (ate-system/atenet-router-agent-spaces, derived from the chart's
//     atenet-router-agentgateway-config);
//   - the credential provider's namespace policies
//     (ate-system/k8s-credential-provider-agent-spaces, derived from the
//     chart's k8s-credential-provider-namespace-policy);
//   - the two RoleBindings in the Organization's namespace that are the only
//     write and Secret-read rights the Substrate controllers hold there.
//
// At the removal it also clears the Organization's snapshots
// (agent_snapshots.go).
//
// Design note.
//
// How a call is attributed. Every call into the Substrate, and every request
// through its router, is attributed by the caller's Pod certificate: mutual
// TLS, the principal is the first URI SAN of the client certificate the
// signer podidentity.podcert.ate.dev/identity issued to the Pod's service
// account, spiffe://cluster.local/ns/<namespace>/sa/<service account>. This
// controller calls as spiffe://cluster.local/ns/catalyst-system/sa/
// catalyst-organization-controller, the one bootstrap owner of the Substrate.
// An Organization's agent controller calls as .../ns/<slug>/sa/kagent-controller
// and is editor of the space <slug> only; an editor cannot widen its own grant
// (spike AIP-031). The router admits only the listed callers and answers 403
// when the ate-target-actor of a request names a space other than the
// caller's own.
//
// What an agent can say to its own Organization's agent controller. The
// controller serves A2A and MCP on port 8083 and believes the bearer it is
// given. Towards its own controller the Substrate's egress gateway puts the
// agent's own signed token in place of the Authorization header, so an agent
// arrives there as itself and cannot state a User.
//
// What holds an agent off another Organization's controller. The workers run in
// ate-system, and each Organization's policy there lets its own workers reach
// cluster DNS and the egress gateway and nothing else. That gateway is ONE for
// all Organizations, every controller's port 8083 admits it, and towards any
// address but the agent's own controller it leaves the Authorization header as
// it is. So the network does not separate the Organizations there, the list of
// destinations does: the gateway lets an agent reach only the hosts and ports
// that its own controller compiled from the objects of its Organization, and
// resolves each host itself. The admission policy
// agent-destinations-own-organization (platform/kyverno-policies), which the API
// server judges itself, refuses an object that names the controller of another
// Organization, or port 8083 of anything but the own one, and endpoints written
// by hand that would lead to one. No verifier stands in front of port 8083.
package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	// AgentSpaceFinalizer holds the Organization until its space and grants
	// are removed.
	AgentSpaceFinalizer = "orgs.openova.io/agent-space"
	// AgentSpaceAPIURLEnv names the Substrate API; empty switches the writer off.
	AgentSpaceAPIURLEnv = "CATALYST_AGENT_SPACE_API_URL"
	// AgentSpaceNamespace is the namespace of the agent platform (kit slot 86).
	AgentSpaceNamespace = "ate-system"
	// AgentSpaceNamesConfigMap records every space name ever given out.
	AgentSpaceNamesConfigMap = "agent-space-names"
	// AgentSpaceRetired marks a space name whose Organization was removed.
	AgentSpaceRetired = "retired"

	agentSpaceRouterBase    = "atenet-router-agentgateway-config"
	agentSpaceRouterDerived = "atenet-router-agent-spaces"
	agentSpaceRouterKey     = "config.yaml"

	// The egress injector (upstream k8s-credential-provider): its namespace
	// policy, its read grant in a space's namespace and its account.
	agentSpaceInjectorBase       = "k8s-credential-provider-namespace-policy"
	agentSpaceInjectorDerived    = "k8s-credential-provider-agent-spaces"
	agentSpaceInjectorKey        = "namespace-policy.yaml"
	agentSpaceInjectorBinding    = "k8s-credential-provider-agent-space"
	agentSpaceInjectorRole       = "k8s-credential-provider-secret-reader"
	agentSpaceInjectorSA         = "k8s-credential-provider"
	agentSpaceControllerBinding  = "ate-controller-agent-space"
	agentSpaceControllerRole     = "ate-controller-agent-space-writer"
	agentSpaceControllerSA       = "ate-controller"
	agentSpaceAllowPrefix        = "source.spiffeId in "
	agentSpaceForbiddenBody      = "ate-target-actor names an atespace this caller may not reach"
	agentSpacePolicyName         = "default"
	agentSpaceEditorRole         = "editor"
	agentSpaceControlService     = "/substrate.ateapi.v1.Control/"
	agentSpaceMaxReply           = 1 << 20
	agentSpaceCallTimeout        = 20 * time.Second
	agentSpaceServerCAFile       = "/run/servicedns-ca/trust-bundle.pem"
	agentSpaceClientBundleFile   = "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
	agentSpaceManagedByLabel     = "app.kubernetes.io/managed-by"
	agentSpaceManagedByValue     = "catalyst-organization-controller"
	agentSpaceTrustDomainPrefix  = "spiffe://cluster.local/ns/"
	agentSpaceAgentControllerSA  = "kagent-controller"
	grpcCodeNotFound             = 5
	grpcCodeAlreadyExists        = 6
	grpcCodeNotAnRPCError        = -1
	agentSpaceProtoWireVarint    = 0
	agentSpaceProtoWireFixed64   = 1
	agentSpaceProtoWireBytes     = 2
	agentSpaceProtoWireFixed32   = 5
	agentSpaceGRPCFrameHeaderLen = 5
)

// AgentSpaceWriter creates and removes an Organization's space on the
// Substrate API and the objects that tie its agent controller to it.
type AgentSpaceWriter struct {
	// APIURL is the base URL of the Substrate API, https://api.ate-system.svc:443.
	APIURL string
	// Namespace is the agent platform's namespace, ate-system.
	Namespace string
	// Transport returns the mutual-TLS round tripper of one pass; it is
	// called once per Ensure or Teardown so a rotated certificate is used.
	Transport func() (http.RoundTripper, error)
	// SnapshotStoreURL is the S3 address of the workers' snapshots.
	SnapshotStoreURL string
	// SnapshotKeyDir holds the access key of that store as files.
	SnapshotKeyDir string
	// Reader reads without a cache (the manager's API reader).
	Reader client.Reader
	// Client writes.
	Client client.Client
	// Now is the clock of the snapshots' settle time; time.Now when nil.
	Now func() time.Time
}

// NewAgentSpaceWriterFromEnv returns the writer when CATALYST_AGENT_SPACE_API_URL
// is set, nil otherwise.
func NewAgentSpaceWriterFromEnv(reader client.Reader, c client.Client) *AgentSpaceWriter {
	u := strings.TrimSpace(os.Getenv(AgentSpaceAPIURLEnv))
	if u == "" {
		return nil
	}
	return &AgentSpaceWriter{
		APIURL:    u,
		Namespace: AgentSpaceNamespace,
		Transport: podCertTransport(agentSpaceServerCAFile, agentSpaceClientBundleFile),
		Reader:    reader,
		Client:    c,

		SnapshotStoreURL: strings.TrimSpace(os.Getenv(AgentSnapshotStoreURLEnv)),
		SnapshotKeyDir:   agentSnapshotKeyDir,
	}
}

// podCertTransport trusts the servicedns CA and presents the Pod's own
// podidentity certificate, read again at every handshake.
func podCertTransport(caFile, bundleFile string) func() (http.RoundTripper, error) {
	return func() (http.RoundTripper, error) {
		ca, err := os.ReadFile(filepath.Clean(caFile))
		if err != nil {
			return nil, fmt.Errorf("read the Substrate API CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("no certificate in %s", caFile)
		}
		return &http.Transport{
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: agentSpaceCallTimeout,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				RootCAs:    pool,
				NextProtos: []string{"h2"},
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					b, err := os.ReadFile(filepath.Clean(bundleFile))
					if err != nil {
						return nil, fmt.Errorf("read the Pod certificate: %w", err)
					}
					c, err := tls.X509KeyPair(b, b)
					if err != nil {
						return nil, fmt.Errorf("parse the Pod certificate: %w", err)
					}
					return &c, nil
				},
			},
		}, nil
	}
}

// agentControllerID is the SPIFFE ID of an Organization's agent controller.
func agentControllerID(slug string) string {
	return agentSpaceTrustDomainPrefix + slug + "/sa/" + agentSpaceAgentControllerSA
}

// agentControllerMember is that ID as a member of an access policy binding.
func agentControllerMember(slug string) string {
	return "user:" + agentControllerID(slug)
}

func validAgentSpaceSlug(slug string) error {
	if errs := validation.IsDNS1123Label(slug); len(errs) > 0 {
		return fmt.Errorf("agent space name %q: %s", slug, strings.Join(errs, "; "))
	}
	return nil
}

// claimAgentSpace decides whether the Organization with uid may hold the space
// name, given what the record holds for it: write=true means record it now.
func claimAgentSpace(slug, recorded string, present bool, uid string) (write bool, err error) {
	switch {
	case !present:
		return true, nil
	case recorded == uid:
		return false, nil
	case recorded == AgentSpaceRetired:
		return false, fmt.Errorf("agent space name %q was held by a removed Organization and is never reused", slug)
	default:
		return false, fmt.Errorf("agent space name %q belongs to the Organization with uid %s", slug, recorded)
	}
}

type agentSpaceTeardownAction int

const (
	agentSpaceLeave agentSpaceTeardownAction = iota
	agentSpaceRewriteConfigs
	agentSpaceRemove
)

// teardownAgentSpace decides what removing the Organization with uid does.
func teardownAgentSpace(recorded string, present bool, uid string) agentSpaceTeardownAction {
	switch {
	case present && recorded == uid:
		return agentSpaceRemove
	case present && recorded == AgentSpaceRetired:
		return agentSpaceRewriteConfigs
	default:
		return agentSpaceLeave
	}
}

// Ensure creates the Organization's space and grants. pending is true while
// the Organization's namespace does not exist yet (the RoleBindings wait for it).
func (w *AgentSpaceWriter) Ensure(ctx context.Context, org *orgapi.Organization) (pending bool, err error) {
	slug := org.Spec.Slug
	if err := validAgentSpaceSlug(slug); err != nil {
		return false, err
	}
	names, err := w.readNames(ctx)
	if err != nil {
		return false, err
	}
	recorded, present := names.Data[slug]
	write, err := claimAgentSpace(slug, recorded, present, string(org.UID))
	if err != nil {
		return false, err
	}
	if write {
		if err := w.recordName(ctx, names, slug, string(org.UID)); err != nil {
			return false, err
		}
	}
	if err := w.ensureSpace(ctx, slug); err != nil {
		return false, err
	}
	if err := w.writeConfigs(ctx); err != nil {
		return false, err
	}
	return w.ensureGrants(ctx, slug)
}

// Teardown removes the Organization's space and grants, clears its snapshots and
// retires its name. wait is above 0 while the snapshot store has to stay empty
// (settleSnapshots): the Organization is held and Teardown is called again
// after it. The name is retired last: until then a repeated pass does every
// step again.
func (w *AgentSpaceWriter) Teardown(ctx context.Context, org *orgapi.Organization) (wait time.Duration, err error) {
	slug := org.Spec.Slug
	if validAgentSpaceSlug(slug) != nil {
		return 0, nil
	}
	names, err := w.readNames(ctx)
	if err != nil {
		return 0, err
	}
	recorded, present := names.Data[slug]
	switch teardownAgentSpace(recorded, present, string(org.UID)) {
	case agentSpaceLeave:
		if !present {
			ctrl.LoggerFrom(ctx).Info("no record of this name: no agent space of it was written here, and nothing is removed from the agent platform or its snapshot store",
				"organization", org.Name, "namespace", slug, "record", w.Namespace+"/"+AgentSpaceNamesConfigMap)
		}
		return 0, nil
	case agentSpaceRewriteConfigs:
		return 0, w.writeConfigs(ctx)
	}
	if err := w.withTransport(func(rt http.RoundTripper) error {
		_, err := w.call(ctx, rt, "DeleteAtespace", deleteAtespaceRequest(slug))
		if err != nil && rpcCode(err) != grpcCodeNotFound {
			return err
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, rb := range agentSpaceRoleBindings(slug) {
		if err := w.Client.Delete(ctx, rb); err != nil && !apierrors.IsNotFound(err) {
			return 0, fmt.Errorf("delete rolebinding %s/%s: %w", rb.Namespace, rb.Name, err)
		}
	}
	if wait, err := w.settleSnapshots(ctx, names, slug); err != nil || wait > 0 {
		return wait, err
	}
	delete(names.Annotations, agentSnapshotsEmptySince+slug)
	if err := w.recordName(ctx, names, slug, AgentSpaceRetired); err != nil {
		return 0, err
	}
	return 0, w.writeConfigs(ctx)
}

func (w *AgentSpaceWriter) withTransport(fn func(http.RoundTripper) error) error {
	rt, err := w.Transport()
	if err != nil {
		return err
	}
	defer func() {
		if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
			c.CloseIdleConnections()
		}
	}()
	return fn(rt)
}

// ensureSpace creates the space and grants the Organization's agent
// controller the editor role in its access policy.
func (w *AgentSpaceWriter) ensureSpace(ctx context.Context, slug string) error {
	member := agentControllerMember(slug)
	return w.withTransport(func(rt http.RoundTripper) error {
		if _, err := w.call(ctx, rt, "CreateAtespace", createAtespaceRequest(slug)); err != nil && rpcCode(err) != grpcCodeAlreadyExists {
			return err
		}
		policy, err := w.call(ctx, rt, "GetAtespaceAccessPolicy", getPolicyRequest(slug))
		switch {
		case rpcCode(err) == grpcCodeNotFound:
			_, err = w.call(ctx, rt, "CreateAtespaceAccessPolicy", writePolicyRequest(slug, newEditorPolicy(member)))
			return err
		case err != nil:
			return err
		}
		merged, changed, err := mergeEditor(policy, member)
		if err != nil {
			return fmt.Errorf("access policy of space %q: %w", slug, err)
		}
		if !changed {
			return nil
		}
		_, err = w.call(ctx, rt, "UpdateAtespaceAccessPolicy", writePolicyRequest(slug, merged))
		return err
	})
}

func (w *AgentSpaceWriter) readNames(ctx context.Context) (*corev1.ConfigMap, error) {
	var cm corev1.ConfigMap
	err := w.Reader.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: AgentSpaceNamesConfigMap}, &cm)
	if apierrors.IsNotFound(err) {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: w.Namespace,
			Name:      AgentSpaceNamesConfigMap,
			Labels:    map[string]string{agentSpaceManagedByLabel: agentSpaceManagedByValue},
		}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", w.Namespace, AgentSpaceNamesConfigMap, err)
	}
	return &cm, nil
}

// recordName writes slug=value into the record.
func (w *AgentSpaceWriter) recordName(ctx context.Context, cm *corev1.ConfigMap, slug, value string) error {
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[slug] = value
	return w.writeNames(ctx, cm)
}

// writeNames writes the record; a concurrent change of it fails the write on
// its resourceVersion and the pass is retried.
func (w *AgentSpaceWriter) writeNames(ctx context.Context, cm *corev1.ConfigMap) error {
	if cm.ResourceVersion == "" {
		if err := w.Client.Create(ctx, cm); err != nil {
			return fmt.Errorf("create %s/%s: %w", cm.Namespace, cm.Name, err)
		}
		return nil
	}
	if err := w.Client.Update(ctx, cm); err != nil {
		return fmt.Errorf("update %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return nil
}

// liveAgentSpaces returns the sorted names of the spaces whose Organization exists.
func (w *AgentSpaceWriter) liveAgentSpaces(ctx context.Context) ([]string, error) {
	names, err := w.readNames(ctx)
	if err != nil {
		return nil, err
	}
	var live []string
	for slug, v := range names.Data {
		if v != AgentSpaceRetired && validAgentSpaceSlug(slug) == nil {
			live = append(live, slug)
		}
	}
	sort.Strings(live)
	return live, nil
}

// writeConfigs derives the router's and the credential provider's
// configuration from the chart's own and the live spaces.
func (w *AgentSpaceWriter) writeConfigs(ctx context.Context) error {
	live, err := w.liveAgentSpaces(ctx)
	if err != nil {
		return err
	}
	var router corev1.ConfigMap
	if err := w.Reader.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: agentSpaceRouterBase}, &router); err != nil {
		return fmt.Errorf("read the router configuration %s/%s: %w", w.Namespace, agentSpaceRouterBase, err)
	}
	routerCfg, err := deriveRouterConfig(router.Data[agentSpaceRouterKey], live)
	if err != nil {
		return err
	}
	if err := w.putConfigMap(ctx, agentSpaceRouterDerived, agentSpaceRouterKey, routerCfg); err != nil {
		return err
	}
	var injector corev1.ConfigMap
	base := ""
	err = w.Reader.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: agentSpaceInjectorBase}, &injector)
	switch {
	case err == nil:
		base = injector.Data[agentSpaceInjectorKey]
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("read %s/%s: %w", w.Namespace, agentSpaceInjectorBase, err)
	}
	policy, err := deriveNamespacePolicy(base, live)
	if err != nil {
		return err
	}
	return w.putConfigMap(ctx, agentSpaceInjectorDerived, agentSpaceInjectorKey, policy)
}

func (w *AgentSpaceWriter) putConfigMap(ctx context.Context, name, key, value string) error {
	var cm corev1.ConfigMap
	err := w.Reader.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: name}, &cm)
	if apierrors.IsNotFound(err) {
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: w.Namespace,
				Name:      name,
				Labels:    map[string]string{agentSpaceManagedByLabel: agentSpaceManagedByValue},
			},
			Data: map[string]string{key: value},
		}
		if err := w.Client.Create(ctx, &cm); err != nil {
			return fmt.Errorf("create %s/%s: %w", w.Namespace, name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", w.Namespace, name, err)
	}
	if v, ok := cm.Data[key]; ok && v == value {
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = value
	if err := w.Client.Update(ctx, &cm); err != nil {
		return fmt.Errorf("update %s/%s: %w", w.Namespace, name, err)
	}
	return nil
}

// agentSpaceRoleBindings are the two grants in the Organization's namespace.
func agentSpaceRoleBindings(slug string) []*rbacv1.RoleBinding {
	mk := func(name, role, sa string) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: slug,
				Name:      name,
				Labels:    map[string]string{agentSpaceManagedByLabel: agentSpaceManagedByValue},
			},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa, Namespace: AgentSpaceNamespace}},
		}
	}
	return []*rbacv1.RoleBinding{
		mk(agentSpaceInjectorBinding, agentSpaceInjectorRole, agentSpaceInjectorSA),
		mk(agentSpaceControllerBinding, agentSpaceControllerRole, agentSpaceControllerSA),
	}
}

// ensureGrants writes the two RoleBindings; it never creates the namespace.
func (w *AgentSpaceWriter) ensureGrants(ctx context.Context, slug string) (pending bool, err error) {
	var ns corev1.Namespace
	err = w.Reader.Get(ctx, types.NamespacedName{Name: slug}, &ns)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read namespace %s: %w", slug, err)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return true, nil
	}
	for _, want := range agentSpaceRoleBindings(slug) {
		var got rbacv1.RoleBinding
		err := w.Reader.Get(ctx, client.ObjectKeyFromObject(want), &got)
		switch {
		case apierrors.IsNotFound(err):
			if err := w.Client.Create(ctx, want); err != nil {
				return false, fmt.Errorf("create rolebinding %s/%s: %w", want.Namespace, want.Name, err)
			}
			continue
		case err != nil:
			return false, fmt.Errorf("read rolebinding %s/%s: %w", want.Namespace, want.Name, err)
		}
		if got.RoleRef != want.RoleRef {
			return false, fmt.Errorf("rolebinding %s/%s refers to %s %s, not %s %s",
				want.Namespace, want.Name, got.RoleRef.Kind, got.RoleRef.Name, want.RoleRef.Kind, want.RoleRef.Name)
		}
		if reflect.DeepEqual(got.Subjects, want.Subjects) {
			continue
		}
		got.Subjects = want.Subjects
		if err := w.Client.Update(ctx, &got); err != nil {
			return false, fmt.Errorf("update rolebinding %s/%s: %w", want.Namespace, want.Name, err)
		}
	}
	return false, nil
}

// deriveRouterConfig adds every live space's agent controller to the router's
// caller list and, on every route of the Substrate ingress, a rule that
// answers 403 when that caller names an actor outside its own space.
func deriveRouterConfig(base string, live []string) (string, error) {
	doc, err := yamlToMap(base)
	if err != nil {
		return "", fmt.Errorf("router configuration: %w", err)
	}
	if err := addRouterCallers(doc, live); err != nil {
		return "", err
	}
	rules := make([]any, 0, len(live))
	for _, slug := range live {
		rules = append(rules, map[string]any{
			"condition": agentSpaceRouterCondition(slug),
			"status":    http.StatusForbidden,
			"body":      agentSpaceForbiddenBody,
		})
	}
	routes := 0
	for _, r := range routerRoutes(doc) {
		policies, ok := r["policies"].(map[string]any)
		if !ok || policies["substrateIngress"] == nil {
			continue
		}
		routes++
		direct, _ := policies["directResponse"].(map[string]any)
		if direct == nil {
			direct = map[string]any{}
			policies["directResponse"] = direct
		}
		conditional, _ := direct["conditional"].([]any)
		direct["conditional"] = appendNewConditions(conditional, rules)
	}
	if routes == 0 {
		return "", errors.New("router configuration: no route carries substrateIngress")
	}
	return mapToYAML(doc)
}

// agentSpaceRouterCondition is true when the caller is the slug's agent
// controller and the request does not name an actor of its own space in every
// ate-target-actor header it carries.
func agentSpaceRouterCondition(slug string) string {
	return fmt.Sprintf("source.spiffeId == '%s' && !("+
		"('ate-target-actor' in request.headers || 'ate-target-actor' in source.connectHeaders) && "+
		"(!('ate-target-actor' in request.headers) || request.headers['ate-target-actor'].startsWith('%s/')) && "+
		"(!('ate-target-actor' in source.connectHeaders) || source.connectHeaders['ate-target-actor'].startsWith('%s/')))",
		agentControllerID(slug), slug, slug)
}

func appendNewConditions(have []any, add []any) []any {
	seen := map[string]bool{}
	for _, c := range have {
		if m, ok := c.(map[string]any); ok {
			if s, ok := m["condition"].(string); ok {
				seen[s] = true
			}
		}
	}
	out := append([]any{}, have...)
	for _, c := range add {
		s := c.(map[string]any)["condition"].(string)
		if !seen[s] {
			seen[s] = true
			out = append(out, c)
		}
	}
	return out
}

// addRouterCallers rewrites the one networkAuthorization rule
// `source.spiffeId in [...]` to the union of its list and the live callers.
func addRouterCallers(doc map[string]any, live []string) error {
	fp, _ := doc["frontendPolicies"].(map[string]any)
	na, _ := fp["networkAuthorization"].(map[string]any)
	rules, _ := na["rules"].([]any)
	var target map[string]any
	for _, r := range rules {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		if s, ok := m["allow"].(string); ok && strings.HasPrefix(strings.TrimSpace(s), agentSpaceAllowPrefix) {
			if target != nil {
				return errors.New("router configuration: more than one source.spiffeId rule")
			}
			target = m
		}
	}
	if target == nil {
		return errors.New("router configuration: no source.spiffeId rule in frontendPolicies.networkAuthorization")
	}
	var ids []string
	list := strings.TrimPrefix(strings.TrimSpace(target["allow"].(string)), agentSpaceAllowPrefix)
	if err := json.Unmarshal([]byte(list), &ids); err != nil {
		return fmt.Errorf("router configuration: the caller list %q: %w", list, err)
	}
	for _, slug := range live {
		ids = append(ids, agentControllerID(slug))
	}
	sort.Strings(ids)
	uniq := ids[:0]
	for i, id := range ids {
		if i == 0 || id != ids[i-1] {
			uniq = append(uniq, id)
		}
	}
	b, err := json.Marshal(append([]string{}, uniq...))
	if err != nil {
		return err
	}
	target["allow"] = agentSpaceAllowPrefix + string(b)
	return nil
}

// routerRoutes returns the top-level routes and the routes of every listener.
func routerRoutes(doc map[string]any) []map[string]any {
	var out []map[string]any
	add := func(v any) {
		list, _ := v.([]any)
		for _, r := range list {
			if m, ok := r.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	add(doc["routes"])
	binds, _ := doc["binds"].([]any)
	for _, b := range binds {
		bm, _ := b.(map[string]any)
		listeners, _ := bm["listeners"].([]any)
		for _, l := range listeners {
			lm, _ := l.(map[string]any)
			add(lm["routes"])
		}
	}
	return out
}

// deriveNamespacePolicy writes, for every live space, the policy that lets the
// credential provider read Secrets for it from the Organization's own
// namespace only. An entry the base already holds for a live space is
// replaced, never kept: a wider list there would let the space read another
// namespace's Secrets.
func deriveNamespacePolicy(base string, live []string) (string, error) {
	doc, err := yamlToMap(base)
	if err != nil {
		return "", fmt.Errorf("namespace policy: %w", err)
	}
	isLive := map[string]bool{}
	for _, slug := range live {
		isLive[slug] = true
	}
	var policies []any
	existing, _ := doc["policies"].([]any)
	for _, p := range existing {
		if m, ok := p.(map[string]any); ok {
			if s, ok := m["atespace"].(string); ok && isLive[s] {
				continue
			}
		}
		policies = append(policies, p)
	}
	for _, slug := range live {
		policies = append(policies, map[string]any{"atespace": slug, "allowedNamespaces": []any{slug}})
	}
	if policies == nil {
		policies = []any{}
	}
	doc["policies"] = policies
	return mapToYAML(doc)
}

func yamlToMap(s string) (map[string]any, error) {
	j, err := yaml.YAMLToJSON([]byte(s))
	if err != nil {
		return nil, err
	}
	doc := map[string]any{}
	if bytes.Equal(bytes.TrimSpace(j), []byte("null")) {
		return doc, nil
	}
	dec := json.NewDecoder(bytes.NewReader(j))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func mapToYAML(doc map[string]any) (string, error) {
	j, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	y, err := yaml.JSONToYAML(j)
	if err != nil {
		return "", err
	}
	return string(y), nil
}

// agentSpaceRPCError is a non-OK gRPC status of the Substrate API.
type agentSpaceRPCError struct {
	Method  string
	Code    int
	Message string
}

func (e *agentSpaceRPCError) Error() string {
	return fmt.Sprintf("substrate %s: grpc status %d: %s", e.Method, e.Code, e.Message)
}

// rpcCode is the gRPC status code of err: 0 for nil, -1 when err is not a status.
func rpcCode(err error) int {
	if err == nil {
		return 0
	}
	var e *agentSpaceRPCError
	if errors.As(err, &e) {
		return e.Code
	}
	return grpcCodeNotAnRPCError
}

// call makes one unary gRPC call of the Substrate Control service.
func (w *AgentSpaceWriter) call(ctx context.Context, rt http.RoundTripper, method string, req []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, agentSpaceCallTimeout)
	defer cancel()
	frame, err := grpcFrame(req)
	if err != nil {
		return nil, fmt.Errorf("substrate %s: %w", method, err)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(w.APIURL, "/")+agentSpaceControlService+method, bytes.NewReader(frame))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/grpc")
	hreq.Header.Set("Te", "trailers")
	resp, err := rt.RoundTrip(hreq)
	if err != nil {
		return nil, fmt.Errorf("substrate %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, agentSpaceMaxReply+1))
	if err != nil {
		return nil, fmt.Errorf("substrate %s: read the reply: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("substrate %s: HTTP %d", method, resp.StatusCode)
	}
	if len(body) > agentSpaceMaxReply {
		return nil, fmt.Errorf("substrate %s: reply larger than %d bytes", method, agentSpaceMaxReply)
	}
	status, message := resp.Trailer.Get("Grpc-Status"), resp.Trailer.Get("Grpc-Message")
	if status == "" {
		status, message = resp.Header.Get("Grpc-Status"), resp.Header.Get("Grpc-Message")
	}
	if status == "" {
		return nil, fmt.Errorf("substrate %s: no grpc-status in the reply", method)
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return nil, fmt.Errorf("substrate %s: grpc-status %q", method, status)
	}
	if code != 0 {
		if m, uerr := url.PathUnescape(message); uerr == nil {
			message = m
		}
		return nil, &agentSpaceRPCError{Method: method, Code: code, Message: message}
	}
	if len(body) < agentSpaceGRPCFrameHeaderLen {
		return nil, fmt.Errorf("substrate %s: no message in the reply", method)
	}
	if body[0] != 0 {
		return nil, fmt.Errorf("substrate %s: compressed reply", method)
	}
	if n := binary.BigEndian.Uint32(body[1:agentSpaceGRPCFrameHeaderLen]); int64(n) != int64(len(body)-agentSpaceGRPCFrameHeaderLen) {
		return nil, fmt.Errorf("substrate %s: reply frame of %d bytes holds %d", method, n, len(body)-agentSpaceGRPCFrameHeaderLen)
	}
	return body[agentSpaceGRPCFrameHeaderLen:], nil
}

// grpcFrame puts msg behind the five-byte header of an uncompressed gRPC message.
func grpcFrame(msg []byte) ([]byte, error) {
	size := len(msg)
	if size < 0 || size > agentSpaceMaxReply {
		return nil, fmt.Errorf("message of %d bytes", size)
	}
	frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(size))
	return append(frame, msg...), nil
}

// The requests of substrate.ateapi.v1.Control, encoded by hand: ObjectRef{name=2}
// names a space, Atespace{metadata=1}, ResourceMetadata{name=2},
// AccessPolicy{metadata=1, bindings=2}, Binding{role=1, members=2}.

func objectRef(slug string) []byte { return pbAppendString(nil, 2, slug) }

func createAtespaceRequest(slug string) []byte {
	metadata := pbAppendString(nil, 2, slug)
	atespace := pbAppendBytes(nil, 1, metadata)
	return pbAppendBytes(nil, 1, atespace)
}

func getPolicyRequest(slug string) []byte {
	return pbAppendString(pbAppendBytes(nil, 1, objectRef(slug)), 2, agentSpacePolicyName)
}

func deleteAtespaceRequest(slug string) []byte { return pbAppendBytes(nil, 1, objectRef(slug)) }

func writePolicyRequest(slug string, policy []byte) []byte {
	return pbAppendBytes(pbAppendBytes(nil, 1, objectRef(slug)), 2, policy)
}

func binding(role, member string) []byte {
	return pbAppendString(pbAppendString(nil, 1, role), 2, member)
}

func newEditorPolicy(member string) []byte {
	metadata := pbAppendString(nil, 2, agentSpacePolicyName)
	return pbAppendBytes(pbAppendBytes(nil, 1, metadata), 2, binding(agentSpaceEditorRole, member))
}

// mergeEditor adds member to the editor binding of an access policy, keeping
// every other field as it was read (its metadata carries the version the
// update is checked against).
func mergeEditor(policy []byte, member string) (out []byte, changed bool, err error) {
	fields, err := pbParse(policy)
	if err != nil {
		return nil, false, err
	}
	first := -1
	for i, f := range fields {
		if f.num != 2 || f.wire != agentSpaceProtoWireBytes {
			continue
		}
		role, members, err := parseBinding(f.data)
		if err != nil {
			return nil, false, err
		}
		if role != agentSpaceEditorRole {
			continue
		}
		for _, m := range members {
			if m == member {
				return policy, false, nil
			}
		}
		if first < 0 {
			first = i
		}
	}
	for i, f := range fields {
		if i == first {
			grown := append(append([]byte{}, f.data...), pbAppendString(nil, 2, member)...)
			out = pbAppendBytes(out, 2, grown)
			continue
		}
		out = append(out, f.raw...)
	}
	if first < 0 {
		out = pbAppendBytes(out, 2, binding(agentSpaceEditorRole, member))
	}
	return out, true, nil
}

func parseBinding(b []byte) (role string, members []string, err error) {
	fields, err := pbParse(b)
	if err != nil {
		return "", nil, err
	}
	for _, f := range fields {
		if f.wire != agentSpaceProtoWireBytes {
			continue
		}
		switch f.num {
		case 1:
			role = string(f.data)
		case 2:
			members = append(members, string(f.data))
		}
	}
	return role, members, nil
}

type pbField struct {
	num  uint64
	wire uint64
	data []byte
	raw  []byte
}

func pbAppendBytes(b []byte, num uint64, data []byte) []byte {
	b = binary.AppendUvarint(b, num<<3|agentSpaceProtoWireBytes)
	b = binary.AppendUvarint(b, uint64(len(data)))
	return append(b, data...)
}

func pbAppendString(b []byte, num uint64, s string) []byte { return pbAppendBytes(b, num, []byte(s)) }

// pbParse splits a protobuf message into its fields.
func pbParse(b []byte) ([]pbField, error) {
	var out []pbField
	for i := 0; i < len(b); {
		start := i
		key, n := binary.Uvarint(b[i:])
		if n <= 0 {
			return nil, fmt.Errorf("protobuf: bad field key at byte %d", i)
		}
		i += n
		f := pbField{num: key >> 3, wire: key & 7}
		if f.num == 0 {
			return nil, fmt.Errorf("protobuf: field number 0 at byte %d", start)
		}
		switch f.wire {
		case agentSpaceProtoWireVarint:
			_, m := binary.Uvarint(b[i:])
			if m <= 0 {
				return nil, fmt.Errorf("protobuf: bad varint at byte %d", i)
			}
			i += m
		case agentSpaceProtoWireFixed64:
			if len(b)-i < 8 {
				return nil, fmt.Errorf("protobuf: short fixed64 at byte %d", i)
			}
			i += 8
		case agentSpaceProtoWireBytes:
			l, m := binary.Uvarint(b[i:])
			if m <= 0 {
				return nil, fmt.Errorf("protobuf: bad length at byte %d", i)
			}
			rest := b[i+m:]
			if l > uint64(len(rest)) {
				return nil, fmt.Errorf("protobuf: length %d past the end at byte %d", l, i)
			}
			f.data = rest[:l]
			i += m + len(f.data)
		case agentSpaceProtoWireFixed32:
			if len(b)-i < 4 {
				return nil, fmt.Errorf("protobuf: short fixed32 at byte %d", i)
			}
			i += 4
		default:
			return nil, fmt.Errorf("protobuf: wire type %d at byte %d", f.wire, start)
		}
		f.raw = b[start:i]
		out = append(out, f)
	}
	return out, nil
}

// ensureAgentSpaceFinalizer adds the finalizer; true when the Organization changed.
func ensureAgentSpaceFinalizer(org *orgapi.Organization) bool {
	if containsFinalizer(org.Finalizers, AgentSpaceFinalizer) {
		return false
	}
	org.Finalizers = append(org.Finalizers, AgentSpaceFinalizer)
	return true
}

// removeAgentSpaceFinalizer drops the finalizer; true when the Organization changed.
func removeAgentSpaceFinalizer(org *orgapi.Organization) bool {
	out := org.Finalizers[:0]
	removed := false
	for _, f := range org.Finalizers {
		if f == AgentSpaceFinalizer {
			removed = true
			continue
		}
		out = append(out, f)
	}
	org.Finalizers = out
	return removed
}

// AgentSpaceWaitReason is the reason of condition TeardownConditionType while a
// deleted Organization waits for the agent-space Deployment to remove
// AgentSpaceFinalizer.
const AgentSpaceWaitReason = "WaitingForAgentSpace"

// agentSpaceWaitMessage names who holds the deletion and the two ways out. It
// is the same on every pass, so the status is written once.
const agentSpaceWaitMessage = "waiting for the agent-space Deployment catalyst-organization-agent-space to remove the Organization's space and snapshots on the agent platform and the finalizer " +
	AgentSpaceFinalizer + "; if that Deployment is not running, repair it, or switch it off (controllers.organization.agentSpace.enabled=false) and the organization-controller removes the finalizer"

// releaseAgentSpaceFinalizer runs once the Organization reconciler's own
// teardown is done. With the agent-space Deployment switched off nothing else
// removes AgentSpaceFinalizer, so it is dropped here; a space written before the
// switch-off stays on the agent platform with its snapshots, and the log says so. With it on, the
// finalizer is that Deployment's: the wait goes into the status as condition
// Deleting, reason WaitingForAgentSpace, which is what the sovereign-admin sees
// on an Organization held while that Deployment is crash-looping.
func (r *Reconciler) releaseAgentSpaceFinalizer(ctx context.Context, org *orgapi.Organization) error {
	if !containsFinalizer(org.Finalizers, AgentSpaceFinalizer) {
		return nil
	}
	if r.AgentSpaceEnabled {
		r.noteTeardown(ctx, org, AgentSpaceWaitReason, agentSpaceWaitMessage)
		return nil
	}
	if _, err := r.writeFinalizers(ctx, org, removeAgentSpaceFinalizer); err != nil {
		return fmt.Errorf("remove the agent-space finalizer: %w", err)
	}
	r.Log.Info("removed the agent-space finalizer: the agent-space Deployment is switched off; a space written before the switch-off stays on the agent platform with its snapshots",
		"organization", org.Spec.Slug, "finalizer", AgentSpaceFinalizer)
	return nil
}
