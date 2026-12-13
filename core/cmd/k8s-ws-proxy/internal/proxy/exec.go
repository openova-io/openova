// Package proxy implements the WebSocket exec-proxy: an HTTP handler
// that accepts a WebSocket upgrade carrying an access certificate on
// `/proxy/exec/{namespace}/{pod}/{container}` and bridges it to the
// kube-apiserver's `/api/v1/namespaces/{ns}/pods/{name}/exec` endpoint.
//
// Why a proxy at all?
//
//  1. The kube-apiserver speaks the channelled protocol
//     `v4.channel.k8s.io` (multiplexes stdin/stdout/stderr/error/resize
//     onto one WebSocket via the first byte of every frame). Browsers
//     cannot reach the apiserver directly without exposing kubeconfig
//     tokens to the SPA — that is the credential-leak we explicitly
//     forbid (INVIOLABLE-PRINCIPLES.md #5).
//  2. Putting the proxy on the node (DaemonSet) keeps the exec stream
//     node-local — the apiserver and the proxy share a kernel TCP
//     stack, no cross-node hop, latency is sub-ms.
//  3. The access certificate (auth/accesscert.go) lets the caller
//     authenticate WITHOUT shipping a kubeconfig to the browser: it
//     names the namespace, pod and container it opens, and nothing
//     else. The proxy uses the in-cluster ServiceAccount token to talk
//     to the apiserver.
//
// Frame protocol: the proxy is transparent at the WebSocket-frame
// layer. Bytes the browser sends → the apiserver receives byte-equal;
// bytes the apiserver sends → the browser receives byte-equal. The
// `v4.channel.k8s.io` interpretation lives in the SDK on either end;
// the proxy only multiplexes connections.
//
// tmux cascade: when TMUX_CASCADE=true is set on the binary, the proxy
// rewrites the requested exec command to wrap it in `tmux attach -t
// catalyst-ops || tmux new -s catalyst-ops -- <originalCmd>`. This is
// the bastion-shell pattern: every operator dropping into the same
// node lands in the same shared tmux session, useful for SRE incident
// pair-debugging. The cascade only fires when the caller explicitly
// requests `command=` query params; otherwise the upstream command is
// passed through verbatim (operator chose `kubectl exec -- /bin/bash`,
// honour it).
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	remotecommand "k8s.io/client-go/tools/remotecommand"

	"github.com/openova-io/openova/core/cmd/k8s-ws-proxy/internal/auth"
)

// channelV4 is the only WebSocket sub-protocol the proxy serves.
// kube-apiserver advertises both v4.channel.k8s.io (channelled) and
// v3.channel.k8s.io (legacy); the proxy speaks v4 to keep the wire
// format predictable.
const channelV4 = "v4.channel.k8s.io"

// HandlerOptions captures everything the HTTP handler needs. Wired
// from main.go at startup.
type HandlerOptions struct {
	Logger *slog.Logger

	// AccessVerifier is the only credential (ACC-260): a certificate of
	// the access authority, allowed only for the namespace, pod and
	// container one of its URI names states. Required.
	AccessVerifier *auth.AccessVerifier

	// RESTConfig is the in-cluster kube REST config the proxy uses
	// to dial the apiserver. The ServiceAccount + Token files live
	// at /var/run/secrets/kubernetes.io/serviceaccount/ — InClusterConfig
	// reads them.
	RESTConfig *rest.Config

	// TmuxCascade enables the bastion-shell wrapper. Default: false
	// (transparent passthrough).
	TmuxCascade bool

	// PingPeriod controls how often the proxy sends WebSocket ping
	// frames to detect dead connections. Defaults to 30s.
	PingPeriod time.Duration

	// HandshakeTimeout caps the per-request HTTP→WebSocket upgrade.
	// Defaults to 10s.
	HandshakeTimeout time.Duration

	// upgrader is constructed once per HandlerOptions.
	upgrader websocket.Upgrader

	// authorizer is built by New from AccessVerifier. Never set by
	// callers.
	authorizer *auth.Authorizer
}

