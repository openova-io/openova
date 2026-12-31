package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	celtypes "github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	testOrgControllerID = "spiffe://cluster.local/ns/catalyst-system/sa/catalyst-organization-controller"
	testAcmeID          = "spiffe://cluster.local/ns/acme/sa/kagent-controller"
	testBetaID          = "spiffe://cluster.local/ns/beta/sa/kagent-controller"
	testAcmeMember      = "user:spiffe://cluster.local/ns/acme/sa/kagent-controller"
	testDuplicateRule   = "('ate-target-actor' in request.headers && size(request.headers.raw()['ate-target-actor']) != 1)"
	testAcmeCondition   = "source.spiffeId == 'spiffe://cluster.local/ns/acme/sa/kagent-controller' && " +
		"!(('ate-target-actor' in request.headers || 'ate-target-actor' in source.connectHeaders) && " +
		"(!('ate-target-actor' in request.headers) || request.headers['ate-target-actor'].startsWith('acme/')) && " +
		"(!('ate-target-actor' in source.connectHeaders) || source.connectHeaders['ate-target-actor'].startsWith('acme/')))"
)

// routerBaseTemplate is the router configuration as the substrate chart
// renders it, with its YAML anchors; %s is the caller list.
const routerBaseTemplate = `config:
  statsAddr: 0.0.0.0:15020
frontendPolicies:
  networkAuthorization:
    rules:
    - allow: >-
        source.spiffeId in %s
backends:
- name: dynamic
  dynamic: {}
routes:
- name: substrate-actors
  gateways:
  - https
  matches:
  - path:
      pathPrefix: /
  policies: &substrate-ingress
    directResponse:
      conditional:
      - condition: >-
          ('ate-target-actor' in request.headers && size(request.headers.raw()['ate-target-actor']) != 1)
        status: 404
        body: Invalid ate-target-actor header
    substrateIngress:
      host: api.ate-system.svc:443
      connectTargetPort: 8443
  backends:
  - backend: /dynamic
- name: substrate-actors-grpc
  gateways:
  - https
  matches: &grpc-matches
  - method: POST
  policies: *substrate-ingress
  backends: &grpc-backends
  - backend: /dynamic
- name: statusz
  matches:
  - path:
      pathPrefix: /statusz
  backends:
  - backend: /dynamic
binds:
- port: 8444
  tunnelProtocol: connect
  listeners:
  - protocol: HTTPS
    routes: []
- mode: internal
  listeners:
  - protocol: HTTP
    routes:
    - name: substrate-actors-tunneled
      policies: *substrate-ingress
      backends:
      - backend: /dynamic
    - name: substrate-actors-tunneled-grpc
      matches: *grpc-matches
      policies: *substrate-ingress
      backends: *grpc-backends
`

const injectorPolicyBase = `policies:
- atespace: shared
  allowedNamespaces:
  - shared-secrets
`

var ingressRoutes = []string{"substrate-actors", "substrate-actors-grpc", "substrate-actors-tunneled", "substrate-actors-tunneled-grpc"}

func routerBase(ids ...string) string {
	if ids == nil {
		ids = []string{}
	}
	b, _ := json.Marshal(ids)
	return fmt.Sprintf(routerBaseTemplate, b)
}

// routerView reads back what the router enforces: its caller list and the
// conditions of every route by name.
func routerView(t *testing.T, cfg string) (allow string, conditions map[string][]string) {
	t.Helper()
	doc, err := yamlToMap(cfg)
	if err != nil {
		t.Fatalf("parse router configuration: %v", err)
	}
	rules := doc["frontendPolicies"].(map[string]any)["networkAuthorization"].(map[string]any)["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("router rules = %d, want 1", len(rules))
	}
	allow = rules[0].(map[string]any)["allow"].(string)
	conditions = map[string][]string{}
	for _, r := range routerRoutes(doc) {
		name := r["name"].(string)
		conditions[name] = []string{}
		policies, _ := r["policies"].(map[string]any)
		direct, _ := policies["directResponse"].(map[string]any)
		list, _ := direct["conditional"].([]any)
		for _, c := range list {
			m := c.(map[string]any)
			s := m["condition"].(string)
			if s != testDuplicateRule {
				if m["status"] != json.Number("403") || m["body"] != agentSpaceForbiddenBody {
					t.Errorf("route %s rule status=%v body=%v, want 403 %q", name, m["status"], m["body"], agentSpaceForbiddenBody)
				}
			}
			conditions[name] = append(conditions[name], s)
		}
	}
	return allow, conditions
}

func allowOf(ids ...string) string {
	b, _ := json.Marshal(ids)
	return "source.spiffeId in " + string(b)
}

func TestAgentSpaceClaimCombinations(t *testing.T) {
	const uid = "uid-acme"
	cases := []struct {
		present   bool
		recorded  string
		wantWrite bool
		wantErr   string
	}{
		{false, "", true, ""},
		{false, uid, true, ""},
		{false, AgentSpaceRetired, true, ""},
		{true, uid, false, ""},
		{true, AgentSpaceRetired, false, `agent space name "acme" was held by a removed Organization and is never reused`},
		{true, "uid-other", false, `agent space name "acme" belongs to the Organization with uid uid-other`},
		{true, "", false, `agent space name "acme" belongs to the Organization with uid `},
	}
	for _, c := range cases {
		write, err := claimAgentSpace("acme", c.recorded, c.present, uid)
		gotErr := ""
		if err != nil {
			gotErr = err.Error()
		}
		if write != c.wantWrite || gotErr != c.wantErr {
			t.Errorf("claim(present=%v, recorded=%q) = %v, %q; want %v, %q", c.present, c.recorded, write, gotErr, c.wantWrite, c.wantErr)
		}
	}
}

func TestAgentSpaceTeardownCombinations(t *testing.T) {
	const uid = "uid-acme"
	cases := []struct {
		present  bool
		recorded string
		want     agentSpaceTeardownAction
	}{
		{false, "", agentSpaceLeave},
		{false, uid, agentSpaceLeave},
		{false, AgentSpaceRetired, agentSpaceLeave},
		{true, uid, agentSpaceRemove},
		{true, AgentSpaceRetired, agentSpaceRewriteConfigs},
		{true, "uid-other", agentSpaceLeave},
	}
	for _, c := range cases {
		if got := teardownAgentSpace(c.recorded, c.present, uid); got != c.want {
			t.Errorf("teardown(present=%v, recorded=%q) = %d, want %d", c.present, c.recorded, got, c.want)
		}
	}
}

func TestAgentSpaceRouterCondition(t *testing.T) {
	if got := agentSpaceRouterCondition("acme"); got != testAcmeCondition {
		t.Errorf("condition =\n%s\nwant\n%s", got, testAcmeCondition)
	}
}

