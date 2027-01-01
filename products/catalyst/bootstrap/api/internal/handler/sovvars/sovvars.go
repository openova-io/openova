// Package sovvars reads the variables document of the cluster the process
// runs on: the ConfigMap flux-system/sovereign-variables (contract C5,
// published as docs/contracts/c5-upstream-variables.schema.json). The
// document is judged whole when it is read, against the table below of every
// key this API reads; values are read with the surrounding spaces removed.
//
//	key                   need                            allowed values                         absent
//	ORIGIN_PARENT_FQDN    required                        empty (a root Sovereign: no parent     invalid
//	                                                      issuer is accepted) or a host name
//	REGISTRY_HOST         required                        host and optional :port, no scheme     invalid
//	REGISTRY_PATH_CHARTS  required                        lower-case path segments, not empty    invalid
//	MAIL_MODE             required                        exactly local, relay, parent or none   invalid
//	MAIL_RELAY_HOST       required when MAIL_MODE=relay   a host name                            invalid in relay mode; not read otherwise
//	MAIL_RELAY_PORT       optional, read in relay mode    a number from 1 to 65535               587, the contract default
//
// ImageRegistry reads four more keys (SOVEREIGN_CONSUME, LOCAL_REGISTRY_HOST,
// ORIGIN_REGISTRY_HOST, ORIGIN_PROXY_ENDPOINTS_JSON). They are judged when it
// is called, by upstream.ImageRegistryOf, so a fault in one of them refuses
// the image registry alone. The switch to the Sovereign's own registry is
// remembered across a restart (upstream/switched): a document that is not
// found after it is no answer for the image registry.
//
// A read of the document has three answers, and they are three different
// things:
//   - read: a document that holds every required key with an allowed value;
//   - not found: the API server says the document does not exist, or the
//     ConfigMap holds no key of contract C5 (the kit keys alone, as installs
//     made between SOV-130 and SOV-134 wrote it). Only this answer lets a
//     caller's compiled default stand;
//   - could not read (a refusal, a server error, a timeout, no cluster client,
//     a document that does not decode, and an INVALID document: one that
//     lacks a required key, holds an empty one where the table allows none,
//     or holds a value outside the key's allowed set): unknown. It is never
//     taken for absent and never kept as an answer.
//
// So no caller fills a gap of a present document with a company host: an
// optional key the document lacks means its feature is off or the contract's
// own default, and the mail of local, parent and none names no relay at all.
//
// A good answer (read or not found) is kept for CacheTTL. After that a caller
// still gets it at once while ONE refresh, bounded by RefreshTimeout, reads
// the document again; no caller waits under a lock for the cluster. A refresh
// that fails keeps the last good answer and is logged once per failure
// window, and the first good read after it is logged too. A process that
// holds no good answer waits for the refresh in flight (at most
// RefreshTimeout) and, when that fails, gets ErrUnknown: what depends on the
// document is refused, never defaulted.
package sovvars

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/core/controllers/pkg/upstream/switched"
)

// CacheTTL is how long a good answer is kept before it is read again.
const CacheTTL = 15 * time.Second

// RefreshTimeout bounds one read of the document.
const RefreshTimeout = 5 * time.Second

// relayPortDefault is the contract C5 default of MAIL_RELAY_PORT.
// TestRelayPortDefaultIsTheContracts compares it with the schema.
const relayPortDefault = "587"

// need says when the document must hold a key of contract.
type need int

const (
	required            need = iota // always
	inRelayMode                     // when MAIL_MODE is relay; not read otherwise
	optionalInRelayMode             // read when MAIL_MODE is relay; absent is the contract default
)

// registryHostRE is a host with an optional port and no scheme;
// chartsPathRE is one or more lower-case path segments. Both are those of the
// provisioning service's reader of the same document (sovereign_variables.go).
var (
	registryHostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?$`)
	chartsPathRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?(/[a-z0-9]([a-z0-9._-]*[a-z0-9])?)*$`)
)

// contract is the table of the package doc: one row per key this API reads.
var contract = []struct {
	key   string
	need  need
	valid func(string) bool
}{
	{"ORIGIN_PARENT_FQDN", required, func(v string) bool { return v == "" || isHostName(normalHost(v)) }},
	{"REGISTRY_HOST", required, registryHostRE.MatchString},
	{"REGISTRY_PATH_CHARTS", required, chartsPathRE.MatchString},
	{"MAIL_MODE", required, func(v string) bool { return v == "local" || v == "relay" || v == "parent" || v == "none" }},
	{"MAIL_RELAY_HOST", inRelayMode, func(v string) bool { return isHostName(normalHost(v)) }},
	{"MAIL_RELAY_PORT", optionalInRelayMode, func(v string) bool { _, ok := portNumber(v); return v == "" || ok }},
}

// c5Keys is every key of contract C5, the kit keys excluded.
var c5Keys = upstream.Variables{}.ToMap()

