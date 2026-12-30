// Package vsphere implements source.Control and reader.Tracker for a vCenter
// or ESXi endpoint through the vSphere web services SDK.
//
// The endpoint certificate is pinned by its SHA-1 or SHA-256 thumbprint on
// every connection, also when a CA bundle makes the certificate trusted. The two
// credential files are read again at every sign-in and never kept: the client
// holds their paths only.
package vsphere

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// ErrThumbprintMismatch is returned when the certificate of the endpoint
// does not have the thumbprint the client was given.
var ErrThumbprintMismatch = errors.New("vsphere: certificate thumbprint does not match")

const (
	// keepAliveIdle is how long a session stays idle before the keep-alive
	// handler checks it.
	keepAliveIdle = 5 * time.Minute
	// keepAliveTimeout bounds one keep-alive check.
	keepAliveTimeout = time.Minute
)

// Client is a session with one vSphere endpoint.
type Client struct {
	vc   *vim25.Client
	sm   *session.Manager
	keep *keepalive.HandlerSOAP
	// userFile and secretFile are the paths of the credential files; their
	// content is read at every sign-in and dropped after it.
	userFile   string
	secretFile string
}

var (
	_ source.Control = (*Client)(nil)
	_ reader.Tracker = (*Client)(nil)
)

const (
	// sha1Pairs and sha256Pairs are the hexadecimal pairs of a SHA-1 and of a
	// SHA-256 thumbprint.
	sha1Pairs   = 20
	sha256Pairs = 32
)

// ValidThumbprint checks the form of a certificate thumbprint: the 20 bytes of
// a SHA-1 or the 32 bytes of a SHA-256 digest as hexadecimal pairs separated
// by colons, in either case.
func ValidThumbprint(thumbprint string) error {
	pairs := strings.Split(strings.TrimSpace(thumbprint), ":")
	bad := fmt.Errorf("vsphere: the thumbprint %q is not %d (SHA-1) or %d (SHA-256) hexadecimal pairs separated by colons", thumbprint, sha1Pairs, sha256Pairs)
	if len(pairs) != sha1Pairs && len(pairs) != sha256Pairs {
		return bad
	}
	for _, p := range pairs {
		if _, err := hex.DecodeString(p); err != nil || len(p) != 2 {
			return bad
		}
	}
	return nil
}

// thumbprintOf returns the thumbprint of cert by the digest of tp: SHA-256
// for 32 pairs, SHA-1 for 20.
func thumbprintOf(cert *x509.Certificate, tp string) string {
	if strings.Count(tp, ":") == sha256Pairs-1 {
		return soap.ThumbprintSHA256(cert)
	}
	return soap.ThumbprintSHA1(cert)
}

