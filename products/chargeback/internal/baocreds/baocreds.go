// Package baocreds gives the billing engine its database users from the
// database engine of OpenBao (SEC-300). It logs in with the pod's projected
// service-account token (auth role workload, audience openbao), reads a user
// at db/creds/<DBRole>, and hands database/sql a connector that asks for the
// current user at every new connection. Nothing is written to disk and no
// other credential is ever tried.
//
// A user that OpenBao issues lives at most the lease (VALID UNTIL in the
// database), and OpenBao drops it earlier, when the login token that read it
// ends (spike SEC-280, docs/ledger/plan/spikes/SEC-280.md, point 4). So a
// Source fetches a new user at RenewAt of the shorter of the two, keeps the
// current one while a fetch fails and it has a minute left (OpenBao cannot
// drop a user while it cannot be reached), and fetches again when the
// database refuses a login.
//
// OpenBao's listener speaks TLS (SEC-330): an https address is dialled with
// the listener CA read from Config.CAFile (the ConfigMap openbao-listener-ca
// mounted at /etc/openbao-listener-ca), never with the system roots and never
// without verification.
package baocreds

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
)

// The defaults of Config.
const (
	DefaultRole     = "workload"
	DefaultAudience = "openbao"
	DefaultJWTFile  = "/var/run/secrets/openova-token/token"
	DefaultAuthPath = "kubernetes"
	DefaultRenewAt  = 0.5
	DefaultCAFile   = "/etc/openbao-listener-ca/ca.crt"
)

// MinValid is the least time a user must have left before its lease ends for
// Current to hand it out.
const MinValid = time.Minute

// retryEvery is the least pause between two failed fetches.
const retryEvery = 5 * time.Second

// Config says where the credentials come from.
type Config struct {
	Address   string  // OpenBao address; default from env OPENBAO_ADDR
	Role      string  // auth role; default "workload"
	Audience  string  // token audience; default "openbao"
	TokenPath string  // projected token file; default /var/run/secrets/openova-token/token
	DBRole    string  // required: <ns>.<sa>.<database>.<mode>
	RenewAt   float64 // fraction of lifetime at which to renew; default 0.5
	AuthPath  string  // the Kubernetes auth mount; default "kubernetes"
	// CAFile is the listener CA an https Address is verified with; default
	// from env OPENBAO_CA_FILE, then /etc/openbao-listener-ca/ca.crt.
	CAFile string
	// HTTP calls OpenBao; default a client with a 10 s timeout that trusts
	// CAFile alone for an https Address.
	HTTP *http.Client

	now func() time.Time // tests
}

// Credentials are one database user.
type Credentials struct {
	Username string
	Password string
	Expires  time.Time // the end of its lease: the user's VALID UNTIL
}

// held is one login token and when it ends.
type held struct {
	token string
	ends  time.Time
}

// Source hands out the current user of one database role.
type Source struct {
	cfg  Config
	http *http.Client
	now  func() time.Time

	mu        sync.Mutex
	cur       Credentials
	life      time.Duration // the shorter of the lease and the login token of cur
	refreshAt time.Time     // when cur is replaced
	retryAt   time.Time     // no fetch before this, after a failed one
	lastErr   error         // why that fetch failed
	tokens    []held        // the login tokens that read a user and have not ended
	closed    bool
}

