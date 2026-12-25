// Package outbox delivers the events of the store's outbox to the partners. SET builds and signs
// the security event token of one event, as the event-notifications document describes it; the
// partner reads the same token by the poll of the events document or receives it from the Relay,
// which pushes every due delivery to the partner's callback address and writes its outcome.
//
// A delivery is tried until the partner answers 2xx. The waits after the first to the fifth
// failure are 1, 5, 25, 120 and 600 minutes; the sixth failure is final and the delivery is dead,
// kept for a replay. A redirect is a failure: the relay follows none. It connects only to public
// addresses, through no proxy, over https to a host name.
package outbox

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/jws"
	"github.com/openova-io/openova/products/fingate/internal/store"
)

// The request of a push, as the event-notifications document declares it.
const (
	NotificationPath  = "/event-notifications" // appended to the partner's callback address
	ContentType       = "application/jwt"
	FinancialIDHeader = "x-fapi-financial-id"
	InteractionHeader = "x-fapi-interaction-id"
)

// The subject of every event: the resource is named by its identifier and type, and linked in the
// one version the bank serves.
const (
	SubjectType = "http://openbanking.org.uk/rid_http://openbanking.org.uk/rty"
	LinkVersion = "v4.0"
)

// PushTimeout is the longest time one push of the client of NewClient takes, connection included.
const PushTimeout = 10 * time.Second

// backoff holds the waits after the first to the fifth failure of a delivery.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 25 * time.Minute, 2 * time.Hour, 10 * time.Hour}

// after returns the wait before the next attempt of a delivery that failed attempt times before
// this failure, or 0 when this failure is the last: the delivery is dead.
func after(attempt int) time.Duration {
	if attempt < 0 || attempt >= len(backoff) {
		return 0
	}
	return backoff[attempt]
}

// resourcePaths holds the path of a resource of each type under the api base address.
var resourcePaths = map[string]string{
	store.RTYAccountAccessConsent:     "/aisp/account-access-consents/",
	store.RTYPaymentConsent:           "/pisp/domestic-payment-consents/",
	store.RTYPayment:                  "/pisp/domestic-payments/",
	store.RTYFundsConfirmationConsent: "/cbpii/funds-confirmation-consents/",
	store.RTYVRPConsent:               "/pisp/domestic-vrp-consents/",
	store.RTYVRPPayment:               "/pisp/domestic-vrps/",
}

// Link returns the address of the resource of an event under base, the https address of the
// api with its base path ("https://<host>/open-banking/v4.0").
func Link(base string, e store.Event) (string, error) {
	path, ok := resourcePaths[e.RTY]
	switch {
	case !ok:
		return "", fmt.Errorf("outbox: the event %s names the resource type %q, which has no address", e.JTI, e.RTY)
	case e.RID == "":
		return "", fmt.Errorf("outbox: the event %s names no resource", e.JTI)
	case base == "":
		return "", errors.New("outbox: no api base address to link the resource to")
	}
	return strings.TrimSuffix(base, "/") + path + url.PathEscape(e.RID), nil
}

// The claims of the token, OBEventNotification1 of the event-notifications document.
type (
	notification struct {
		Iss    string           `json:"iss"`
		Iat    int64            `json:"iat"`
		Jti    string           `json:"jti"`
		Aud    string           `json:"aud"`
		Sub    string           `json:"sub"`
		Txn    string           `json:"txn"`
		Toe    int64            `json:"toe"`
		Events map[string]event `json:"events"`
	}
	event struct {
		Subject subject `json:"subject"`
	}
	subject struct {
		SubjectType string `json:"subject_type"`
		RID         string `json:"http://openbanking.org.uk/rid"`
		RTY         string `json:"http://openbanking.org.uk/rty"`
		RLK         []link `json:"http://openbanking.org.uk/rlk"`
	}
	link struct {
		Version string `json:"version"`
		Link    string `json:"link"`
	}
	header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
)

var b64 = base64.RawURLEncoding.EncodeToString