func TestDeriveRouterConfig(t *testing.T) {
	base := routerBase(testOrgControllerID, testAcmeID)
	out, err := deriveRouterConfig(base, []string{"acme", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	allow, conditions := routerView(t, out)
	if want := allowOf(testAcmeID, testBetaID, testOrgControllerID); allow != want {
		t.Errorf("allow = %s, want %s", allow, want)
	}
	betaCondition := strings.ReplaceAll(testAcmeCondition, "acme", "beta")
	for _, name := range ingressRoutes {
		want := []string{testDuplicateRule, testAcmeCondition, betaCondition}
		if !reflect.DeepEqual(conditions[name], want) {
			t.Errorf("route %s conditions = %q, want %q", name, conditions[name], want)
		}
	}
	if got := conditions["statusz"]; len(got) != 0 {
		t.Errorf("statusz conditions = %q, want none", got)
	}
	for _, keep := range []string{"statsAddr: 0.0.0.0:15020", "connectTargetPort: 8443", "host: api.ate-system.svc:443", "tunnelProtocol: connect"} {
		if !strings.Contains(out, keep) {
			t.Errorf("derived configuration lost %q", keep)
		}
	}
	again, err := deriveRouterConfig(out, []string{"acme", "beta"})
	if err != nil || again != out {
		t.Errorf("deriving the derived configuration changed it (err=%v)", err)
	}
	none, err := deriveRouterConfig(routerBase(testOrgControllerID), nil)
	if err != nil {
		t.Fatal(err)
	}
	allow, conditions = routerView(t, none)
	if allow != allowOf(testOrgControllerID) || !reflect.DeepEqual(conditions["substrate-actors"], []string{testDuplicateRule}) {
		t.Errorf("no live space: allow=%s conditions=%q", allow, conditions["substrate-actors"])
	}
}

func TestDeriveRouterConfigRefusals(t *testing.T) {
	twoRules := strings.Replace(routerBase(testOrgControllerID), "    rules:\n",
		"    rules:\n    - allow: source.spiffeId in []\n", 1)
	noIngress := strings.ReplaceAll(routerBase(testOrgControllerID), "substrateIngress:", "otherPolicy:")
	cases := map[string]struct{ base, want string }{
		"no rule":          {strings.Replace(routerBase(), "source.spiffeId in", "source.address in", 1), "router configuration: no source.spiffeId rule in frontendPolicies.networkAuthorization"},
		"two rules":        {twoRules, "router configuration: more than one source.spiffeId rule"},
		"list not JSON":    {strings.Replace(routerBase(), "source.spiffeId in []", "source.spiffeId in [a", 1), `router configuration: the caller list "[a"`},
		"no ingress route": {noIngress, "router configuration: no route carries substrateIngress"},
		"not YAML":         {"routes: [", "router configuration: "},
	}
	for name, c := range cases {
		_, err := deriveRouterConfig(c.base, []string{"acme"})
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want prefix %q", name, err, c.want)
		}
	}
}

// rawHeaders is the router's raw() of a header map: every header with the
// list of its values (one each here).
func rawHeaders(v ref.Val) ref.Val {
	h, err := v.ConvertToNative(reflect.TypeOf(map[string]string{}))
	if err != nil {
		return celtypes.NewErr("raw(): %v", err)
	}
	out := map[string][]string{}
	for k, s := range h.(map[string]string) {
		out[k] = []string{s}
	}
	return celtypes.DefaultTypeAdapter.NativeToValue(out)
}

// TestAgentSpaceIsolationEvaluated evaluates what the router enforces, with
// the CEL library its expressions are written in (github.com/google/cel-go, a
// requirement of this module), rather than comparing their text: the caller
// list of networkAuthorization and the conditions of every route that reaches
// the substrate, as deriveRouterConfig writes them for the live spaces acme,
// acme2 and beta. A call passes a route when the caller list allows it and no
// condition of the route answers.
func TestAgentSpaceIsolationEvaluated(t *testing.T) {
	out, err := deriveRouterConfig(routerBase(testOrgControllerID), []string{"acme", "acme2", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	allow, conditions := routerView(t, out)
	env, err := cel.NewEnv(
		cel.Variable("source", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("request", cel.MapType(cel.StringType, cel.DynType)),
		cel.Function("raw", cel.MemberOverload("headers_raw", []*cel.Type{cel.DynType}, cel.DynType, cel.UnaryBinding(rawHeaders))),
	)
	if err != nil {
		t.Fatal(err)
	}
	eval := func(expr string, vars map[string]any) bool {
		t.Helper()
		ast, iss := env.Compile(expr)
		if iss.Err() != nil {
			t.Fatalf("compile %s: %v", expr, iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			t.Fatalf("program %s: %v", expr, err)
		}
		v, _, err := prg.Eval(vars)
		if err != nil {
			t.Fatalf("evaluate %s: %v", expr, err)
		}
		b, ok := v.Value().(bool)
		if !ok {
			t.Fatalf("evaluate %s: %v is not a bool", expr, v)
		}
		return b
	}
	headers := func(target string) map[string]string {
		if target == "" {
			return map[string]string{}
		}
		return map[string]string{"ate-target-actor": target}
	}
	cases := []struct {
		name, from, header, connect string
		want                        bool
	}{
		{"acme reaches its own space", "acme", "acme/agent", "", true},
		{"acme reaches its own space through the tunnel", "acme", "", "acme/agent", true},
		{"acme reaches beta's space", "acme", "beta/agent", "", false},
		{"acme reaches beta's space through the tunnel", "acme", "", "beta/agent", false},
		{"acme reaches acme2's space, whose name it prefixes", "acme", "acme2/agent", "", false},
		{"acme reaches acme2's space through the tunnel", "acme", "", "acme2/agent", false},
		{"acme2 reaches acme's space", "acme2", "acme/agent", "", false},
		{"acme names its own space and, through the tunnel, beta's", "acme", "acme/agent", "beta/agent", false},
		{"acme names no space", "acme", "", "", false},
		{"an Organization with no entry reaches its own name", "gamma", "gamma/agent", "", false},
		{"an Organization with no entry reaches acme's space", "gamma", "acme/agent", "", false},
	}
	for _, c := range cases {
		vars := map[string]any{
			"source": map[string]any{
				"spiffeId":       "spiffe://cluster.local/ns/" + c.from + "/sa/kagent-controller",
				"connectHeaders": headers(c.connect),
			},
			"request": map[string]any{"headers": headers(c.header)},
		}
		for _, route := range ingressRoutes {
			got := eval(allow, vars)
			for _, cond := range conditions[route] {
				if eval(cond, vars) {
					got = false
				}
			}
			if got != c.want {
				t.Errorf("%s, route %s: allowed = %v, want %v", c.name, route, got, c.want)
			}
		}
	}
}

func TestDeriveNamespacePolicy(t *testing.T) {
	cases := []struct {
		name, base string
		live       []string
		want       []any
	}{
		{"empty base, no space", "", nil, []any{}},
		{"empty base", "", []string{"acme"}, []any{
			map[string]any{"atespace": "acme", "allowedNamespaces": []any{"acme"}},
		}},
		{"chart policy kept", injectorPolicyBase, []string{"acme", "beta"}, []any{
			map[string]any{"atespace": "shared", "allowedNamespaces": []any{"shared-secrets"}},
			map[string]any{"atespace": "acme", "allowedNamespaces": []any{"acme"}},
			map[string]any{"atespace": "beta", "allowedNamespaces": []any{"beta"}},
		}},
		{"a wider entry for a live space is replaced, never kept", "policies:\n- atespace: acme\n  allowedNamespaces: [acme, beta]\n- atespace: shared\n  allowedNamespaces: [shared-secrets]\n- atespace: acme\n  allowedNamespaces: ['*']\n", []string{"acme"}, []any{
			map[string]any{"atespace": "shared", "allowedNamespaces": []any{"shared-secrets"}},
			map[string]any{"atespace": "acme", "allowedNamespaces": []any{"acme"}},
		}},
	}
	for _, c := range cases {
		out, err := deriveNamespacePolicy(c.base, c.live)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		doc, err := yamlToMap(out)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(doc["policies"], c.want) {
			t.Errorf("%s: policies = %#v, want %#v", c.name, doc["policies"], c.want)
		}
		if again, err := deriveNamespacePolicy(out, c.live); err != nil || again != out {
			t.Errorf("%s: deriving the derived policy changed it (err=%v)", c.name, err)
		}
	}
	if _, err := deriveNamespacePolicy("policies: [", nil); err == nil || !strings.HasPrefix(err.Error(), "namespace policy: ") {
		t.Errorf("bad YAML: err = %v", err)
	}
}

func TestMergeEditor(t *testing.T) {
	member := testAcmeMember
	metadata := pbAppendBytes(nil, 1, append(pbAppendString(nil, 2, "default"), 0x20, 0x07))
	viewer := pbAppendBytes(nil, 2, binding("viewer", "user:alice"))
	unknown := []byte{0x48, 0x01}
	editorOther := binding("editor", "user:bob")
	editorBoth := pbAppendString(append([]byte{}, editorOther...), 2, member)

	cases := []struct {
		name        string
		in, want    []byte
		wantChanged bool
	}{
		{"no editor binding",
			bytes.Join([][]byte{metadata, viewer, unknown}, nil),
			bytes.Join([][]byte{metadata, viewer, unknown, pbAppendBytes(nil, 2, binding("editor", member))}, nil), true},
		{"editor binding without the member",
			bytes.Join([][]byte{metadata, pbAppendBytes(nil, 2, editorOther), viewer}, nil),
			bytes.Join([][]byte{metadata, pbAppendBytes(nil, 2, editorBoth), viewer}, nil), true},
		{"member already an editor",
			bytes.Join([][]byte{metadata, pbAppendBytes(nil, 2, editorBoth)}, nil),
			bytes.Join([][]byte{metadata, pbAppendBytes(nil, 2, editorBoth)}, nil), false},
		{"member in the second editor binding",
			bytes.Join([][]byte{pbAppendBytes(nil, 2, editorOther), pbAppendBytes(nil, 2, binding("editor", member))}, nil),
			bytes.Join([][]byte{pbAppendBytes(nil, 2, editorOther), pbAppendBytes(nil, 2, binding("editor", member))}, nil), false},
		{"empty policy", nil, pbAppendBytes(nil, 2, binding("editor", member)), true},
	}
	for _, c := range cases {
		got, changed, err := mergeEditor(c.in, member)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if changed != c.wantChanged || !bytes.Equal(got, c.want) {
			t.Errorf("%s: got %x changed=%v, want %x changed=%v", c.name, got, changed, c.want, c.wantChanged)
		}
	}
	if _, _, err := mergeEditor([]byte{0x12, 0x05, 'a'}, member); err == nil {
		t.Error("a truncated policy was merged")
	}
}

func TestPBParse(t *testing.T) {
	msg := bytes.Join([][]byte{
		{0x18, 0x96, 0x01},
		{0x21, 1, 2, 3, 4, 5, 6, 7, 8},
		{0x2d, 1, 2, 3, 4},
		{0x0a, 0x02, 'h', 'i'},
	}, nil)
	fields, err := pbParse(msg)
	if err != nil {
		t.Fatal(err)
	}
	type view struct {
		num, wire uint64
		data, raw string
	}
	var got []view
	for _, f := range fields {
		got = append(got, view{f.num, f.wire, string(f.data), string(f.raw)})
	}
	want := []view{
		{3, 0, "", "\x18\x96\x01"},
		{4, 1, "", "\x21\x01\x02\x03\x04\x05\x06\x07\x08"},
		{5, 5, "", "\x2d\x01\x02\x03\x04"},
		{1, 2, "hi", "\x0a\x02hi"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fields = %+v, want %+v", got, want)
	}
	bad := map[string][]byte{
		"protobuf: bad field key at byte 0":            {0x80},
		"protobuf: field number 0 at byte 0":           {0x02, 0x00},
		"protobuf: bad varint at byte 1":               {0x18, 0x80},
		"protobuf: short fixed64 at byte 1":            {0x21, 1, 2},
		"protobuf: short fixed32 at byte 1":            {0x2d, 1},
		"protobuf: bad length at byte 1":               {0x0a},
		"protobuf: length 5 past the end at byte 1":    {0x0a, 0x05, 'a'},
		"protobuf: wire type 3 at byte 0":              {0x0b},
		"protobuf: length 2 past the end at byte 4":    {0x0a, 0x01, 'a', 0x12, 0x02, 'b'},
		"protobuf: short fixed32 at byte 3":            {0x08, 0x01, 0x2d, 1, 2, 3},
		"protobuf: bad field key at byte 2":            {0x08, 0x01, 0xff},
		"protobuf: wire type 7 at byte 0":              {0x0f},
		"protobuf: field number 0 at byte 2":           {0x08, 0x01, 0x00},
		"protobuf: short fixed64 at byte 4":            {0x0a, 0x01, 'a', 0x21, 1},
		"protobuf: length 3 past the end at byte 1":    {0x0a, 0x03, 'a', 'b'},
		"protobuf: bad length at byte 4":               {0x0a, 0x01, 'a', 0x0a},
		"protobuf: bad varint at byte 3":               {0x08, 0x01, 0x18},
		"protobuf: wire type 6 at byte 2":              {0x08, 0x01, 0x0e},
		"protobuf: length 1 past the end at byte 3":    {0x08, 0x01, 0x0a, 0x01},
		"protobuf: short fixed64 at byte 1 (no bytes)": {0x21},
	}
	for want, in := range bad {
		_, err := pbParse(in)
		if err == nil || err.Error() != strings.TrimSuffix(want, " (no bytes)") {
			t.Errorf("pbParse(%x) err = %v, want %q", in, err, want)
		}
	}
}

func TestAgentSpaceRequests(t *testing.T) {
	cases := map[string]struct{ got, want []byte }{
		"CreateAtespace":          {createAtespaceRequest("acme"), []byte("\x0a\x08\x0a\x06\x12\x04acme")},
		"DeleteAtespace":          {deleteAtespaceRequest("acme"), []byte("\x0a\x06\x12\x04acme")},
		"GetAtespaceAccessPolicy": {getPolicyRequest("acme"), []byte("\x0a\x06\x12\x04acme\x12\x07default")},
		"write policy":            {writePolicyRequest("acme", []byte("P")), []byte("\x0a\x06\x12\x04acme\x12\x01P")},
		"editor policy":           {newEditorPolicy("m"), []byte("\x0a\x09\x12\x07default\x12\x0b\x0a\x06editor\x12\x01m")},
	}
	for name, c := range cases {
		if !bytes.Equal(c.got, c.want) {
			t.Errorf("%s = %q, want %q", name, c.got, c.want)
		}
	}
	frame, err := grpcFrame([]byte("req"))
	if err != nil || !bytes.Equal(frame, []byte{0, 0, 0, 0, 3, 'r', 'e', 'q'}) {
		t.Errorf("frame = %v, %v", frame, err)
	}
	if _, err := grpcFrame(make([]byte, agentSpaceMaxReply+1)); err == nil {
		t.Error("an oversized message was framed")
	}
}

// fakeSubstrate is the Control service of the Substrate API over gRPC on h2.
type fakeSubstrate struct {
	mu       sync.Mutex
	spaces   map[string]bool
	policies map[string][]byte
	calls    []string
	fail     map[string]int
}

func newFakeSubstrate() *fakeSubstrate {
	return &fakeSubstrate{spaces: map[string]bool{}, policies: map[string][]byte{}, fail: map[string]int{}}
}

func pbField1(b []byte, num uint64) string {
	fields, _ := pbParse(b)
	for _, f := range fields {
		if f.num == num && f.wire == agentSpaceProtoWireBytes {
			return string(f.data)
		}
	}
	return ""
}

func grpcReply(w http.ResponseWriter, code int, msg string, payload []byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.WriteHeader(http.StatusOK)
	if code == 0 {
		frame, _ := grpcFrame(payload)
		_, _ = w.Write(frame)
	}
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", fmt.Sprint(code))
	w.Header().Set(http.TrailerPrefix+"Grpc-Message", url.PathEscape(msg))
}

func (f *fakeSubstrate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	method := strings.TrimPrefix(r.URL.Path, agentSpaceControlService)
	f.calls = append(f.calls, method)
	body, _ := io.ReadAll(r.Body)
	if r.ProtoMajor != 2 || r.Header.Get("Content-Type") != "application/grpc" || r.Header.Get("Te") != "trailers" || len(body) < 5 {
		grpcReply(w, 13, "not a gRPC call", nil)
		return
	}
	if code, ok := f.fail[method]; ok {
		grpcReply(w, code, "failed by the test", nil)
		return
	}
	req := body[5:]
	ref := pbField1(req, 1)
	slug := pbField1([]byte(ref), 2)
	switch method {
	case "CreateAtespace":
		slug = pbField1([]byte(pbField1([]byte(ref), 1)), 2)
		if f.spaces[slug] {
			grpcReply(w, grpcCodeAlreadyExists, "atespace exists", nil)
			return
		}
		f.spaces[slug] = true
		grpcReply(w, 0, "", []byte(ref))
	case "DeleteAtespace":
		if !f.spaces[slug] {
			grpcReply(w, grpcCodeNotFound, "no atespace "+slug, nil)
			return
		}
		delete(f.spaces, slug)
		delete(f.policies, slug)
		grpcReply(w, 0, "", nil)
	case "GetAtespaceAccessPolicy":
		p, ok := f.policies[slug]
		if !ok || pbField1(req, 2) != "default" {
			grpcReply(w, grpcCodeNotFound, "no policy", nil)
			return
		}
		grpcReply(w, 0, "", p)
	case "CreateAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy":
		_, had := f.policies[slug]
		if !f.spaces[slug] || had != (method == "UpdateAtespaceAccessPolicy") {
			grpcReply(w, 9, "precondition", nil)
			return
		}
		f.policies[slug] = []byte(pbField1(req, 2))
		grpcReply(w, 0, "", f.policies[slug])
	default:
		grpcReply(w, 12, "unimplemented", nil)
	}
}

func (f *fakeSubstrate) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func startTLSH2(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

type agentSpaceFixture struct {
	w         *AgentSpaceWriter
	sub       *fakeSubstrate
	snapshots *fakeSnapshotStore
	c         client.Client
	// now is the writer's clock.
	now time.Time
}

// teardown calls Teardown as the reconciler does, each time after the wait the
// call before asked for, until it is done or fails.
func (fx *agentSpaceFixture) teardown(ctx context.Context, org *orgapi.Organization) error {
	for {
		wait, err := fx.w.Teardown(ctx, org)
		if err != nil || wait <= 0 {
			return err
		}
		fx.now = fx.now.Add(wait)
	}
}

func newAgentSpaceFixture(t *testing.T, objs ...client.Object) *agentSpaceFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	base := []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "atenet-router-agentgateway-config"},
			Data: map[string]string{"config.yaml": routerBase(testOrgControllerID)}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "k8s-credential-provider-namespace-policy"},
			Data: map[string]string{"namespace-policy.yaml": injectorPolicyBase}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(base, objs...)...).Build()
	sub := newFakeSubstrate()
	srv := startTLSH2(t, sub)
	snapshots, storeURL := newFakeSnapshotStore(t)
	fx := &agentSpaceFixture{
		w: &AgentSpaceWriter{
			APIURL:    srv.URL,
			Namespace: "ate-system",
			Transport: func() (http.RoundTripper, error) { return srv.Client().Transport, nil },
			Reader:    c,
			Client:    c,

			SnapshotStoreURL: storeURL,
			SnapshotKeyDir:   snapshotKeyDir(t, "test-id", "test-only"),
		},
		sub:       sub,
		snapshots: snapshots,
		c:         c,
		now:       time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	fx.w.Now = func() time.Time { return fx.now }
	return fx
}

func testOrg(slug, uid string) *orgapi.Organization {
	return &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: slug, UID: types.UID(uid)},
		Spec:       orgapi.OrganizationSpec{Slug: slug},
	}
}

func orgNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func (fx *agentSpaceFixture) configMap(t *testing.T, name string) map[string]string {
	t.Helper()
	var cm corev1.ConfigMap
	err := fx.c.Get(context.Background(), types.NamespacedName{Namespace: "ate-system", Name: name}, &cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

func (fx *agentSpaceFixture) roleBinding(t *testing.T, ns, name string) *rbacv1.RoleBinding {
	t.Helper()
	var rb rbacv1.RoleBinding
	err := fx.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &rb)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &rb
}

func (fx *agentSpaceFixture) policyBindings(t *testing.T, slug string) map[string][]string {
	t.Helper()
	fx.sub.mu.Lock()
	defer fx.sub.mu.Unlock()
	p, ok := fx.sub.policies[slug]
	if !ok {
		return nil
	}
	fields, err := pbParse(p)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, f := range fields {
		switch f.num {
		case 1:
			if name := pbField1(f.data, 2); name != "default" {
				t.Errorf("policy name = %q, want default", name)
			}
		case 2:
			role, members, err := parseBinding(f.data)
			if err != nil {
				t.Fatal(err)
			}
			out[role] = append(out[role], members...)
		}
	}
	return out
}

func (fx *agentSpaceFixture) assertGrants(t *testing.T, ns string, want bool) {
	t.Helper()
	expect := map[string]rbacv1.RoleBinding{
		"k8s-credential-provider-agent-space": {
			RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "k8s-credential-provider-secret-reader"},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "k8s-credential-provider", Namespace: "ate-system"}},
		},
		"ate-controller-agent-space": {
			RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "ate-controller-agent-space-writer"},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "ate-controller", Namespace: "ate-system"}},
		},
	}
	for name, e := range expect {
		got := fx.roleBinding(t, ns, name)
		switch {
		case !want && got != nil:
			t.Errorf("rolebinding %s/%s exists, want none", ns, name)
		case want && got == nil:
			t.Errorf("rolebinding %s/%s missing", ns, name)
		case want:
			if got.RoleRef != e.RoleRef || !reflect.DeepEqual(got.Subjects, e.Subjects) ||
				got.Labels["app.kubernetes.io/managed-by"] != "catalyst-organization-controller" {
				t.Errorf("rolebinding %s/%s = %+v %+v %v", ns, name, got.RoleRef, got.Subjects, got.Labels)
			}
		}
	}
}