// validate judges a document whole. A ConfigMap that holds no key of
// contract C5 is not found: nil and no error. Otherwise each row of contract
// is checked, and the error names the first key the document lacks, or the
// key and the value that the row does not allow.
func validate(data map[string]string) (map[string]string, error) {
	c5 := false
	for k := range data {
		if _, ok := c5Keys[k]; ok {
			c5 = true
			break
		}
	}
	if !c5 {
		return nil, nil
	}
	relay := strings.TrimSpace(data["MAIL_MODE"]) == "relay"
	for _, row := range contract {
		if row.need != required && !relay {
			continue
		}
		v, ok := value(data, row.key)
		if !ok && row.need == optionalInRelayMode {
			continue
		}
		if !ok {
			return nil, fmt.Errorf("the document is invalid: it holds no %s", row.key)
		}
		if !row.valid(v) {
			return nil, fmt.Errorf("the document is invalid: %s %q is not an allowed value", row.key, v)
		}
	}
	return data, nil
}

// normalHost is a host name in lower case without a closing dot.
func normalHost(s string) string {
	return strings.ToLower(strings.TrimSuffix(s, "."))
}

// ErrUnknown is the answer while the document could not be read and the
// process holds no earlier good answer.
var ErrUnknown = errors.New("sovereign variables: the document of this cluster could not be read, and no earlier answer is kept")

// Reader reads the variables document and keeps the last good answer.
type Reader struct {
	log       *slog.Logger
	newClient func() (kubernetes.Interface, error)
	now       func() time.Time
	timeout   time.Duration
	record    *switched.Record

	mu       sync.Mutex
	client   kubernetes.Interface // made by a refresh before the first good answer, never changed after it
	data     map[string]string    // the last good answer; nil when the document was not found
	known    bool                 // a good answer is held
	triedAt  time.Time            // when the last refresh started; zero until one has, so the first call starts one
	failing  bool                 // the last refresh failed, and its window is logged
	failedAt time.Time            // when the read that opened the failing window started
	done     chan struct{}        // closed when the refresh in flight ends; nil when none runs
}

// New returns a reader of the cluster the process runs in. It reads the
// cluster only when a value is asked for. A nil log logs to slog.Default.
func New(log *slog.Logger) *Reader {
	return NewOf(log, inCluster)
}

// NewOf returns a reader of the cluster newClient makes a client of.
func NewOf(log *slog.Logger, newClient func() (kubernetes.Interface, error)) *Reader {
	return newReader(log, newClient, time.Now, RefreshTimeout)
}

func newReader(log *slog.Logger, newClient func() (kubernetes.Interface, error), now func() time.Time, timeout time.Duration) *Reader {
	return &Reader{log: log, newClient: newClient, now: now, timeout: timeout, record: switched.New("catalyst-api")}
}

// inCluster returns a client of the cluster the process runs in.
func inCluster() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

var process = New(nil)

// Value returns the value of key in the variables document of the cluster
// the process runs in, read by one reader for the whole process.
func Value(key string) (string, bool, error) {
	return process.Value(key)
}

// ChartBase returns the reference prefix of the catalog's charts on the
// cluster the process runs in, read by the same reader as Value.
func ChartBase() (string, bool, error) {
	return process.ChartBase()
}

// MailRelay returns the mail relay of the cluster the process runs in, read
// by the same reader as Value.
func MailRelay() (Relay, bool, error) {
	return process.MailRelay()
}

// ImageRegistry returns the image registry of the cluster the process runs
// in, read by the same reader as Value.
func ImageRegistry(configured string) (upstream.ImageRegistry, error) {
	return process.ImageRegistry(configured)
}

// Relay is the host and the port of a mail relay. The zero Relay is none.
type Relay struct {
	Host string
	Port string
}

// MailRelay returns the relay the document names when it says MAIL_MODE
// relay: MAIL_RELAY_HOST in lower case without a closing dot, and
// MAIL_RELAY_PORT as a decimal number, the contract default 587 when it is
// absent or empty. In the modes local, parent and none it returns the zero Relay and
// ok: no relay. ok is false only when the document is not found. A document
// that says relay with a host that is not a host name, or a port that is not
// a number from 1 to 65535, is invalid and was refused when it was read
// (ErrUnknown, or the last good answer). So host and port come from the
// document together or not at all, and nothing a caller writes into a file
// from them can leave its place.
func (r *Reader) MailRelay() (Relay, bool, error) {
	data, err := r.document()
	if err != nil {
		return Relay{}, false, err
	}
	if data == nil {
		return Relay{}, false, nil
	}
	if mode, _ := value(data, "MAIL_MODE"); mode != "relay" {
		return Relay{}, true, nil
	}
	host, _ := value(data, "MAIL_RELAY_HOST")
	port, _ := value(data, "MAIL_RELAY_PORT")
	if port == "" {
		port = relayPortDefault
	}
	n, _ := portNumber(port)
	return Relay{Host: normalHost(host), Port: strconv.Itoa(n)}, true, nil
}