// SET returns the security event token of e for its partner client: the claims of the
// event-notifications document, signed with PS256 by s in the compact form. The issuer is the
// bank, the audience the client, the subject and the link the resource's address under base; the
// transaction is the event's identifier, the time of the event its creation, and iat now.
func SET(ctx context.Context, s jws.Signer, issuer, base string, e store.Event, now time.Time) (string, error) {
	switch {
	case e.Type != store.EventResourceUpdate:
		return "", fmt.Errorf("outbox: the event %s has the type %q, not a resource update", e.JTI, e.Type)
	case e.JTI == "" || e.ClientID == "":
		return "", fmt.Errorf("outbox: the event %q of client %q lacks its identifier or client", e.JTI, e.ClientID)
	case issuer == "":
		return "", errors.New("outbox: no issuer to sign the event with")
	case s == nil || s.KeyID() == "":
		return "", errors.New("outbox: no signing key to sign the event with")
	}
	ref, err := Link(base, e)
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(notification{
		Iss: issuer, Iat: now.Unix(), Jti: e.JTI, Aud: e.ClientID, Sub: ref, Txn: e.JTI, Toe: e.CreatedAt.Unix(),
		Events: map[string]event{store.EventResourceUpdate: {Subject: subject{
			SubjectType: SubjectType, RID: e.RID, RTY: e.RTY, RLK: []link{{Version: LinkVersion, Link: ref}},
		}}},
	})
	if err != nil {
		return "", fmt.Errorf("outbox: the claims of the event %s: %w", e.JTI, err)
	}
	head, err := json.Marshal(header{Alg: "PS256", Kid: s.KeyID(), Typ: "JWT"})
	if err != nil {
		return "", fmt.Errorf("outbox: the header of the event %s: %w", e.JTI, err)
	}
	input := b64(head) + "." + b64(claims)
	sig, err := s.Sign(ctx, []byte(input))
	if err != nil {
		return "", fmt.Errorf("outbox: the event %s could not be signed: %w", e.JTI, err)
	}
	return input + "." + b64(sig), nil
}

// internalSuffixes end the names of hosts inside a cluster, a private network or this machine.
var internalSuffixes = []string{".localhost", ".local", ".internal", ".svc", ".home.arpa", ".localdomain"}

// internalName reports whether host names a host that is not on the public internet: localhost,
// a name with one label, which only a search domain completes ("catalyst-api"), or a name under
// a suffix of internalSuffixes ("catalyst-api.catalyst.svc.cluster.local").
func internalName(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || !strings.Contains(host, ".") {
		return true
	}
	for _, s := range internalSuffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// CheckCallback returns why the relay does not push to the callback address raw, or nil: it must
// be an https address of a public host name, without user information, query or fragment. A
// two-label name of a cluster ("catalyst-api.catalyst") passes here and fails when the relay
// dials it, because the relay resolves every name as rooted, outside the search domains.
func CheckCallback(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return fmt.Errorf("outbox: the callback address %q does not parse: %w", raw, err)
	case u.Scheme != "https":
		return fmt.Errorf("outbox: the callback address %q is not an https address", raw)
	case u.User != nil:
		return fmt.Errorf("outbox: the callback address %q carries user information", raw)
	case u.RawQuery != "" || u.ForceQuery:
		return fmt.Errorf("outbox: the callback address %q carries a query", raw)
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return fmt.Errorf("outbox: the callback address %q carries a fragment", raw)
	case u.Hostname() == "":
		return fmt.Errorf("outbox: the callback address %q names no host", raw)
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return fmt.Errorf("outbox: the callback address %q names an address, not a host name", raw)
	}
	if internalName(u.Hostname()) {
		return fmt.Errorf("outbox: the callback address %q names a host of a cluster, a private network or this machine", raw)
	}
	return nil
}

// rooted returns the address addr with its host name made absolute ("tpp.example." for
// "tpp.example"), so that the resolver never tries the search domains of the cluster, which turn
// "catalyst-api.catalyst" into the name of a service. An address of an IP or of a rooted name, and
// an address that does not split, is returned as it is.
func rooted(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.HasSuffix(host, ".") {
		return addr
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return addr
	}
	return net.JoinHostPort(host+".", port)
}