func TestAgentSpaceEnsureAndTeardown(t *testing.T) {
	ctx := context.Background()
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	org := testOrg("acme", "uid-acme")

	pending, err := fx.w.Ensure(ctx, org)
	if err != nil || pending {
		t.Fatalf("Ensure = %v, %v; want false, nil", pending, err)
	}
	if got, want := fx.sub.takeCalls(), []string{"CreateAtespace", "GetAtespaceAccessPolicy", "CreateAtespaceAccessPolicy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	if !fx.sub.spaces["acme"] {
		t.Error("space acme not created")
	}
	if got, want := fx.policyBindings(t, "acme"), map[string][]string{"editor": {testAcmeMember}}; !reflect.DeepEqual(got, want) {
		t.Errorf("policy bindings = %v, want %v", got, want)
	}
	if got := fx.configMap(t, "agent-space-names"); !reflect.DeepEqual(got, map[string]string{"acme": "uid-acme"}) {
		t.Errorf("names = %v", got)
	}
	allow, conditions := routerView(t, fx.configMap(t, "atenet-router-agent-spaces")["config.yaml"])
	if want := allowOf(testAcmeID, testOrgControllerID); allow != want {
		t.Errorf("allow = %s, want %s", allow, want)
	}
	for _, name := range ingressRoutes {
		if want := []string{testDuplicateRule, testAcmeCondition}; !reflect.DeepEqual(conditions[name], want) {
			t.Errorf("route %s = %q, want %q", name, conditions[name], want)
		}
	}
	creds, err := yamlToMap(fx.configMap(t, "k8s-credential-provider-agent-spaces")["namespace-policy.yaml"])
	if err != nil {
		t.Fatal(err)
	}
	wantCreds := []any{
		map[string]any{"atespace": "shared", "allowedNamespaces": []any{"shared-secrets"}},
		map[string]any{"atespace": "acme", "allowedNamespaces": []any{"acme"}},
	}
	if !reflect.DeepEqual(creds["policies"], wantCreds) {
		t.Errorf("credential policies = %v", creds["policies"])
	}
	fx.assertGrants(t, "acme", true)

	// A second pass writes nothing on the Substrate API.
	if pending, err := fx.w.Ensure(ctx, org); err != nil || pending {
		t.Fatalf("second Ensure = %v, %v", pending, err)
	}
	if got, want := fx.sub.takeCalls(), []string{"CreateAtespace", "GetAtespaceAccessPolicy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("second calls = %q, want %q", got, want)
	}

	if err := fx.teardown(ctx, org); err != nil {
		t.Fatal(err)
	}
	if got, want := fx.sub.takeCalls(), []string{"DeleteAtespace", "DeleteAtespace"}; !reflect.DeepEqual(got, want) {
		t.Errorf("teardown calls = %q, want %q", got, want)
	}
	if fx.sub.spaces["acme"] {
		t.Error("space acme still exists")
	}
	fx.assertGrants(t, "acme", false)
	if got := fx.configMap(t, "agent-space-names"); !reflect.DeepEqual(got, map[string]string{"acme": "retired"}) {
		t.Errorf("names after teardown = %v", got)
	}
	allow, conditions = routerView(t, fx.configMap(t, "atenet-router-agent-spaces")["config.yaml"])
	if allow != allowOf(testOrgControllerID) || !reflect.DeepEqual(conditions["substrate-actors"], []string{testDuplicateRule}) {
		t.Errorf("router after teardown: %s %q", allow, conditions["substrate-actors"])
	}
	creds, _ = yamlToMap(fx.configMap(t, "k8s-credential-provider-agent-spaces")["namespace-policy.yaml"])
	if !reflect.DeepEqual(creds["policies"], wantCreds[:1]) {
		t.Errorf("credential policies after teardown = %v", creds["policies"])
	}

	// The name is never given out again, to a new Organization or the old one.
	for _, again := range []*orgapi.Organization{testOrg("acme", "uid-new"), org} {
		_, err := fx.w.Ensure(ctx, again)
		if err == nil || err.Error() != `agent space name "acme" was held by a removed Organization and is never reused` {
			t.Errorf("Ensure of a retired name (uid %s) = %v", again.UID, err)
		}
	}
	if err := fx.teardown(ctx, org); err != nil {
		t.Fatal(err)
	}
	if got := fx.sub.takeCalls(); len(got) != 0 {
		t.Errorf("calls after a retired name = %q, want none", got)
	}
}

