// Package meter is the model meter: a reverse proxy between the model gateway and the model
// back ends that publishes one usage event per answered request.
//
// The gateway verifies the caller's credential and sends the request here with the identity
// headers of identity.go. The meter routes the request by its Host header to a back end of
// BACKENDS, writes the response through to the gateway, reads the usage block of the response,
// and publishes catalyst.usage.recorded.v1 with quantities and no price
// (docs/contracts/model-contract.md, sections 3 and 4).
//
// Behaviour:
//
//  1. A request whose path does not start with /v1/ gets 404. A request whose Host is not a
//     key of BACKENDS gets 421.
//  2. A request without one of the identity headers gets 400 missing_identity and is not
//     forwarded. No usage event is published for it.
//  3. A body of POST /v1/chat/completions above MaxRequestBytes gets 413. A request for a
//     stream is forwarded with stream_options.include_usage set to true.
//  4. The response is written through as it arrives; a stream is flushed after every write.
//     Usage is read from an unstreamed JSON body of at most MaxBodyBytes, or from the last
//     stream chunk with a usage object. That chunk reaches the caller only if it asked. The
//     answer of a task route (POST /v1/embeddings, /v1/rerank, /v1/audio/transcriptions) is
//     read by ParseTask; its request body is forwarded as it came. A task route is metered by
//     the quantities of one answer body, which a stream does not carry: a 2xx answer of a task
//     route that is a stream (text/event-stream, however the caller asked for it, for example
//     with the form field stream) is refused with 400 unsupported_parameter. Nothing of it
//     reaches the caller and no usage event is published for it.
//  5. At most one usage event is published per forwarded request: exactly one when the back
//     end answered with a 2xx status and a usage block was read, none otherwise. A task route
//     publishes exactly one for every 2xx answer it passes on, with llm.requests and the
//     quantities the answer reports. It is published after the response has been written. A
//     stream that ends, on either side, before "data: [DONE]" has the status aborted and
//     publishes no event.
//  6. Every request, whatever its outcome, produces one JSON log line, one entry in the ring
//     of the last RingSize requests and one count in the metrics of the admin listener
//     (admin.go). None of them holds the text of the request or of the answer.
//  7. A request whose Organization is stopped (Organizations, organizations.go: its object has
//     spec.suspended true or spec.overageStoppedUntil later than now) gets 403
//     organization_stopped and is not forwarded. No usage event is published for it. An
//     Organization with no object is forwarded.
//  8. A back end with a credential file (Backend.CredentialFile: the back end upstream, the
//     model gateway of a parent Sovereign) is reached over https only. The meter reads the file
//     for every request and sends the request with Authorization: Bearer and the file's content,
//     and without any header whose name starts with x-openova-, so the identity of the caller
//     does not leave the Sovereign. A file that cannot be read, is empty, or holds more than one
//     printable word gives 502 backend_error, and the request is not forwarded. No usage event
//     is published for it.
package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MaxBodyBytes is the largest unstreamed response body the meter reads usage from. A larger
// body is passed through and publishes no event.
const MaxBodyBytes = 8 << 20

// RingSize is the number of requests the ring keeps.
const RingSize = 1000

// The values of Record.Status.
const (
	StatusOK       = "ok"
	StatusError    = "error"
	StatusAborted  = "aborted"
	StatusRejected = "rejected"
)

// childOrganization is the organization the gateway sets for a request a child Sovereign's key
// admitted (AIP-321): 0sovereign- and 40 hex digits of the SHA-256 of the child's FQDN, from the
// key's metadata (products/catalyst/bootstrap/api/internal/modelkeys). A child is no Organization
// of this Sovereign and billing has no source for it, so such a request publishes no usage
// event; its usage stays readable per child in /metrics, model_meter_requests_total and
// model_meter_tokens_total (admin.go), labelled with this organization and the alias.
var childOrganization = regexp.MustCompile(`^0sovereign-[0-9a-f]{40}$`)

// Backend is one entry of the BACKENDS document.
type Backend struct {
	Name string `json:"backend"`
	URL  string `json:"url"`
	// CredentialFile is the absolute path of the file that holds the credential the meter sends
	// to this back end (rule 8), or "" for a back end inside the Sovereign. It needs an https URL.
	CredentialFile string `json:"credentialFile,omitempty"`
}