var dbRoleName = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+){3}$`)

// New logs in and fetches the first credentials. It fails if OpenBao is unreachable.
func New(ctx context.Context, cfg Config) (*Source, error) {
	if cfg.Address == "" {
		cfg.Address = os.Getenv("OPENBAO_ADDR")
	}
	cfg.Address = strings.TrimRight(cfg.Address, "/")
	if cfg.Role == "" {
		cfg.Role = DefaultRole
	}
	if cfg.Audience == "" {
		cfg.Audience = DefaultAudience
	}
	if cfg.TokenPath == "" {
		cfg.TokenPath = DefaultJWTFile
	}
	if cfg.AuthPath == "" {
		cfg.AuthPath = DefaultAuthPath
	}
	if cfg.RenewAt == 0 {
		cfg.RenewAt = DefaultRenewAt
	}
	if cfg.CAFile == "" {
		cfg.CAFile = os.Getenv("OPENBAO_CA_FILE")
	}
	if cfg.CAFile == "" {
		cfg.CAFile = DefaultCAFile
	}
	switch {
	case cfg.Address == "":
		return nil, errors.New("baocreds: no OpenBao address: set Config.Address or OPENBAO_ADDR")
	case !dbRoleName.MatchString(cfg.DBRole):
		return nil, fmt.Errorf("baocreds: database role %q is not <namespace>.<service account>.<database>.<mode>", cfg.DBRole)
	case cfg.RenewAt <= 0 || cfg.RenewAt >= 1:
		return nil, fmt.Errorf("baocreds: RenewAt %v is not between 0 and 1", cfg.RenewAt)
	}
	s := &Source{cfg: cfg, http: cfg.HTTP, now: cfg.now}
	if s.http == nil {
		c, err := httpClient(cfg.Address, cfg.CAFile)
		if err != nil {
			return nil, err
		}
		s.http = c
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fetch(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// httpClient is the client of an address: an https address trusts the CA in
// caFile alone and fails when that file holds no certificate; a plain one
// (the both-clients-plain stage of the listener) reads no CA.
func httpClient(address, caFile string) (*http.Client, error) {
	c := &http.Client{Timeout: 10 * time.Second}
	if !strings.HasPrefix(address, "https://") {
		return c, nil
	}
	pem, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return nil, fmt.Errorf("baocreds: the OpenBao listener CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("baocreds: %s holds no PEM certificate", caFile)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	c.Transport = tr
	return c, nil
}

// Current returns credentials valid for at least one more minute, fetching new ones when needed.
func (s *Source) Current(ctx context.Context) (Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Credentials{}, errors.New("baocreds: the source is closed")
	}
	now := s.now()
	if now.Before(s.refreshAt) {
		return s.cur, nil
	}
	err := s.lastErr
	if !now.Before(s.retryAt) {
		err = s.fetch(ctx)
	}
	if err == nil {
		return s.cur, nil
	}
	if s.now().Add(MinValid).Before(s.cur.Expires) {
		return s.cur, nil
	}
	return Credentials{}, fmt.Errorf("baocreds: no credentials valid for one more minute: %w", err)
}

// renew fetches new credentials after the database refused a login as user.
// When another connection already replaced that user, it returns the new one.
func (s *Source) renew(ctx context.Context, user string) (Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Credentials{}, errors.New("baocreds: the source is closed")
	}
	if s.cur.Username != user {
		return s.cur, nil
	}
	if s.now().Before(s.retryAt) {
		return Credentials{}, fmt.Errorf("baocreds: the database refused %s and the last fetch failed: %w", user, s.lastErr)
	}
	if err := s.fetch(ctx); err != nil {
		return Credentials{}, err
	}
	return s.cur, nil
}

// ConnLifetime is the longest a connection may stay open so that the pool
// closes it before OpenBao drops its user: a connection is opened before its
// user is replaced, at RenewAt of the user's life, and the user ends at the
// end of that life. Never less than a minute.
func (s *Source) ConnLifetime() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(time.Duration(float64(s.life)*(1-s.cfg.RenewAt)), time.Minute)
}

// Close stops renewal and revokes the current lease: it revokes every login
// token that read a user, which revokes the leases they read, so OpenBao
// ends the users' sessions and drops them. Current fails after Close.
func (s *Source) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	for _, h := range s.tokens {
		if !s.now().Before(h.ends) {
			continue
		}
		if _, err := s.call(ctx, http.MethodPost, "auth/token/revoke-self", h.token, nil, nil); err != nil {
			errs = append(errs, err)
		}
	}
	s.tokens = nil
	s.cur = Credentials{}
	return errors.Join(errs...)
}

// fetch logs in and reads a new user; s.mu is held. On failure the current
// user stays and no fetch is tried for retryEvery.
func (s *Source) fetch(ctx context.Context) error {
	err := s.fetchOnce(ctx)
	if err != nil {
		s.retryAt, s.lastErr = s.now().Add(retryEvery), err
	}
	return err
}

func (s *Source) fetchOnce(ctx context.Context) error {
	jwt, err := s.readToken()
	if err != nil {
		return err
	}
	at := s.now()
	var login struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int64  `json:"lease_duration"`
		} `json:"auth"`
	}
	body, _ := json.Marshal(map[string]string{"role": s.cfg.Role, "jwt": jwt})
	if _, err := s.call(ctx, http.MethodPost, "auth/"+s.cfg.AuthPath+"/login", "", body, &login); err != nil {
		return err
	}
	token := login.Auth.ClientToken
	if token == "" {
		return fmt.Errorf("baocreds: the login as role %s returned no token", s.cfg.Role)
	}
	tokenLife := time.Duration(login.Auth.LeaseDuration) * time.Second
	var creds struct {
		LeaseDuration int64 `json:"lease_duration"`
		Data          struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"data"`
	}
	if _, err := s.call(ctx, http.MethodGet, "db/creds/"+s.cfg.DBRole, token, nil, &creds); err != nil {
		s.revoke(ctx, token)
		return err
	}
	lease := time.Duration(creds.LeaseDuration) * time.Second
	if creds.Data.Username == "" || creds.Data.Password == "" || lease <= 0 {
		s.revoke(ctx, token)
		return fmt.Errorf("baocreds: db/creds/%s returned no user, no password or no lease", s.cfg.DBRole)
	}
	life := lease
	if tokenLife > 0 && tokenLife < life {
		life = tokenLife
	}
	s.cur = Credentials{Username: creds.Data.Username, Password: creds.Data.Password, Expires: at.Add(lease)}
	s.life = life
	s.refreshAt = at.Add(time.Duration(float64(life) * s.cfg.RenewAt))
	s.retryAt, s.lastErr = time.Time{}, nil
	ends := at.Add(life)
	if tokenLife > 0 {
		ends = at.Add(tokenLife)
	}
	now := s.now()
	s.tokens = slices.DeleteFunc(s.tokens, func(h held) bool { return !now.Before(h.ends) })
	s.tokens = append(s.tokens, held{token: token, ends: ends})
	return nil
}