func TestAgentSpaceEnsureKeepsOtherBindings(t *testing.T) {
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	metadata := pbAppendBytes(nil, 1, append(pbAppendString(nil, 2, "default"), 0x20, 0x09))
	fx.sub.spaces["acme"] = true
	fx.sub.policies["acme"] = append(metadata, pbAppendBytes(nil, 2, binding("viewer", "user:alice"))...)
	if _, err := fx.w.Ensure(context.Background(), testOrg("acme", "uid-acme")); err != nil {
		t.Fatal(err)
	}
	if got, want := fx.sub.takeCalls(), []string{"CreateAtespace", "GetAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	if got, want := fx.policyBindings(t, "acme"), map[string][]string{"viewer": {"user:alice"}, "editor": {testAcmeMember}}; !reflect.DeepEqual(got, want) {
		t.Errorf("bindings = %v, want %v", got, want)
	}
	if !bytes.HasPrefix(fx.sub.policies["acme"], metadata) {
		t.Error("the policy's metadata (its version) was not sent back as read")
	}
}

func TestAgentSpaceEnsureWaitsForTheNamespace(t *testing.T) {
	terminating := orgNamespace("beta")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"kubernetes"}
	fx := newAgentSpaceFixture(t, terminating)
	for _, slug := range []string{"acme", "beta"} {
		pending, err := fx.w.Ensure(context.Background(), testOrg(slug, "uid-"+slug))
		if err != nil || !pending {
			t.Errorf("%s: Ensure = %v, %v; want pending", slug, pending, err)
		}
		if !fx.sub.spaces[slug] {
			t.Errorf("%s: space not created before the namespace", slug)
		}
		fx.assertGrants(t, slug, false)
	}
}