// New connects to the SDK endpoint at rawURL and signs in. thumbprint is the
// SHA-1 or SHA-256 thumbprint of the endpoint certificate, colon-separated
// pairs in either case; caBundle is optional PEM text of the CAs to trust.
// User information in rawURL is ignored: the credentials come from the two
// files.
func New(ctx context.Context, rawURL, thumbprint, caBundle, usernameFile, passwordFile string) (*Client, error) {
	u, err := soap.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("vsphere: parse url: %w", err)
	}
	if u == nil {
		return nil, errors.New("vsphere: empty url")
	}
	u.User = nil
	if err := ValidThumbprint(thumbprint); err != nil {
		return nil, err
	}
	tp := strings.ToUpper(strings.TrimSpace(thumbprint))

	cfg, err := tlsConfig(tp, caBundle)
	if err != nil {
		return nil, err
	}
	sc := soap.NewClient(u, false)
	sc.SetThumbprint(u.Host, tp)
	t := sc.DefaultTransport()
	// Through a proxy net/http makes its own TLS handshake past the dialer;
	// the endpoint is reached directly, and cfg checks every handshake.
	t.Proxy = nil
	t.TLSClientConfig = cfg
	t.DialTLSContext = pinDial(t.DialTLSContext, tp)

	vc, err := vim25.NewClient(ctx, sc)
	if err != nil {
		return nil, fmt.Errorf("vsphere: connect to %s: %w", u.Host, err)
	}
	c := &Client{vc: vc, userFile: usernameFile, secretFile: passwordFile}
	c.keep = keepalive.NewHandlerSOAP(sc, keepAliveIdle, c.keepAlive)
	vc.RoundTripper = c.keep
	c.sm = session.NewManager(vc)
	if err := c.signIn(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// tlsConfig trusts the CAs of caBundle (the system pool when it is empty) and
// checks the thumbprint in every handshake made with it.
func tlsConfig(tp, caBundle string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, VerifyConnection: func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 || thumbprintOf(cs.PeerCertificates[0], tp) != tp {
			return fmt.Errorf("%w: %s", ErrThumbprintMismatch, cs.ServerName)
		}
		return nil
	}}
	if strings.TrimSpace(caBundle) != "" {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM([]byte(caBundle)) {
			return nil, errors.New("vsphere: the CA bundle holds no certificate")
		}
	}
	return cfg, nil
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// pinDial wraps the SDK dialer: the SDK checks the thumbprint only for a
// certificate it does not trust; the wrapper checks it on every connection.
func pinDial(next dialFunc, tp string) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if next == nil {
			return nil, errors.New("vsphere: no TLS dialer")
		}
		conn, err := next(ctx, network, addr)
		if err != nil {
			if strings.Contains(err.Error(), "thumbprint does not match") {
				return nil, fmt.Errorf("%w: %s", ErrThumbprintMismatch, addr)
			}
			return nil, err
		}
		tc, ok := conn.(*tls.Conn)
		if !ok {
			cerr := conn.Close()
			return nil, errors.Join(fmt.Errorf("vsphere: %s is not a TLS connection", addr), cerr)
		}
		peers := tc.ConnectionState().PeerCertificates
		if len(peers) == 0 || thumbprintOf(peers[0], tp) != tp {
			cerr := conn.Close()
			return nil, errors.Join(fmt.Errorf("%w: %s", ErrThumbprintMismatch, addr), cerr)
		}
		return conn, nil
	}
}

// signIn reads both credential files and opens a session.
func (c *Client) signIn(ctx context.Context) error {
	user, err := readLine(c.userFile)
	if err != nil {
		return err
	}
	secret, err := readLine(c.secretFile)
	if err != nil {
		return err
	}
	who := url.UserPassword(user, secret)
	if err := c.sm.Login(ctx, who); err != nil {
		return fmt.Errorf("vsphere: sign in as %s: %w", user, err)
	}
	return nil
}

// readLine returns the content of a credential file without the line end.
func readLine(path string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("vsphere: read credential file: %w", err)
	}
	s := strings.TrimRight(string(b), "\r\n")
	if s == "" {
		return "", fmt.Errorf("vsphere: credential file %s is empty", path)
	}
	return s, nil
}

// keepAlive is the keep-alive handler's check: reading the session keeps it
// from expiring while idle. It never signs in, every call does that through
// session: a sign-in inside the handler can deadlock with Close.
func (c *Client) keepAlive() error {
	ctx, cancel := context.WithTimeout(context.Background(), keepAliveTimeout)
	defer cancel()
	_, _ = c.sm.UserSession(ctx)
	return nil
}

// session makes sure the client has a session, signing in again when the
// endpoint ended it.
func (c *Client) session(ctx context.Context) error {
	s, err := c.sm.UserSession(ctx)
	if err != nil {
		return fmt.Errorf("vsphere: read session: %w", err)
	}
	if s == nil {
		return c.signIn(ctx)
	}
	return nil
}

// Close ends the session and stops the keep-alive handler.
func (c *Client) Close(ctx context.Context) error {
	err := c.sm.Logout(ctx)
	c.keep.Stop()
	if err != nil {
		return fmt.Errorf("vsphere: end session: %w", err)
	}
	return nil
}

// Ping makes sure the session is open and returns the product name and the
// unique identifier of the endpoint.
func (c *Client) Ping(ctx context.Context) (string, string, error) {
	if err := c.session(ctx); err != nil {
		return "", "", err
	}
	about := c.vc.ServiceContent.About
	product := about.FullName
	if product == "" {
		product = about.Name
	}
	return product, about.InstanceUuid, nil
}

func vmRef(id string) types.ManagedObjectReference {
	return types.ManagedObjectReference{Type: "VirtualMachine", Value: id}
}

func isNotFound(err error) bool {
	return err != nil && fault.Is(err, &types.ManagedObjectNotFound{})
}