var (
	sharedSpace = netip.MustParsePrefix("100.64.0.0/10") // carrier-grade NAT
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	// An address of these two prefixes carries an IPv4 address that a translator or a relay then
	// connects to, so the rule applies to the IPv4 address it carries.
	nat64     = netip.MustParsePrefix("64:ff9b::/96") // the well-known NAT64 prefix, RFC 6052
	sixToFour = netip.MustParsePrefix("2002::/16")    // 6to4, RFC 3056
	// localNAT64 is the NAT64 prefix for local use, RFC 8215. Its translator may use it at any
	// length RFC 6052 allows, and the length moves the IPv4 address it carries, so no one reading
	// of the address is safe: it is refused whole. The registry of special addresses marks it as
	// not reachable globally.
	localNAT64 = netip.MustParsePrefix("64:ff9b:1::/48")
)

// carried returns the IPv4 address that ip of the NAT64 or the 6to4 prefix carries and the name
// of its prefix; the name is "" for any other address.
func carried(ip netip.Addr) (netip.Addr, string) {
	b := ip.As16()
	switch {
	case nat64.Contains(ip):
		return netip.AddrFrom4([4]byte(b[12:16])), "NAT64"
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte(b[2:6])), "6to4"
	}
	return netip.Addr{}, ""
}

// refused returns why the relay never connects to ip, or "".
func refused(ip netip.Addr) string {
	ip = ip.Unmap().WithZone("")
	if v4, prefix := carried(ip); prefix != "" {
		if why := refused(v4); why != "" {
			return why + " in a " + prefix + " address"
		}
		return ""
	}
	switch {
	case ip.IsUnspecified():
		return "an unspecified address"
	case ip.IsLoopback():
		return "a loopback address"
	case ip.IsPrivate():
		return "a private address"
	case ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast():
		return "a link-local address"
	case ip.IsMulticast():
		return "a multicast address"
	case sharedSpace.Contains(ip):
		return "a shared address"
	case thisNetwork.Contains(ip):
		return "an address of this network"
	case localNAT64.Contains(ip):
		return "a local-use NAT64 address"
	case !ip.IsGlobalUnicast():
		return "an address that is not global"
	}
	return ""
}

// control refuses a connection to an address refused names; it runs on every dial, after the
// name was resolved, so a host name that resolves to such an address is refused too.
func control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("outbox: the address %q: %w", address, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("outbox: the address %q: %w", address, err)
	}
	if why := refused(ip); why != "" {
		return fmt.Errorf("outbox: the callback host resolves to %s, %s, which the relay never connects to", why, host)
	}
	return nil
}

// noRedirect answers a redirect as the final answer, which is then a failure.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NewClient returns the client of the relay: no proxy, no redirect, rooted names, public addresses
// only, and ten seconds for a whole push.
func NewClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: control}
	return &http.Client{
		Timeout:       PushTimeout,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, rooted(addr))
			},
			ForceAttemptHTTP2:   true,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 5 * time.Second,
			MaxIdleConns:        20,
			IdleConnTimeout:     90 * time.Second,
		},
	}
}

// Relay pushes the due deliveries of the outbox to the partners.
type Relay struct {
	Store  store.Outbox
	Signer jws.Signer   // the bank's key; signs every token
	Client *http.Client // NewClient; its redirect policy is replaced by none
	Now    func() time.Time
	// Wait returns after d, or with ctx.Err() when ctx ends first.
	Wait func(ctx context.Context, d time.Duration) error
	Log  func(error) // a failed push or a run's error

	Issuer      string        // the bank's iss
	FinancialID string        // the x-fapi-financial-id of every push
	Base        string        // the api's https address with its base path
	Interval    time.Duration // between two runs that did not claim a whole batch
	Batch       int           // the most deliveries one run claims
	Lease       time.Duration // the time a run holds a claimed delivery
}

// absent reports whether v is nil, or an interface that holds a nil pointer, map, slice, function
// or channel: a typed nil compares unequal to nil and fails only at its first use.
func absent(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return rv.IsNil()
	}
	return false
}

// check returns an error naming every dependency the relay lacks, a typed nil included.
func (r *Relay) check() error {
	var missing []string
	add := func(lacks bool, name string) {
		if lacks {
			missing = append(missing, name)
		}
	}
	add(absent(r.Store), "Store")
	add(absent(r.Signer), "Signer")
	add(r.Client == nil, "Client")
	add(r.Now == nil, "Now")
	add(r.Wait == nil, "Wait")
	add(r.Log == nil, "Log")
	add(r.Issuer == "", "Issuer")
	add(r.FinancialID == "", "FinancialID")
	add(r.Base == "", "Base")
	add(r.Interval <= 0, "Interval")
	add(r.Batch <= 0, "Batch")
	add(r.Lease <= 0, "Lease")
	if len(missing) > 0 {
		return fmt.Errorf("outbox: the relay lacks %s", strings.Join(missing, ", "))
	}
	return nil
}