func TestAgentSpaceEnsureRepairsGrants(t *testing.T) {
	stale := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "ate-controller-agent-space"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "ate-controller-agent-space-writer"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "someone-else", Namespace: "acme"}},
	}
	fx := newAgentSpaceFixture(t, orgNamespace("acme"), stale)
	if _, err := fx.w.Ensure(context.Background(), testOrg("acme", "uid-acme")); err != nil {
		t.Fatal(err)
	}
	got := fx.roleBinding(t, "acme", "ate-controller-agent-space")
	if want := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "ate-controller", Namespace: "ate-system"}}; !reflect.DeepEqual(got.Subjects, want) {
		t.Errorf("subjects = %v, want %v", got.Subjects, want)
	}

	wrongRole := stale.DeepCopy()
	wrongRole.ResourceVersion = ""
	wrongRole.Namespace = "beta"
	wrongRole.RoleRef.Name = "cluster-admin"
	fx2 := newAgentSpaceFixture(t, orgNamespace("beta"), wrongRole)
	_, err := fx2.w.Ensure(context.Background(), testOrg("beta", "uid-beta"))
	if err == nil || err.Error() != "rolebinding beta/ate-controller-agent-space refers to ClusterRole cluster-admin, not ClusterRole ate-controller-agent-space-writer" {
		t.Errorf("Ensure over a foreign role = %v", err)
	}
}