// ParseBackends reads the BACKENDS document: a JSON object from a Host header name to
// {"backend": "<name>", "url": "<base URL>"} or {"backend": "<name>", "url": "<https base URL>",
// "credentialFile": "<absolute path>"}. It needs at least one entry, and every entry needs a
// name and an http or https URL with a host; an entry with a credential file needs an https URL
// and an absolute path.
func ParseBackends(doc string) (map[string]Backend, error) {
	var m map[string]Backend
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		return nil, fmt.Errorf("meter: BACKENDS is not a JSON object of back ends: %w", err)
	}
	if len(m) == 0 {
		return nil, errors.New("meter: BACKENDS has no entry")
	}
	for host, b := range m {
		if host == "" || b.Name == "" {
			return nil, fmt.Errorf("meter: BACKENDS entry %q needs a host and a back-end name", host)
		}
		if _, err := backendURL(host, b); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// backendURL returns the URL of b, or an error when it is not an http or https URL with a host,
// or when b has a credential file and its URL is not https or the path is not absolute: a
// credential is never sent in clear text.
func backendURL(host string, b Backend) (*url.URL, error) {
	u, err := url.Parse(b.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("meter: BACKENDS entry %q: %q is not an http or https URL", host, b.URL)
	}
	if b.CredentialFile != "" && (u.Scheme != "https" || !filepath.IsAbs(b.CredentialFile)) {
		return nil, fmt.Errorf("meter: BACKENDS entry %q: a credential file needs an https URL and an absolute path, not %q and %q", host, b.URL, b.CredentialFile)
	}
	return u, nil
}

// readCredential returns the credential in path: its content without surrounding white space,
// which must be one word of printable ASCII characters.
func readCredential(path string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	cred := strings.TrimSpace(string(raw))
	if cred == "" {
		return "", errors.New("meter: the credential file is empty")
	}
	for i := 0; i < len(cred); i++ {
		if cred[i] < '!' || cred[i] > '~' {
			return "", errors.New("meter: the credential file holds more than one printable word")
		}
	}
	return cred, nil
}

// Record is what the meter keeps about one request: one entry of the ring, and the fields of
// the log line.
type Record struct {
	RequestID     string          `json:"requestId"`
	Organization  string          `json:"organization"`
	PrincipalKind string          `json:"principalKind"`
	Principal     string          `json:"principal"`
	Alias         string          `json:"alias"`
	Backend       string          `json:"backend"`
	Stream        bool            `json:"stream"`
	Status        string          `json:"status"`
	HTTPStatus    int             `json:"httpStatus"`
	Published     bool            `json:"published"`
	Sequence      uint64          `json:"sequence"` // JetStream sequence of the publish, or 0
	Event         json.RawMessage `json:"event"`
}

// Ring keeps the records of the last requests, oldest first out.
type Ring struct {
	mu      sync.Mutex
	entries []Record
	next    int
	size    int
}

// NewRing returns a ring that keeps size records.
func NewRing(size int) *Ring {
	if size < 1 {
		size = 1
	}
	return &Ring{size: size}
}

// Add keeps rec, and drops the oldest record when the ring is full.
func (r *Ring) Add(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) < r.size {
		r.entries = append(r.entries, rec)
		return
	}
	r.entries[r.next] = rec
	r.next = (r.next + 1) % r.size
}

// Get returns the newest record of the request identifier.
func (r *Ring) Get(requestID string) (Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.entries)
	for k := 1; k <= n; k++ {
		i := ((r.next-k)%n + n) % n
		if r.entries[i].RequestID == requestID {
			return r.entries[i], true
		}
	}
	return Record{}, false
}

// Config is what NewHandler needs.
type Config struct {
	Backends  map[string]Backend
	Publisher Publisher
	Source    string       // the event source, model-gateway/<sovereign-fqdn>/<region-id>
	Logger    *slog.Logger // nil: slog.Default()
	Ring      *Ring        // nil: a ring of RingSize
	Now       func() time.Time
	NewID     func() (string, error) // nil: NewEventID
	Orgs      Organizations          // required: the view of rule 7
	Transport http.RoundTripper      // nil: http.DefaultTransport
}