// revoke ends a token whose read failed; its error does not matter.
func (s *Source) revoke(ctx context.Context, token string) {
	_, _ = s.call(ctx, http.MethodPost, "auth/token/revoke-self", token, nil, nil)
}

// readToken reads the projected token at every login (the kubelet rotates
// it) and checks that it is meant for Config.Audience.
func (s *Source) readToken() (string, error) {
	b, err := os.ReadFile(s.cfg.TokenPath)
	if err != nil {
		return "", fmt.Errorf("baocreds: the service-account token: %w", err)
	}
	jwt := strings.TrimSpace(string(b))
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("baocreds: %s does not hold a JSON web token", s.cfg.TokenPath)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("baocreds: the token at %s has no readable claims", s.cfg.TokenPath)
	}
	var claims struct {
		Aud json.RawMessage `json:"aud"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("baocreds: the token at %s has no readable claims", s.cfg.TokenPath)
	}
	var auds []string
	if err := json.Unmarshal(claims.Aud, &auds); err != nil {
		var one string
		if json.Unmarshal(claims.Aud, &one) == nil {
			auds = []string{one}
		}
	}
	if !slices.Contains(auds, s.cfg.Audience) {
		return "", fmt.Errorf("baocreds: the token at %s is for audience %v, not %q", s.cfg.TokenPath, auds, s.cfg.Audience)
	}
	return jwt, nil
}

// call sends one request to OpenBao and decodes the answer into out. An
// error names the path, the status and OpenBao's errors, never a value sent.
func (s *Source) call(ctx context.Context, method, path, token string, body []byte, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.Address+"/v1/"+path, rd)
	if err != nil {
		return 0, fmt.Errorf("baocreds: %s %s: %w", method, path, err)
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, fmt.Errorf("baocreds: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(b, &e)
		return resp.StatusCode, fmt.Errorf("baocreds: %s %s: HTTP %d %s", method, path, resp.StatusCode, strings.Join(e.Errors, "; "))
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, fmt.Errorf("baocreds: %s %s: the answer is not JSON", method, path)
		}
	}
	return resp.StatusCode, nil
}

// Connector returns a database/sql connector that asks Current for every new connection.
// The address names the server and the database and carries no credential: a
// postgres:// or postgresql:// URL with no user, no password and no user,
// password or passfile parameter.
func (s *Source) Connector(dsnWithoutCredentials string) (driver.Connector, error) {
	u, err := url.Parse(dsnWithoutCredentials)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return nil, errors.New("baocreds: the database address is not a postgres:// URL with a host")
	}
	if u.User != nil {
		return nil, errors.New("baocreds: the database address carries a user or a password: the user comes from OpenBao only")
	}
	for k := range u.Query() {
		if k == "user" || k == "password" || k == "passfile" {
			return nil, fmt.Errorf("baocreds: the database address sets %s: the user comes from OpenBao only", k)
		}
	}
	base, err := pq.ParseURL(dsnWithoutCredentials)
	if err != nil {
		return nil, fmt.Errorf("baocreds: the database address: %w", err)
	}
	return &connector{src: s, base: base, open: openPQ}, nil
}

// openPQ opens one lib/pq connection.
func openPQ(ctx context.Context, dsn string) (driver.Conn, error) {
	c, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(ctx)
}

type connector struct {
	src  *Source
	base string // the address as lib/pq key=value pairs
	open func(ctx context.Context, dsn string) (driver.Conn, error)
}

// Connect opens a connection as the current user; when the database refuses
// that login it fetches a new user and tries once more.
func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	creds, err := c.src.Current(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := c.open(ctx, c.dsn(creds))
	if err == nil || !refused(err) {
		return conn, err
	}
	next, rerr := c.src.renew(ctx, creds.Username)
	if rerr != nil {
		return nil, errors.Join(err, rerr)
	}
	return c.open(ctx, c.dsn(next))
}

func (c *connector) Driver() driver.Driver { return &pq.Driver{} }

// dsn is the address with the user and the password as quoted key=value pairs.
func (c *connector) dsn(creds Credentials) string {
	return c.base + " user=" + quote(creds.Username) + " password=" + quote(creds.Password)
}

func quote(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// refused reports whether the server refused the login: SQLSTATE 28P01
// (invalid_password) or 28000 (invalid_authorization_specification).
func refused(err error) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && (pe.Code == "28P01" || pe.Code == "28000")
}