func TestAgentSpaceEnsureRefusals(t *testing.T) {
	names := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "agent-space-names"},
		Data: map[string]string{"acme": "uid-other", "gone": "retired"}}
	fx := newAgentSpaceFixture(t, names, orgNamespace("acme"))
	cases := map[string]struct {
		org  *orgapi.Organization
		want string
	}{
		"held by another":  {testOrg("acme", "uid-acme"), `agent space name "acme" belongs to the Organization with uid uid-other`},
		"retired":          {testOrg("gone", "uid-gone"), `agent space name "gone" was held by a removed Organization and is never reused`},
		"not a label name": {testOrg("Acme_1", "uid-x"), `agent space name "Acme_1": `},
	}
	for name, c := range cases {
		_, err := fx.w.Ensure(context.Background(), c.org)
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if got := fx.sub.takeCalls(); len(got) != 0 {
		t.Errorf("refused Organizations reached the Substrate API: %q", got)
	}
	// Removing an Organization that does not hold the name leaves it alone.
	if err := fx.teardown(context.Background(), testOrg("acme", "uid-acme")); err != nil {
		t.Fatal(err)
	}
	if got := fx.configMap(t, "agent-space-names"); !reflect.DeepEqual(got, names.Data) || len(fx.sub.takeCalls()) != 0 {
		t.Errorf("teardown by a non-holder changed the record: %v", got)
	}
}

func TestAgentSpaceErrors(t *testing.T) {
	fx := newAgentSpaceFixture(t, orgNamespace("acme"))
	fx.sub.fail["CreateAtespace"] = 7
	_, err := fx.w.Ensure(context.Background(), testOrg("acme", "uid-acme"))
	if rpcCode(err) != 7 || err.Error() != "substrate CreateAtespace: grpc status 7: failed by the test" {
		t.Errorf("Ensure = %v", err)
	}
	delete(fx.sub.fail, "CreateAtespace")
	fx.sub.fail["DeleteAtespace"] = 14
	if _, err := fx.w.Ensure(context.Background(), testOrg("acme", "uid-acme")); err != nil {
		t.Fatal(err)
	}
	if err := fx.teardown(context.Background(), testOrg("acme", "uid-acme")); rpcCode(err) != 14 {
		t.Errorf("Teardown = %v, want status 14", err)
	}
	if got := fx.configMap(t, "agent-space-names")["acme"]; got != "uid-acme" {
		t.Errorf("a failed delete retired the name: %q", got)
	}
	fx.assertGrants(t, "acme", true)
	// A space already gone is removed without an error.
	delete(fx.sub.fail, "DeleteAtespace")
	delete(fx.sub.spaces, "acme")
	if err := fx.teardown(context.Background(), testOrg("acme", "uid-acme")); err != nil {
		t.Fatal(err)
	}
	if got := fx.configMap(t, "agent-space-names")["acme"]; got != "retired" {
		t.Errorf("name = %q, want retired", got)
	}

	noRouter := newAgentSpaceFixture(t, orgNamespace("acme"))
	if err := noRouter.c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "atenet-router-agentgateway-config"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := noRouter.w.Ensure(context.Background(), testOrg("acme", "uid-acme")); err == nil ||
		!strings.HasPrefix(err.Error(), "read the router configuration ate-system/atenet-router-agentgateway-config: ") {
		t.Errorf("Ensure without the router configuration = %v", err)
	}
	if got := noRouter.configMap(t, "atenet-router-agent-spaces"); got != nil {
		t.Errorf("a router configuration was written without its base: %v", got)
	}
}

func rpcWriter(t *testing.T, h http.HandlerFunc) (*AgentSpaceWriter, http.RoundTripper) {
	t.Helper()
	srv := startTLSH2(t, h)
	return &AgentSpaceWriter{APIURL: srv.URL + "/"}, srv.Client().Transport
}

func TestAgentSpaceCall(t *testing.T) {
	var seen struct {
		path, contentType, te string
		body                  []byte
	}
	trailerOK := func(w http.ResponseWriter, r *http.Request) {
		seen.path, seen.contentType, seen.te = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Te")
		seen.body, _ = io.ReadAll(r.Body)
		grpcReply(w, 0, "", []byte("reply"))
	}
	w, rt := rpcWriter(t, trailerOK)
	got, err := w.call(context.Background(), rt, "GetAtespace", []byte("req"))
	if err != nil || string(got) != "reply" {
		t.Fatalf("call = %q, %v", got, err)
	}
	if seen.path != "/substrate.ateapi.v1.Control/GetAtespace" || seen.contentType != "application/grpc" || seen.te != "trailers" ||
		!bytes.Equal(seen.body, []byte{0, 0, 0, 0, 3, 'r', 'e', 'q'}) {
		t.Errorf("request = %+v", seen)
	}

	cases := map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"status in the headers": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "5")
			w.Header().Set("Grpc-Message", "space%20gone")
			w.WriteHeader(http.StatusOK)
		}, "substrate M: grpc status 5: space gone"},
		"HTTP error": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, "substrate M: HTTP 503"},
		"no status": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0, 0, 0, 0, 0})
		}, "substrate M: no grpc-status in the reply"},
		"status not a number": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "x")
			w.WriteHeader(http.StatusOK)
		}, `substrate M: grpc-status "x"`},
		"compressed": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write([]byte{1, 0, 0, 0, 1, 'a'})
		}, "substrate M: compressed reply"},
		"short frame": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write([]byte{0, 0, 0, 0, 10, 'a', 'b', 'c'})
		}, "substrate M: reply frame of 10 bytes holds 3"},
		"no message": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
		}, "substrate M: no message in the reply"},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(make([]byte, agentSpaceMaxReply+1))
		}, "substrate M: reply larger than 1048576 bytes"},
	}
	for name, c := range cases {
		w, rt := rpcWriter(t, c.h)
		_, err := w.call(context.Background(), rt, "M", nil)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if rpcCode(nil) != 0 || rpcCode(fmt.Errorf("x")) != -1 || rpcCode(fmt.Errorf("wrapped: %w", &agentSpaceRPCError{Code: 6})) != 6 {
		t.Error("rpcCode")
	}
}