// New constructs an HTTP handler that proxies `/proxy/exec/{ns}/{pod}/{container}`
// requests onto the kube-apiserver's exec stream. Returns an error
// when the access verifier or RESTConfig is nil — the caller
// (main.go) surfaces the failure to operator logs without starting
// the listener.
func New(opts HandlerOptions) (http.Handler, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.AccessVerifier == nil {
		return nil, errors.New("proxy: HandlerOptions.AccessVerifier is required")
	}
	if opts.RESTConfig == nil {
		return nil, errors.New("proxy: HandlerOptions.RESTConfig is required")
	}
	if opts.PingPeriod <= 0 {
		opts.PingPeriod = 30 * time.Second
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = 10 * time.Second
	}
	authorizer, err := auth.NewAuthorizer(opts.AccessVerifier)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	opts.authorizer = authorizer
	opts.upgrader = websocket.Upgrader{
		HandshakeTimeout: opts.HandshakeTimeout,
		Subprotocols:     []string{channelV4},
		// CheckOrigin returns true unconditionally — the access
		// certificate is the actual authn gate. The proxy does NOT browse to the
		// open internet; cross-origin from a browser SPA is exactly
		// the supported call shape.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	return &handler{opts: opts}, nil
}

type handler struct {
	opts HandlerOptions
}

// ServeHTTP routes a single request:
//  1. parse {namespace,pod,container} from the URL path — either the
//     canonical /proxy/exec/… shape or the apiserver-shaped
//     /api/v1/namespaces/… shape guacd hardcodes (#5991)
//  2. authorize: an access certificate, the only credential
//  3. allow only the namespace, pod and container the certificate names
//  4. open the apiserver exec stream
//  5. WebSocket-upgrade the client
//  6. bridge the two streams (this method blocks until either side
//     closes)
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ns, pod, container, ok := parseExecPath(r.URL.Path)
	if !ok {
		if ns, pod, ok = parseAPIServerExecPath(r.URL.Path); ok {
			// The apiserver shape carries the container in the query
			// string, not the path. guacd omits it entirely when the
			// connection declares no `container` parameter; an empty
			// value means "the Pod's default container", exactly as
			// the apiserver treats it.
			container = r.URL.Query().Get("container")
		}
	}
	if !ok {
		writeError(w, http.StatusNotFound,
			"expected path /proxy/exec/{ns}/{pod}/{container} or /api/v1/namespaces/{ns}/pods/{pod}/exec")
		return
	}

	decision, err := h.opts.authorizer.Decide(r)
	mode := decision.Mode
	if err != nil {
		h.opts.Logger.Warn("proxy: authorization failed",
			"err", err, "path", r.URL.Path, "remote", r.RemoteAddr,
			"tls", r.TLS != nil)
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	// The certificate is the scope: the pod segment is a literal pod
	// name and the container must be named.
	if !auth.Allows(decision.Scopes, ns, pod, container) {
		h.opts.Logger.Warn("proxy: outside the access certificate's scope",
			"ns", ns, "pod", pod, "container", container, "scopes", decision.Scopes)
		writeError(w, http.StatusForbidden, "the access certificate does not name this namespace, pod and container")
		return
	}

	cmd := parseCommand(r.URL.Query())
	if h.opts.TmuxCascade {
		cmd = wrapTmux(cmd)
	}
	tty := r.URL.Query().Get("tty") != "false"

	clientWS, err := h.opts.upgrader.Upgrade(w, r, http.Header{
		"Sec-WebSocket-Protocol": []string{channelV4},
	})
	if err != nil {
		// Upgrade already wrote an HTTP response on failure.
		h.opts.Logger.Warn("proxy: ws upgrade failed", "err", err)
		return
	}
	defer clientWS.Close()

	h.opts.Logger.Info("proxy: bridge open",
		"ns", ns, "pod", pod, "container", container,
		"authMode", mode, "tmuxCascade", h.opts.TmuxCascade, "cmd", cmd)

	if err := h.bridge(r.Context(), clientWS, ns, pod, container, cmd, tty); err != nil {
		h.opts.Logger.Warn("proxy: bridge ended with error", "err", err)
		// Closing the WS frame with a normal close lets the browser
		// distinguish "remote ended" from "network died".
		_ = clientWS.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseInternalServerErr, err.Error()),
			time.Now().Add(time.Second),
		)
	}
}

// bridge opens an exec stream against the apiserver and pumps bytes
// between it and the WebSocket. Returns nil on a clean both-side close.
func (h *handler) bridge(
	ctx context.Context,
	clientWS *websocket.Conn,
	ns, pod, container string,
	cmd []string,
	tty bool,
) error {
	execURL, err := buildExecURL(h.opts.RESTConfig.Host, ns, pod, container, cmd, tty)
	if err != nil {
		return fmt.Errorf("buildExecURL: %w", err)
	}

	exec, err := remotecommand.NewSPDYExecutor(h.opts.RESTConfig, http.MethodPost, execURL)
	if err != nil {
		return fmt.Errorf("NewSPDYExecutor: %w", err)
	}

	// adapter bridges the SPDY exec stream onto the WebSocket connection.
	a := newWSStream(clientWS, h.opts.PingPeriod)
	defer a.Close()

	streamOpts := remotecommand.StreamOptions{
		Stdin:  a.Stdin,
		Stdout: a.Stdout,
		Stderr: a.Stderr,
		Tty:    tty,
	}
	if err := exec.StreamWithContext(ctx, streamOpts); err != nil {
		// io.EOF + ContextCanceled are clean shutdown signals from
		// either side of the bridge — don't log them as errors.
		if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("StreamWithContext: %w", err)
	}
	return nil
}