type route struct {
	name           string
	credentialFile string // the back end's credential file (rule 8), or ""
	proxy          *httputil.ReverseProxy
}

// Handler is the proxy. Build it with NewHandler.
type Handler struct {
	routes  map[string]route
	pub     Publisher
	source  string
	orgs    Organizations
	log     *slog.Logger
	ring    *Ring
	metrics *Metrics
	now     func() time.Time
	newID   func() (string, error)
}

// exchange is what the proxy hooks learn about one forwarded request.
type exchange struct {
	httpStatus int
	firstByte  time.Time
	stream     bool
	failed     bool
	usage      Usage
	dropUsage  bool       // the caller did not ask for the usage chunk of a stream
	sse        *sseParser // the parser of a streamed answer
	task       string     // the task route of the request (taskRoute), or ""
	credential string     // the credential sent to the back end (rule 8), or ""
}

type exchangeKey struct{}

// NewHandler returns the proxy for the back ends of c.
func NewHandler(c Config) (*Handler, error) {
	if len(c.Backends) == 0 {
		return nil, errors.New("meter: no back end")
	}
	if c.Publisher == nil {
		return nil, errors.New("meter: no publisher")
	}
	if c.Source == "" {
		return nil, errors.New("meter: no event source")
	}
	if c.Orgs == nil {
		return nil, errors.New("meter: no view of the Organization objects")
	}
	h := &Handler{routes: map[string]route{}, pub: c.Publisher, source: c.Source, orgs: c.Orgs, log: c.Logger, ring: c.Ring, metrics: NewMetrics(), now: c.Now, newID: c.NewID}
	if h.log == nil {
		h.log = slog.Default()
	}
	if h.ring == nil {
		h.ring = NewRing(RingSize)
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.newID == nil {
		h.newID = NewEventID
	}
	hosts := make([]string, 0, len(c.Backends))
	for host := range c.Backends {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	for _, host := range hosts {
		b := c.Backends[host]
		target, err := backendURL(host, b)
		if err != nil {
			return nil, err
		}
		credentialed := b.CredentialFile != ""
		h.routes[strings.ToLower(host)] = route{name: b.Name, credentialFile: b.CredentialFile, proxy: &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				// The transport then asks for gzip itself and decompresses, so the meter
				// always reads a plain body.
				pr.Out.Header.Del("Accept-Encoding")
				if credentialed {
					sendCredential(pr)
				}
			},
			Transport:      c.Transport,
			ModifyResponse: h.observe,
			ErrorHandler:   h.backendFailed,
			FlushInterval:  -1, // flush after every write
		}}
	}
	return h, nil
}

// sendCredential is the part of rule 8 in the proxy: the request to a back end with a credential
// file loses every x-openova- header and carries the credential ServeHTTP read for it.
func sendCredential(pr *httputil.ProxyRequest) {
	for name := range pr.Out.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-openova-") {
			pr.Out.Header.Del(name)
		}
	}
	pr.Out.Header.Del("Authorization")
	if ex, _ := pr.In.Context().Value(exchangeKey{}).(*exchange); ex != nil && ex.credential != "" {
		pr.Out.Header.Set("Authorization", "Bearer "+ex.credential)
	}
}