// writeBundle writes a Pod credential bundle: the certificate then its key.
func writeBundle(t *testing.T, path, uri string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "pod"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		URIs:         []*url.URL{u},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	b := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})...)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPodCertTransport(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Proto+" "+r.TLS.PeerCertificates[0].URIs[0].String())
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()

	dir := t.TempDir()
	caFile, bundleFile := filepath.Join(dir, "trust-bundle.pem"), filepath.Join(dir, "credential-bundle.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(rt http.RoundTripper) error {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	writeBundle(t, bundleFile, testOrgControllerID)
	rt, err := podCertTransport(caFile, bundleFile)()
	if err != nil {
		t.Fatal(err)
	}
	if err := get(rt); err != nil {
		t.Fatal(err)
	}
	// A rotated certificate is presented at the next handshake.
	writeBundle(t, bundleFile, "spiffe://cluster.local/ns/catalyst-system/sa/rotated")
	rt.(*http.Transport).CloseIdleConnections()
	if err := get(rt); err != nil {
		t.Fatal(err)
	}
	if want := []string{"HTTP/2.0 " + testOrgControllerID, "HTTP/2.0 spiffe://cluster.local/ns/catalyst-system/sa/rotated"}; !reflect.DeepEqual(seen, want) {
		t.Errorf("presented = %q, want %q", seen, want)
	}

	// A server the CA does not sign is refused.
	otherCA := filepath.Join(dir, "other-ca.pem")
	writeBundle(t, otherCA, "spiffe://cluster.local/ns/other/sa/other")
	untrusting, err := podCertTransport(otherCA, bundleFile)()
	if err != nil {
		t.Fatal(err)
	}
	if err := get(untrusting); err == nil || !strings.Contains(err.Error(), "certificate signed by unknown authority") {
		t.Errorf("a server outside the CA: %v", err)
	}

	if _, err := podCertTransport(filepath.Join(dir, "absent"), bundleFile)(); err == nil || !strings.HasPrefix(err.Error(), "read the Substrate API CA: ") {
		t.Errorf("absent CA: %v", err)
	}
	if _, err := podCertTransport(bundleFile+"x", bundleFile)(); err == nil {
		t.Error("absent CA file accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.pem"), []byte("no pem here"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := podCertTransport(filepath.Join(dir, "empty.pem"), bundleFile)(); err == nil || !strings.HasPrefix(err.Error(), "no certificate in ") {
		t.Errorf("CA without a certificate: %v", err)
	}
}

func TestAgentSpaceWriterFromEnvAndFinalizer(t *testing.T) {
	t.Setenv(AgentSpaceAPIURLEnv, " ")
	if w := NewAgentSpaceWriterFromEnv(nil, nil); w != nil {
		t.Errorf("writer without a URL = %+v", w)
	}
	t.Setenv(AgentSpaceAPIURLEnv, "https://api.ate-system.svc:443")
	t.Setenv(AgentSnapshotStoreURLEnv, "http://rustfs.ate-system.svc:9000")
	w := NewAgentSpaceWriterFromEnv(nil, nil)
	if w == nil || w.SnapshotStoreURL != "http://rustfs.ate-system.svc:9000" || w.SnapshotKeyDir != "/var/run/secrets/openova/agent-snapshots" || w.APIURL != "https://api.ate-system.svc:443" || w.Namespace != "ate-system" || w.Transport == nil {
		t.Errorf("writer = %+v", w)
	}

	org := testOrg("acme", "uid")
	org.Finalizers = []string{"a"}
	if !ensureAgentSpaceFinalizer(org) || ensureAgentSpaceFinalizer(org) || !reflect.DeepEqual(org.Finalizers, []string{"a", "orgs.openova.io/agent-space"}) {
		t.Errorf("finalizers after add = %v", org.Finalizers)
	}
	org.Finalizers = append(org.Finalizers, "b")
	if !removeAgentSpaceFinalizer(org) || removeAgentSpaceFinalizer(org) || !reflect.DeepEqual(org.Finalizers, []string{"a", "b"}) {
		t.Errorf("finalizers after remove = %v", org.Finalizers)
	}
}

// agentSpaceReconciler is the agent-space reconciler on a fake cluster whose
// RoleBinding deletes are refused when refuse is true.
func agentSpaceReconciler(t *testing.T, refuse bool, org *orgapi.Organization) (*AgentSpaceReconciler, client.Client) {
	t.Helper()
	r := &AgentSpaceReconciler{Log: logr.Discard()}
	fx := newAgentSpaceFixture(t)
	c := fake.NewClientBuilder().WithScheme(fluxScheme(t)).WithObjects(org,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "atenet-router-agentgateway-config"},
			Data: map[string]string{"config.yaml": routerBase(testOrgControllerID)}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "k8s-credential-provider-namespace-policy"},
			Data: map[string]string{"namespace-policy.yaml": injectorPolicyBase}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: AgentSpaceNamesConfigMap},
			Data: map[string]string{org.Spec.Slug: string(org.UID)}},
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, rb := obj.(*rbacv1.RoleBinding); rb && refuse {
				return apierrors.NewForbidden(rbacv1.Resource("rolebindings"), obj.GetName(), fmt.Errorf("refused"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}).Build()
	fx.w.Reader, fx.w.Client = c, c
	r.Client, r.Spaces = c, fx.w
	return r, c
}