// RunOnce claims at most Batch due deliveries and pushes each. It returns the number claimed and
// the errors of the deliveries that could not be pushed or whose outcome could not be written. A
// delivery whose lease was lost meanwhile is skipped: its new holder writes its outcome.
func (r *Relay) RunOnce(ctx context.Context) (int, error) { return r.runOnce(ctx, ctx) }

// runOnce is RunOnce whose claim runs on stop, so that stop ends a claim that hangs, whose pushes
// and writes run on work, and which starts no further delivery once stop ended: it then returns
// stop's error with the number claimed, and the deliveries not started are claimed again when
// their lease ends.
func (r *Relay) runOnce(work, stop context.Context) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	ds, err := r.Store.Claim(stop, r.Lease, r.Batch)
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, d := range ds {
		if stop.Err() != nil {
			errs = append(errs, stop.Err())
			break
		}
		if err := r.deliver(work, d); err != nil && !errors.Is(err, store.ErrStale) {
			errs = append(errs, err)
		}
	}
	return len(ds), errors.Join(errs...)
}

// deliver pushes one claimed delivery and writes its outcome. When the bank cannot sign the token
// or the run is stopped during the push, nothing is written: the outcome is unknown, not a failure
// of the partner, and the delivery is claimed again when its lease ends.
func (r *Relay) deliver(ctx context.Context, d store.Delivery) error {
	set, err := SET(ctx, r.Signer, r.Issuer, r.Base, d.Event, r.Now())
	if err != nil {
		return err
	}
	status, err := r.push(ctx, d.CallbackURL, set)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && status >= 200 && status < 300 {
		return r.Store.Delivered(ctx, d, status)
	}
	if err == nil {
		err = fmt.Errorf("the partner answered %d", status)
	}
	wait := after(d.Attempt)
	r.Log(fmt.Errorf("outbox: delivery %d of event %s, attempt %d, failed (next in %s, 0 is final): %w", d.ID, d.Event.JTI, d.Attempt+1, wait, err))
	return r.Store.Failed(ctx, d, status, wait)
}

// push posts the token to the callback address and returns the partner's status.
func (r *Relay) push(ctx context.Context, callback, set string) (int, error) {
	if err := CheckCallback(callback); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(callback, "/")+NotificationPath, strings.NewReader(set))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", ContentType)
	req.Header.Set(FinancialIDHeader, r.FinancialID)
	req.Header.Set(InteractionHeader, interactionID())
	c := *r.Client
	c.CheckRedirect = noRedirect
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// interactionID returns a random RFC 4122 identifier, the correlation identifier of one push.
func interactionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Run pushes the due deliveries until ctx ends: at once again after a run that claimed a whole
// batch without an error, else after Interval. It logs the error of a run, unless ctx ended
// during it, and returns nil when ctx ends, or the error of a relay that lacks a dependency.
func (r *Relay) Run(ctx context.Context) error { return r.Serve(ctx, ctx) }

// Serve is Run that stops after the delivery in hand. Every push and write runs on work, every
// claim on stop; when stop ends, the delivery being pushed is finished and its outcome written, a
// claim in progress is given up, no further delivery starts, no wait begins, and Serve returns
// nil. The deliveries claimed but not started are claimed again when their lease ends. A program passes its signal context as stop and
// context.WithoutCancel of it as work, so a signal does not cut a push short: the push stays
// bounded by the timeout of Client.
func (r *Relay) Serve(work, stop context.Context) error {
	if err := r.check(); err != nil {
		return err
	}
	for stop.Err() == nil {
		n, err := r.runOnce(work, stop)
		if stop.Err() != nil || work.Err() != nil {
			return nil
		}
		if err != nil {
			r.Log(err)
		}
		if err == nil && n == r.Batch {
			continue
		}
		if r.Wait(stop, r.Interval) != nil {
			return nil
		}
	}
	return nil
}