// Ring returns the ring of the handler.
func (h *Handler) Ring() *Ring { return h.ring }

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := h.now()
	id, idErr := IdentityFromHeaders(r.Header)
	rec := Record{RequestID: id.RequestID, Organization: id.Organization, PrincipalKind: id.PrincipalKind,
		Principal: id.Principal, Alias: id.Alias, Status: StatusRejected}
	host := strings.ToLower(r.Host)
	if hp, _, err := net.SplitHostPort(r.Host); err == nil {
		host = strings.ToLower(hp)
	}
	rt, known := h.routes[host]
	rec.Backend = rt.name
	switch {
	case !strings.HasPrefix(r.URL.Path, "/v1/"):
		rec.Backend = ""
		rec.HTTPStatus = writeError(w, http.StatusNotFound, "not_found", "the meter serves /v1/ only")
	case !known:
		rec.HTTPStatus = writeError(w, http.StatusMisdirectedRequest, "misdirected_request", "no back end is configured for this host")
	case idErr != nil:
		rec.HTTPStatus = writeError(w, http.StatusBadRequest, "missing_identity", "an identity header is absent or empty")
	case h.orgs.Stopped(id.Organization, start):
		rec.HTTPStatus = writeError(w, http.StatusForbidden, "organization_stopped", "the Organization is suspended or stopped for overage")
	default:
		ex := &exchange{task: taskRoute(r)}
		if rt.credentialFile != "" {
			cred, err := readCredential(rt.credentialFile)
			if err != nil {
				h.log.Warn("meter: the credential of the back end cannot be read", "backend", rt.name, "error", err)
				rec.Status = StatusError
				rec.HTTPStatus = writeError(w, http.StatusBadGateway, "backend_error", "the credential of the back end is absent")
				break
			}
			ex.credential = cred
		}
		if status, code, message := prepare(r, ex); status != 0 {
			rec.HTTPStatus = writeError(w, status, code, message)
			break
		}
		h.forward(w, r, rt, id, &rec, ex, start)
		return
	}
	h.finish(rec, Usage{}, start, time.Time{})
}

// prepare reads the body of POST /v1/chat/completions and sets include_usage for a stream. It
// returns the status, code and message of a refusal, or 0.
func prepare(r *http.Request, ex *exchange) (int, string, string) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Body == nil {
		return 0, "", ""
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes+1))
	switch {
	case r.ContentLength > MaxRequestBytes || len(body) > MaxRequestBytes:
		return http.StatusRequestEntityTooLarge, "request_too_large", "the request body is larger than 16 MiB"
	case err != nil:
		return http.StatusBadRequest, "invalid_request", "the request body could not be read"
	}
	body, ex.dropUsage = withStreamUsage(body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	return 0, "", ""
}

// settle records the outcome of a forwarded request in rec.
func settle(rec *Record, ex *exchange, aborted bool) {
	rec.HTTPStatus, rec.Stream = ex.httpStatus, ex.stream
	if ex.sse != nil {
		ex.usage = ex.sse.usage
		aborted = aborted || !ex.sse.done
	}
	switch {
	case ex.failed || ex.httpStatus < 200 || ex.httpStatus > 299:
		rec.Status = StatusError
	case aborted:
		rec.Status = StatusAborted
	default:
		rec.Status = StatusOK
	}
}

// forward sends the request to the back end, then publishes the usage event when one is due.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, rt route, id Identity, rec *Record, ex *exchange, start time.Time) {
	defer func() {
		// Under an http.Server the proxy panics with http.ErrAbortHandler when the copy of the
		// answer breaks off on either side. The request is recorded as aborted first.
		if p := recover(); p != nil {
			if err, ok := p.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				settle(rec, ex, true)
				h.finish(*rec, ex.usage, start, ex.firstByte)
			}
			panic(p)
		}
	}()
	rt.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), exchangeKey{}, ex)))
	settle(rec, ex, false)
	if rec.Status == StatusOK && (ex.usage.Complete || ex.task != "") && !childOrganization.MatchString(id.Organization) {
		// The response is written; send it on before the publish.
		_ = http.NewResponseController(w).Flush()
		h.publish(r.Context(), id, ex.usage, rec)
	}
	h.finish(*rec, ex.usage, start, ex.firstByte)
}

func (h *Handler) publish(ctx context.Context, id Identity, u Usage, rec *Record) {
	evID, err := h.newID()
	if err != nil {
		h.log.Error("meter: no event identifier, the event is dropped", "requestId", id.RequestID, "error", err)
		return
	}
	ev := UsageEvent{ID: evID, Organization: id.Organization, Alias: id.Alias, OccurredAt: h.now().UTC(), Measures: MeasuresFrom(u)}
	if body, err := ev.CloudEvent(h.source); err == nil {
		rec.Event = body
	}
	// The caller may close the connection once it has the response; the publish goes on.
	seq, err := h.pub.Publish(context.WithoutCancel(ctx), ev)
	rec.Published, rec.Sequence = err == nil, seq
}