// isHostName reports whether s is a host name of at most 253 characters
// whose labels are 1 to 63 lower-case letters, digits or hyphens and neither
// begin nor end with a hyphen. An IPv4 address passes.
func isHostName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// portNumber parses s as a decimal number from 1 to 65535 written in at most
// five digits. Signs, spaces and every other character are refused.
func portNumber(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// Value returns the value of key with the surrounding spaces removed. ok is
// false when the document is not found, or does not hold a key the table
// does not require; a key the document holds with an empty value is ok. err
// is ErrUnknown when the document could not be read, or is invalid, and no
// earlier answer is kept.
func (r *Reader) Value(key string) (string, bool, error) {
	data, err := r.document()
	if err != nil {
		return "", false, err
	}
	v, ok := value(data, key)
	return v, ok, nil
}

func value(data map[string]string, key string) (string, bool) {
	v, ok := data[key]
	return strings.TrimSpace(v), ok
}

// ChartBase returns the reference prefix the charts of the catalog are
// pulled from, as the sources render oci://${REGISTRY_HOST}/${REGISTRY_PATH_CHARTS}:
// REGISTRY_HOST, a slash, REGISTRY_PATH_CHARTS and a closing slash, so a
// chart name and a tag complete it. Both keys are required, so ok is false
// only when the document is not found. err is ErrUnknown when the document
// could not be read, or is invalid, and no earlier answer is kept.
func (r *Reader) ChartBase() (string, bool, error) {
	data, err := r.document()
	if err != nil {
		return "", false, err
	}
	if data == nil {
		return "", false, nil
	}
	host, _ := value(data, "REGISTRY_HOST")
	path, _ := value(data, "REGISTRY_PATH_CHARTS")
	return host + "/" + path + "/", true, nil
}

// ImageRegistry returns the registry the releases of an Organization name
// (upstream.ImageRegistryOf): configured until the cutover has switched this
// region to the Sovereign's own registry, LOCAL_REGISTRY_HOST afterwards. The
// error is ErrUnknown when the document could not be read and no earlier
// answer is kept, switched.ErrHeld when it is missing after the switch, or
// says what the document lacks.
func (r *Reader) ImageRegistry(configured string) (upstream.ImageRegistry, error) {
	data, err := r.document()
	if err != nil {
		return upstream.ImageRegistry{}, err
	}
	if err := r.record.Silent(context.Background(), r.client, data); err != nil {
		return upstream.ImageRegistry{}, err
	}
	return upstream.ImageRegistryOf(data, configured)
}

// document returns the last good answer at once, and starts a refresh when
// none runs and the last one started CacheTTL ago or more. Without a good
// answer it waits for the refresh in flight, which ends within the timeout,
// and returns ErrUnknown when that refresh failed. The lock is never held
// while the cluster is read.
func (r *Reader) document() (map[string]string, error) {
	r.mu.Lock()
	if r.done == nil && r.now().Sub(r.triedAt) >= CacheTTL {
		r.triedAt = r.now()
		r.done = make(chan struct{})
		go r.refresh(r.done)
	}
	if r.known {
		data := r.data
		r.mu.Unlock()
		return data, nil
	}
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known {
		return r.data, nil
	}
	return nil, ErrUnknown
}

// refresh reads the document once and keeps the answer when it is good. A
// failure keeps the last good answer; the first failure of a window is
// logged, and so is the good read that ends it, with how long the window
// lasted (from the start of its first failed read to the good read). What a
// good answer says of the registry switch is put on record before the callers
// that wait get it; a record that fails is logged and tried again by the next
// refresh, and the answer stands.
func (r *Reader) refresh(done chan struct{}) {
	data, err := r.read()
	if err == nil {
		if rerr := r.record.Saw(context.Background(), r.client, data); rerr != nil {
			r.logger().Warn("sovereign variables: the registry switch is not on record yet; the next refresh tries again", "err", rerr)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer close(done)
	r.done = nil
	if err == nil {
		if r.failing {
			r.logger().Info("sovereign variables: the document is read again; what depends on it is answered from it", "namespace", upstream.Namespace, "name", upstream.Name, "failed_for", r.triedAt.Sub(r.failedAt))
		}
		r.data, r.known, r.failing = data, true, false
		return
	}
	if r.failing {
		return
	}
	r.failing, r.failedAt = true, r.triedAt
	if r.known {
		r.logger().Warn("sovereign variables: the document cannot be read; the last answer read is kept until it can", "namespace", upstream.Namespace, "name", upstream.Name, "err", err)
		return
	}
	r.logger().Warn("sovereign variables: the document cannot be read and no earlier answer is kept; what depends on it is refused until it can", "namespace", upstream.Namespace, "name", upstream.Name, "err", err)
}

// read returns the data of a valid document: nil and no error when it is
// not found, an error when it could not be read or is invalid.
func (r *Reader) read() (map[string]string, error) {
	if r.client == nil {
		c, err := r.newClient()
		if err != nil {
			return nil, fmt.Errorf("no cluster client: %w", err)
		}
		r.client = c
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	cm, err := r.client.CoreV1().ConfigMaps(upstream.Namespace).Get(ctx, upstream.Name, metav1.GetOptions{})
	switch {
	case err == nil:
		return validate(cm.Data)
	case apierrors.IsNotFound(err):
		return nil, nil
	default:
		return nil, err
	}
}

func (r *Reader) logger() *slog.Logger {
	if r.log == nil {
		return slog.Default()
	}
	return r.log
}