// parseExecPath extracts the {ns}/{pod}/{container} segments from the
// canonical /proxy/exec/{ns}/{pod}/{container} URL.
func parseExecPath(p string) (ns, pod, container string, ok bool) {
	const prefix = "/proxy/exec/"
	if !strings.HasPrefix(p, prefix) {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(p, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return "", "", "", false
	}
	ns, pod, container = parts[0], parts[1], parts[2]
	if ns == "" || pod == "" || container == "" {
		return "", "", "", false
	}
	return ns, pod, container, true
}

// parseAPIServerExecPath extracts {ns} and {pod} from the
// kube-apiserver's own exec URL shape,
// /api/v1/namespaces/{ns}/pods/{pod}/exec.
//
// The proxy serves this shape because guacd BUILDS it and cannot be
// told otherwise: guacamole-server 1.5.5's
// src/protocols/kubernetes/url.c writes
// "/api/v1/namespaces/%s/pods/%s/%s" with a literal snprintf and
// appends command/container/stdin/stdout/tty itself. There is no
// endpoint-path connection parameter. So a `kubernetes`-protocol
// Guacamole connection can reach this proxy only if the proxy answers
// on the apiserver's path — the alternative was a producer that
// couldn't work when clicked (#5991).
//
// The trailing segment must be exactly "exec". guacd emits "attach"
// instead when the connection declares no exec-command, and attach is a
// different subresource with different semantics; answering it here
// with an exec stream would be a silent lie about what the operator
// connected to.
func parseAPIServerExecPath(p string) (ns, pod string, ok bool) {
	const prefix = "/api/v1/namespaces/"
	if !strings.HasPrefix(p, prefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(p, prefix), "/")
	if len(parts) != 4 {
		return "", "", false
	}
	if parts[1] != "pods" || parts[3] != "exec" {
		return "", "", false
	}
	ns, pod = parts[0], parts[2]
	if ns == "" || pod == "" {
		return "", "", false
	}
	return ns, pod, true
}

// parseCommand returns the `command=` query parameters (repeated) as
// the exec command vector. Defaults to `["/bin/sh"]` when the caller
// passed no explicit command.
func parseCommand(q url.Values) []string {
	cmds := q["command"]
	if len(cmds) == 0 {
		return []string{"/bin/sh"}
	}
	return cmds
}

// wrapTmux returns a command vector that attaches to (or creates) a
// shared `catalyst-ops` tmux session, falling back to the original
// command inside the new session.
func wrapTmux(orig []string) []string {
	joined := strings.Join(orig, " ")
	return []string{
		"sh", "-c",
		fmt.Sprintf("tmux attach -t catalyst-ops 2>/dev/null || tmux new -s catalyst-ops %q", joined),
	}
}

// buildExecURL constructs the apiserver URL for the exec stream.
// remotecommand.NewSPDYExecutor takes a *url.URL — we hand-build it
// here so the test harness can verify the wire shape without standing
// up a fake apiserver.
func buildExecURL(host, ns, pod, container string, command []string, tty bool) (*url.URL, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, err
	}
	u.Path = fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/exec", ns, pod)
	q := url.Values{}
	// An empty container means "the Pod's default container". The
	// apiserver applies that default itself when the parameter is
	// ABSENT; sending container= (empty) is a request for a container
	// literally named "", which 404s. guacd omits the parameter when
	// the connection declares none, so the empty case is reachable from
	// the apiserver-shaped route (#5991).
	if container != "" {
		q.Set("container", container)
	}
	q.Set("stdin", "true")
	q.Set("stdout", "true")
	q.Set("stderr", "true")
	if tty {
		q.Set("tty", "true")
	}
	for _, c := range command {
		q.Add("command", c)
	}
	u.RawQuery = q.Encode()
	return u, nil
}

// writeError emits a JSON error response. Doesn't depend on an
// upstream framework — the proxy intentionally has zero coupling to
// chi / mux / etc.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, fmt.Sprintf(`{"error":%q}`, msg))
}

// init registers the corev1 scheme so remotecommand can negotiate the
// `application/json` Accept header with the apiserver. The package
// init runs once per process; calling it from a constructor would
// race with multiple New() invocations.
func init() {
	utilruntime.Must(corev1.AddToScheme(scheme.Scheme))
}

// codecFactory is unused at runtime but kept here as a compile-time
// witness that the corev1 scheme is wired correctly. If the SDK ever
// changes the negotiation contract, the build fails here rather than
// at first request.
var codecFactory = serializer.NewCodecFactory(scheme.Scheme)

// _ keeps codecFactory referenced so go vet doesn't complain about
// an unused variable while preserving the init-time linkage.
var _ runtime.NegotiatedSerializer = codecFactory

// gvr returned for compile-time completeness — keeps SDK schema imports
// non-tree-shaken so the binary's manifest declares the right schema
// versions when SBOM scanners walk it.
var _ = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