// finish writes the log line of the request, adds its ring entry and counts it.
func (h *Handler) finish(rec Record, u Usage, start, firstByte time.Time) {
	end := h.now()
	firstByteMs := int64(0)
	if !firstByte.IsZero() {
		firstByteMs = firstByte.Sub(start).Milliseconds()
	}
	h.log.Info("request",
		"requestId", rec.RequestID,
		"organization", rec.Organization,
		"principalKind", rec.PrincipalKind,
		"principal", rec.Principal,
		"alias", rec.Alias,
		"backend", rec.Backend,
		"stream", rec.Stream,
		"status", rec.Status,
		"httpStatus", rec.HTTPStatus,
		"promptTokens", u.PromptTokens,
		"cachedTokens", u.CachedTokens,
		"cacheWriteTokens", u.CacheWriteTokens,
		"completionTokens", u.CompletionTokens,
		"reasoningTokens", u.ReasoningTokens,
		"audioSeconds", u.AudioSeconds,
		"toolCalls", u.ToolCalls,
		"firstByteMs", firstByteMs,
		"durationMs", end.Sub(start).Milliseconds(),
	)
	h.ring.Add(rec)
	h.metrics.observe(rec, u)
}

// observe is the ModifyResponse hook: it records the status and reads the usage block of an
// unstreamed 2xx body (ParseTask on a task route, else ParseJSON), then gives the proxy the
// same bytes to write to the caller. A streamed 2xx body goes through the stream parser as the
// proxy copies it; on a task route it is refused (errTaskStream, rule 4).
func (h *Handler) observe(resp *http.Response) error {
	ex, _ := resp.Request.Context().Value(exchangeKey{}).(*exchange)
	if ex == nil {
		return nil
	}
	ex.httpStatus = resp.StatusCode
	ex.firstByte = h.now()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		ex.stream = true
		if ex.task != "" {
			// The proxy closes the back end's body and calls backendFailed with this error.
			return errTaskStream
		}
		ex.sse = &sseParser{drop: ex.dropUsage}
		resp.Body = &meteredBody{rc: resp.Body, p: ex.sse, buf: make([]byte, 32<<10)}
		resp.ContentLength = -1 // a held-back usage chunk changes the length
		resp.Header.Del("Content-Length")
		return nil
	}
	orig := resp.Body
	body, err := io.ReadAll(io.LimitReader(orig, MaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("meter: read the back end's body: %w", err)
	}
	if len(body) > MaxBodyBytes {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), orig), orig}
		return nil
	}
	if err := orig.Close(); err != nil {
		h.log.Warn("meter: close the back end's body", "error", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if ex.task != "" {
		ex.usage = ParseTask(ex.task, body)
	} else {
		ex.usage = ParseJSON(body)
	}
	return nil
}

// errTaskStream is the refusal of rule 4: a task route answered with a stream, from which the
// meter reads no quantity.
var errTaskStream = errors.New("meter: a task route answered with a stream")

// backendFailed is the ErrorHandler of the proxy: the back end could not be reached, or its
// body could not be read, or a task route answered with a stream (errTaskStream).
func (h *Handler) backendFailed(w http.ResponseWriter, r *http.Request, err error) {
	ex, _ := r.Context().Value(exchangeKey{}).(*exchange)
	if errors.Is(err, errTaskStream) {
		if ex != nil {
			ex.httpStatus = http.StatusBadRequest
		}
		writeError(w, http.StatusBadRequest, "unsupported_parameter", "a task route answers in one body, not in a stream: send the request without stream")
		return
	}
	if ex != nil {
		ex.failed = true
		ex.httpStatus = http.StatusBadGateway
	}
	h.log.Warn("meter: the back end failed", "error", err)
	writeError(w, http.StatusBadGateway, "backend_error", "the back end failed")
}

// writeError writes the error body of the model contract and returns the status.
func writeError(w http.ResponseWriter, status int, code, message string) int {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "api_error"
	}
	body, _ := json.Marshal(map[string]map[string]string{"error": {"message": message, "type": typ, "code": code}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		slog.Debug("meter: write the error body", "error", err)
	}
	return status
}