// TestOrganizationReconcilerLeavesTheAgentSpace: the Organization reconciler
// never adds the agent-space finalizer and calls no agent platform, so an
// Organization is created with the agent platform absent; on delete it leaves
// the finalizer to the agent-space Deployment when that is on.
func TestOrganizationReconcilerLeavesTheAgentSpace(t *testing.T) {
	ctx := context.Background()
	org := sampleOrg()
	r, _, _ := makeReconciler(t, org)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: org.Name}}
	for pass := 0; pass < 6; pass++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	var got orgapi.Organization
	if err := r.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if containsFinalizer(got.Finalizers, AgentSpaceFinalizer) {
		t.Errorf("the Organization reconciler added %s: %v", AgentSpaceFinalizer, got.Finalizers)
	}

	// A removed Organization that holds the agent-space finalizer, with the
	// agent-space Deployment on, keeps it: only that Deployment removes it,
	// after the space's teardown. The wait is in the status, the same on
	// every pass, which is what shows a Deployment that is crash-looping.
	got, held := deleteWithAgentSpace(t, true)
	if !held {
		t.Fatal("the Organization went without its agent-space teardown while the agent-space Deployment is on")
	}
	if !reflect.DeepEqual(got.Finalizers, []string{AgentSpaceFinalizer}) {
		t.Errorf("finalizers after the Organization reconciler's teardown = %v; want only %s", got.Finalizers, AgentSpaceFinalizer)
	}
	cond := teardownCondition(&got)
	if cond == nil || cond.Status != "True" || cond.Reason != AgentSpaceWaitReason ||
		!strings.Contains(cond.Message, "catalyst-organization-agent-space") || !strings.Contains(cond.Message, AgentSpaceFinalizer) {
		t.Errorf("the status does not say the deletion waits for the agent-space Deployment: %+v", got.Status.Conditions)
	}
}

// TestOrganizationReconcilerReleasesTheAgentSpaceFinalizerWhenSwitchedOff: with
// the agent-space Deployment switched off (agentSpace.enabled=false) nothing
// else removes its finalizer, so the Organization reconciler drops it after
// its own teardown and the Organization goes.
func TestOrganizationReconcilerReleasesTheAgentSpaceFinalizerWhenSwitchedOff(t *testing.T) {
	if got, held := deleteWithAgentSpace(t, false); held {
		t.Fatalf("a deleted Organization is held by %s with the agent-space Deployment switched off: finalizers %v, conditions %+v",
			AgentSpaceFinalizer, got.Finalizers, got.Status.Conditions)
	}
}

// deleteWithAgentSpace reconciles a deleted Organization that holds the
// agent-space and tenant-networking finalizers, the agent-space Deployment on
// or off, and returns the Organization and whether it is still there.
func deleteWithAgentSpace(t *testing.T, enabled bool) (orgapi.Organization, bool) {
	t.Helper()
	ctx := context.Background()
	gone := deletingOrg()
	gone.Finalizers = []string{AgentSpaceFinalizer, TenantNetworkingFinalizer}
	r, _, _ := makeReconciler(t, gone)
	r.AgentSpaceEnabled = enabled
	registerTeardownKinds(r)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: gone.Name}}
	for pass := 0; pass < 4; pass++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("enabled=%v, pass %d: %v", enabled, pass, err)
		}
	}
	var got orgapi.Organization
	err := r.Get(ctx, req.NamespacedName, &got)
	if apierrors.IsNotFound(err) {
		return got, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return got, true
}

func TestReconcileAgentSpaceFinalizer(t *testing.T) {
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: statefulSlug}}
	// A new Organization gets the finalizer before its space is written.
	r, c := agentSpaceReconciler(t, false, newTestOrg(statefulSlug))
	var org orgapi.Organization
	for i := 0; i < 6 && !containsFinalizer(org.Finalizers, AgentSpaceFinalizer); i++ {
		_, _ = r.Reconcile(ctx, req)
		if err := c.Get(ctx, req.NamespacedName, &org); err != nil {
			t.Fatal(err)
		}
	}
	if !containsFinalizer(org.Finalizers, AgentSpaceFinalizer) {
		t.Errorf("finalizers of a new Organization = %v; want %s", org.Finalizers, AgentSpaceFinalizer)
	}
	// A removed Organization: a refused teardown holds the finalizer and
	// retries; a clean one releases it once the snapshots' settle time is over.
	for _, refuse := range []bool{true, false} {
		gone := deletingOrg()
		gone.Finalizers, gone.UID = []string{AgentSpaceFinalizer}, "uid-gone"
		r, c := agentSpaceReconciler(t, refuse, gone)
		now := time.Now()
		r.Spaces.Now = func() time.Time { return now }
		res, rerr := r.Reconcile(ctx, req)
		var got orgapi.Organization
		err := c.Get(ctx, req.NamespacedName, &got)
		if !refuse {
			if rerr == nil || res != (ctrl.Result{}) || err != nil || !containsFinalizer(got.Finalizers, AgentSpaceFinalizer) {
				t.Fatalf("first pass = %v, %v, finalizers %v (%v); want it held, an error for the back-off and no timed run", res, rerr, got.Finalizers, err)
			}
			now = now.Add(agentSnapshotSettle + time.Second)
			_, rerr = r.Reconcile(ctx, req)
			got = orgapi.Organization{}
			err = c.Get(ctx, req.NamespacedName, &got)
		}
		held := err == nil && containsFinalizer(got.Finalizers, AgentSpaceFinalizer)
		if held != refuse || (rerr != nil) != refuse {
			t.Errorf("refuse=%v: finalizer held=%v, reconcile error %v", refuse, held, rerr)
		}
	}
}

// TestAgentSpaceWaitsWithoutPolling: a space that cannot be written is an
// error of the reconcile, so the controller's back-off tries it again; a space
// whose namespace is not there yet asks for no timed run, and the namespace's
// event names exactly the Organization of that slug.
func TestAgentSpaceWaitsWithoutPolling(t *testing.T) {
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: statefulSlug}}

	bad := newTestOrg(statefulSlug)
	bad.Finalizers = append(bad.Finalizers, AgentSpaceFinalizer)
	r, _ := agentSpaceReconciler(t, false, bad)
	r.Spaces.Transport = func() (http.RoundTripper, error) { return nil, fmt.Errorf("the agent platform is absent") }
	if res, err := r.Reconcile(ctx, req); err == nil || res != (ctrl.Result{}) {
		t.Errorf("a space that cannot be written: Reconcile = %+v, %v; want an error and no timed run", res, err)
	}

	org := newTestOrg(statefulSlug)
	org.Finalizers = append(org.Finalizers, AgentSpaceFinalizer)
	r, c := agentSpaceReconciler(t, false, org)
	if res, err := r.Reconcile(ctx, req); err != nil || res != (ctrl.Result{}) {
		t.Errorf("no namespace yet: Reconcile = %+v, %v; want no error and no timed run", res, err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: org.Spec.Slug}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if got := r.organizationsOfNamespace(ctx, ns); !reflect.DeepEqual(got, []ctrl.Request{req}) {
		t.Errorf("the namespace's event wakes %v; want %v", got, req)
	}
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	if got := r.organizationsOfNamespace(ctx, other); len(got) != 0 {
		t.Errorf("another namespace's event wakes %v; want nothing", got)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	for _, want := range agentSpaceRoleBindings(org.Spec.Slug) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(want), &rbacv1.RoleBinding{}); err != nil {
			t.Errorf("grant after the namespace's event: %v", err)
		}
	}
}
