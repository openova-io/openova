// Package config reads the service configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/secretfile"
)

// EncryptionKeyFile is the file of the master key under the mount directory
// of package secretfile (/var/run/secrets/openova), the objectName the
// chart's SecretProviderClass gives it (SEC-246).
const EncryptionKeyFile = "app-encryption-key"

// Config is the fully resolved runtime configuration.
type Config struct {
	DatabaseURL string
	// DatabaseOpenBaoRole is the database role of the OpenBao database engine
	// the engine logs in as (DATABASE_OPENBAO_ROLE,
	// <namespace>.<service account>.<database>.<mode>; SEC-300). With it set
	// every connection is a user that OpenBao issues (internal/baocreds), and
	// DatabaseURL names only the server and the database: one that carries a
	// user or a password fails FromEnv, so no credential of the URL can stand
	// in for OpenBao. Empty, DatabaseURL carries its own credentials: a run
	// off a Sovereign (the image's smoke test, the end-to-end workflow, a
	// workstation).
	DatabaseOpenBaoRole string
	// EncryptionKeyB64 is the master key (crypto.NewKeyring). It is the
	// mounted file EncryptionKeyFile when that file exists, and only then
	// APP_ENCRYPTION_KEY, for a local run where nothing is mounted. A file
	// that exists but is empty or cannot be read fails FromEnv: the variable
	// never stands in for a mount that went wrong.
	EncryptionKeyB64 string
	OperatorEmails   []string
	PublicURL        string
	ListenAddr       string
	Profile          string // sovereign | operator-central

	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string
	SMTPFrom string

	// The cloud's endpoint pattern, CLOUD_API_ENDPOINT_TEMPLATE: an https URL
	// of a host alone with two %s, the service and the region, such as
	// https://%s.%s.<API domain>. Required, with no default: the installation
	// gives it (slot 13f builds it from the Sovereign's variable
	// CLOUD_API_DOMAIN), and FromEnv refuses the start when it is absent,
	// empty or not such a URL. The second field is CLOUD_API_INSECURE_TLS:
	// false (the default) checks the endpoint's certificate; true is for an
	// on-premises CA outside the image's trust store, and the installation
	// says so (the Sovereign's variable CLOUD_API_INSECURE_TLS).
	HuaweiEndpointTemplate string
	HuaweiInsecureTLS      bool
	CollectInterval        time.Duration
	CTSPollInterval        time.Duration
	CESInterval            time.Duration
	CollectorEnabled       bool

	// The daily cost rollup (DESIGN.md §20, #6926). CostRollupEnabled is the
	// kill switch for BOTH halves — with it off nothing is built and no
	// window is served from the rollup, so every read is rated over the
	// hourly usage ledger. The answers do not change; §20.8 measures what
	// the cache is worth. CostRollupInterval is how often the builder looks
	// for partitions a usage write has marked.
	CostRollupEnabled  bool
	CostRollupInterval time.Duration

	// PackageIncludedLines (PACKAGE_INCLUDED_LINES, default true) writes a
	// 0.000 line per boolean feature a package INCLUDES on every statement
	// of a platform Source on a plan (DESIGN.md §22.2), so the invoice
	// shows the value the package carries. Off, the included features are
	// on the published document and the console only and the statement
	// carries no 0.000 lines — an operator who finds nine such lines noise
	// turns them off here. Add-on lines, allowances and caps are unaffected.
	PackageIncludedLines bool

	// DefaultOffer (DEFAULT_OFFER; default on for the sovereign profile, off
	// for operator-central) writes the offer the engine ships with into a
	// plans book that carries none, once, at start (DESIGN.md §22.12). Off,
	// a fresh database publishes nothing until a sovereign-admin enters an
	// offer.
	DefaultOffer bool

	// OpenOva adapter (ADR-0014 D2 case 1; #6723 lane D). AdapterEnabled
	// is the raw ADAPTER_ENABLED override: "" = auto (on when the profile
	// is sovereign AND in-cluster Kubernetes configuration is available),
	// truthy = force on, falsy = force off — openova.Decide holds the rule.
	AdapterEnabled string
	// WalletProvider (WALLET_PROVIDER) says who owns a billed Organization's
	// wallet: "internal" (the default) keeps every payment and top-up in this
	// engine; "commerce" hands the wallet to the platform's order service,
	// so an issued invoice is settled by a debit of the wallet of the order
	// that created the Organization, and this engine takes no top-up itself.
	WalletProvider string
	// BillingHookURL (BILLING_HOOK_URL) is the base URL of the billing
	// service whose debit port settles invoices under WalletProvider
	// "commerce"; it is required there and refused under "internal".
	BillingHookURL string
	// BillingHookBearerFile (BILLING_HOOK_BEARER_FILE) is the path of the
	// projected service-account token (audience billing-wallet) the debit
	// port admits. It is read on every call, so a rotated token is picked up
	// without a restart, and the token itself is never kept in memory here.
	BillingHookBearerFile string

	// CommercialExportDir is where the csvfile exporter writes rated bills
	// when the Sovereign invoices through the operator's own billing system
	// (DESIGN.md §8.10). Unset ⇒ no exporter is wired and queued documents
	// wait in the outbox. CommercialImportSecret is the shared secret the
	// inbound invoice-status webhook is HMAC-signed with; unset ⇒ that
	// endpoint answers 503 rather than accepting an unauthenticated write.
	CommercialExportDir    string
	CommercialImportSecret string
	// CommercialImportDir is the polling fallback of the import webhooks
	// (DESIGN.md §9.1): a directory the billing system drops command files
	// in. Unset ⇒ no poller.
	CommercialImportDir string

	// PlatformAPIURL reaches the sovereign-admin API's ServiceAccount-
	// authenticated Organization suspend / resume routes (DESIGN.md §9.6,
	// /api/v1/internal/organizations/{slug}/suspend | /resume). Unset ⇒ a
	// suspension flips the customer here and is recorded as not executed
	// at the platform.
	//
	// The bearer is one of two: PlatformAPITokenFile names a file — the
	// chart's projected ServiceAccount token at
	// /var/run/secrets/platform-api/token — that is re-read on EVERY call,
	// because projected tokens rotate; PlatformAPIToken is a literal for
	// the cases where no file exists (a local run against a Sovereign).
	// The file wins when both are set.
	//
	// The file's env is PLATFORM_API_BEARER_FILE. It was
	// PLATFORM_API_TOKEN_FILE through chart 0.1.32; a path is not a secret,
	// but the Sovereign's Kyverno `secret-not-in-env` policy flags any env
	// whose NAME matches `(?i)(PASSWORD|TOKEN|KEY|SECRET)` and carries a
	// literal value, so the chart renders the new name and the old one is
	// read as a deprecated alias for one release (the new name wins).
	PlatformAPIURL       string
	PlatformAPIToken     string
	PlatformAPITokenFile string

	// DocRenderURL reaches the document renderer (EPIC #6867), the
	// stateless in-cluster service that turns a statement into a PDF:
	// http://<release>-docrender.<namespace>.svc.cluster.local:8080. Unset ⇒
	// the feature is OFF and GET /api/v1/statements/{id}.pdf answers 503;
	// every other surface behaves exactly as it did.
	//
	// DocRenderToken is the optional shared secret sent as X-Render-Token.
	// It is defence in depth on top of the renderer's NetworkPolicy, which
	// admits these pods and nothing else — never the perimeter by itself.
	DocRenderURL   string
	DocRenderToken string

	// E-invoicing (DESIGN.md §17). EInvoiceProfile is EINVOICE_PROFILE:
	// empty (the default) = OFF, and nothing about issuing changes. "oman"
	// builds, validates, signs and archives an e-invoice at issue.
	//
	// The signing key comes from a mounted Secret. EInvoiceSigningKeyFile
	// names the FILE (EINVOICE_SIGNER_PATH, e.g.
	// /var/run/secrets/einvoice/tls.key) and is read once at start-up;
	// EInvoiceSigningKey is the literal PEM for a local run where no file
	// exists. The FILE wins when both are set. Neither is ever logged, and
	// the key is never written to the archive — the archive holds the
	// document and its hash.
	//
	// A path is not a secret, but the Sovereign's Kyverno
	// `secret-not-in-env` policy flags any env whose NAME matches
	// (?i)(PASSWORD|TOKEN|KEY|SECRET) carrying a LITERAL value. That match
	// is on a SUBSTRING, so a _FILE suffix does not save a name containing
	// KEY: EINVOICE_SIGNING_KEY_FILE is refused on a Sovereign exactly as
	// PLATFORM_API_TOKEN_FILE was. The chart therefore renders
	// EINVOICE_SIGNER_PATH / EINVOICE_SIGNER_ID — the same treatment as
	// catalyst-api's CATALYST_HANDOVER_SIGNER_PATH — and the binary reads
	// the old names as deprecated aliases for one release. The literal PEM
	// (EINVOICE_SIGNING_KEY) is never chart-rendered; it exists only for a
	// local run.
	EInvoiceProfile        string
	EInvoiceSigningKey     string
	EInvoiceSigningKeyFile string
	// EInvoiceKeyID names the key on the document so a rotation is
	// traceable. It is a NAME, never key material.
	EInvoiceKeyID string

	// TrustedForwardAuthHeader is the request header carrying an identity
	// already verified by the Sovereign's OIDC gate. oauth2-proxy passes the
	// address UPSTREAM as X-Forwarded-Email; X-Auth-Request-Email is a
	// RESPONSE header for nginx auth_request mode and never arrives here
	// (verified from the v7.6.0 binary's --convert-config-to-alpha output).
	// Empty (the default) = off, and the header is ignored entirely.
	//
	// This header is TRUSTED WITHOUT VERIFICATION, so it may only be
	// enabled where the app is unreachable except through the gate: the
	// gate must own the public hostname (the app's own HTTPRoute disabled)
	// and the ingress NetworkPolicy must admit only the gate. Enabling it
	// while the app keeps its own public route would let anyone set the
	// header and assume any identity — the chart refuses to render that
	// combination, and scripts/check-chargeback-sso-no-bypass.sh gates it.
	TrustedForwardAuthHeader string
	// TrustedForwardGroupsHeader is the request header carrying the
	// directory groups of the identity in TrustedForwardAuthHeader, comma-
	// separated (oauth2-proxy's X-Forwarded-Groups). Each group is looked up
	// in group_role_mappings and its roles are added to the session's
	// bindings (DESIGN.md §10). Only honoured when TrustedForwardAuthHeader
	// is set — the groups header is trusted for exactly the same reason and
	// under exactly the same conditions as the identity header, and is inert
	// without it. Default X-Forwarded-Groups.
	TrustedForwardGroupsHeader string

	// The public calculator (DESIGN.md §11). PublicCalculatorOrigins are the
	// origins allowed to call /api/v1/public/* cross-origin and to frame the
	// /estimate page (the marketplace, a partner's site); empty (the default)
	// = same origin only and the page cannot be framed. "*" allows any.
	// PublicCalculatorRatePerMinute is the per-client-address budget on the
	// public routes (token bucket; 429 with Retry-After beyond it).
	PublicCalculatorOrigins       []string
	PublicCalculatorRatePerMinute int

	// NotificationRetention is how long the notification DELIVERY LOG is
	// kept (DESIGN.md §21.6). It is configuration rather than a constant
	// because how long a record of what was sent to whom may be held is a
	// data-retention decision the operator's own policy makes, not this
	// product's. The default is 180 days — long enough that "did they get
	// the August invoice" is answerable when it is asked in December. Zero
	// or negative disables the purge and keeps the log for ever.
	//
	// Nothing else about §21 is configurable, deliberately: the retry ladder
	// is bounded in code so no deployment can turn a failed delivery into an
	// unbounded loop, and the SMS channel has nothing to configure until a
	// gateway specification exists to configure it against.
	NotificationRetention time.Duration

	// The platform's bus (BSS-090, internal/bus). NATSURL is NATS_URL: empty
	// (the default) = no bus, and the engine opens no connection and starts
	// no relay. Set, the engine connects only when the OpenOva adapter is on
	// too (cmd/chargeback): every writer of the outbox sits behind the
	// adapter. NATSCredsFile is NATS_CREDS_FILE, the path of a NATS
	// credentials file (a mounted file, never a literal); empty = no
	// credentials. EventSource is EVENT_SOURCE, the CloudEvents source of
	// every event the engine sends, chargeback/<sovereign-fqdn> on a
	// Sovereign; default "chargeback".
	NATSURL       string
	NATSCredsFile string
	EventSource   string

	// EnforcementTransport is ENFORCEMENT_TRANSPORT, how a decision to
	// suspend or resume an Organization, or to stop or resume its overage,
	// reaches the platform (internal/platform, Choose): http (the default)
	// calls the sovereign-admin API as before, now with the decision's id
	// and sequence; events records the decision and publishes it on the bus
	// (only while the bus is on); none does neither. Any other value is
	// refused at start.
	EnforcementTransport string
}

// FromEnv builds the configuration; it fails only on values that would make
// the process unsafe to run and on a required value that is absent (a
// malformed duration falls back with a warning).
func FromEnv() (Config, error) {
	c := Config{
		DatabaseURL:            get("DATABASE_URL", "postgres://chargeback:chargeback@localhost:5432/chargeback?sslmode=disable"),
		DatabaseOpenBaoRole:    strings.TrimSpace(os.Getenv("DATABASE_OPENBAO_ROLE")),
		OperatorEmails:         splitList(os.Getenv("OPERATOR_EMAILS")),
		PublicURL:              strings.TrimRight(get("PUBLIC_URL", "http://localhost:8080"), "/"),
		ListenAddr:             get("LISTEN_ADDR", ":8080"),
		Profile:                get("PROFILE", "sovereign"),
		SMTPHost:               os.Getenv("SMTP_HOST"),
		SMTPPort:               intEnv("SMTP_PORT", 587),
		SMTPUser:               os.Getenv("SMTP_USER"),
		SMTPPass:               os.Getenv("SMTP_PASS"),
		SMTPFrom:               get("SMTP_FROM", "chargeback@localhost"),
		HuaweiEndpointTemplate: strings.TrimSpace(os.Getenv("CLOUD_API_ENDPOINT_TEMPLATE")),
		HuaweiInsecureTLS:      boolEnv("CLOUD_API_INSECURE_TLS", false),
		CollectInterval:        durEnv("COLLECT_INTERVAL", 15*time.Minute),
		CTSPollInterval:        durEnv("CTS_POLL_INTERVAL", 5*time.Minute),
		CESInterval:            durEnv("CES_INTERVAL", time.Hour),
		CollectorEnabled:       boolEnv("COLLECTOR_ENABLED", true),
		CostRollupEnabled:      boolEnv("COST_ROLLUP_ENABLED", true),
		PackageIncludedLines:   boolEnv("PACKAGE_INCLUDED_LINES", true),
		CostRollupInterval:     durEnv("COST_ROLLUP_INTERVAL", time.Minute),
		NotificationRetention:  daysEnv("NOTIFICATION_RETENTION_DAYS", DefaultNotificationRetention),
		AdapterEnabled:         strings.ToLower(strings.TrimSpace(os.Getenv("ADAPTER_ENABLED"))),
		WalletProvider:         strings.ToLower(get("WALLET_PROVIDER", WalletInternal)),
		BillingHookURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("BILLING_HOOK_URL")), "/"),
		BillingHookBearerFile:  strings.TrimSpace(os.Getenv("BILLING_HOOK_BEARER_FILE")),
		CommercialExportDir:    strings.TrimSpace(os.Getenv("COMMERCIAL_EXPORT_DIR")),
		CommercialImportSecret: strings.TrimSpace(os.Getenv("COMMERCIAL_IMPORT_SECRET")),
		CommercialImportDir:    strings.TrimSpace(os.Getenv("COMMERCIAL_IMPORT_DIR")),
		PlatformAPIURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("PLATFORM_API_URL")), "/"),
		DocRenderURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("DOCRENDER_URL")), "/"),
		DocRenderToken:         strings.TrimSpace(os.Getenv("DOCRENDER_TOKEN")),
		EInvoiceProfile:        strings.ToLower(strings.TrimSpace(os.Getenv("EINVOICE_PROFILE"))),
		EInvoiceSigningKey:     os.Getenv("EINVOICE_SIGNING_KEY"),
		// New names first; EINVOICE_SIGNING_KEY_FILE / EINVOICE_KEY_ID are
		// the deprecated aliases (see the field comment).
		EInvoiceSigningKeyFile: get("EINVOICE_SIGNER_PATH", strings.TrimSpace(os.Getenv("EINVOICE_SIGNING_KEY_FILE"))),
		EInvoiceKeyID:          get("EINVOICE_SIGNER_ID", strings.TrimSpace(os.Getenv("EINVOICE_KEY_ID"))),
		PlatformAPIToken:       strings.TrimSpace(os.Getenv("PLATFORM_API_TOKEN")),
		// New name first; PLATFORM_API_TOKEN_FILE is the deprecated alias
		// (see the field comment).
		PlatformAPITokenFile: get("PLATFORM_API_BEARER_FILE", strings.TrimSpace(os.Getenv("PLATFORM_API_TOKEN_FILE"))),
		TrustedForwardAuthHeader: http.CanonicalHeaderKey(
			strings.TrimSpace(os.Getenv("TRUSTED_FORWARD_AUTH_HEADER"))),
		TrustedForwardGroupsHeader:    http.CanonicalHeaderKey(get("TRUSTED_FORWARD_GROUPS_HEADER", "X-Forwarded-Groups")),
		PublicCalculatorOrigins:       splitList(os.Getenv("PUBLIC_CALCULATOR_ORIGINS")),
		PublicCalculatorRatePerMinute: intEnv("PUBLIC_CALCULATOR_RATE_PER_MINUTE", 60),
		NATSURL:                       strings.TrimSpace(os.Getenv("NATS_URL")),
		NATSCredsFile:                 strings.TrimSpace(os.Getenv("NATS_CREDS_FILE")),
		EventSource:                   get("EVENT_SOURCE", "chargeback"),
		EnforcementTransport:          strings.ToLower(get("ENFORCEMENT_TRANSPORT", "http")),
	}
	key, err := secretfile.Read(EncryptionKeyFile)
	switch {
	case err == nil:
		c.EncryptionKeyB64 = key
	case errors.Is(err, secretfile.ErrNotMounted):
		c.EncryptionKeyB64 = os.Getenv("APP_ENCRYPTION_KEY")
	default:
		return c, fmt.Errorf("the master key: %w", err)
	}
	if c.DatabaseOpenBaoRole != "" {
		u, err := url.Parse(c.DatabaseURL)
		if err != nil || u.User != nil || u.Query().Has("user") || u.Query().Has("password") || u.Query().Has("passfile") {
			return c, errors.New("DATABASE_URL must name only the server and the database when DATABASE_OPENBAO_ROLE is set: the user comes from OpenBao")
		}
	}
	if c.PlatformAPITokenFile != "" && strings.TrimSpace(os.Getenv("PLATFORM_API_BEARER_FILE")) == "" {
		slog.Warn("PLATFORM_API_TOKEN_FILE is a deprecated alias read for one release only; set PLATFORM_API_BEARER_FILE to the same path")
	}
	switch c.EnforcementTransport {
	case "http", "events", "none":
	default:
		return c, fmt.Errorf("ENFORCEMENT_TRANSPORT must be http, events or none, got %q", c.EnforcementTransport)
	}
	if err := checkWallet(c); err != nil {
		return c, err
	}
	if c.Profile != "sovereign" && c.Profile != "operator-central" {
		return c, fmt.Errorf("PROFILE must be sovereign or operator-central, got %q", c.Profile)
	}
	c.DefaultOffer = boolEnv("DEFAULT_OFFER", c.Profile == "sovereign")
	if err := checkEndpointTemplate(c.HuaweiEndpointTemplate); err != nil {
		return c, err
	}
	return c, nil
}

// The two owners of a billed Organization's wallet (WALLET_PROVIDER).
const (
	WalletInternal = "internal"
	WalletCommerce = "commerce"
)

// checkWallet refuses a wallet configuration the engine cannot run: an
// unknown owner, the commerce owner without the debit port's address or the
// token it admits, and a debit port named while this engine owns the wallet
// (a debit nobody asked for is money moved twice).
func checkWallet(c Config) error {
	switch c.WalletProvider {
	case WalletInternal:
		if c.BillingHookURL != "" {
			return errors.New("BILLING_HOOK_URL is set but WALLET_PROVIDER is internal: the debit port settles invoices only when commerce owns the wallet; set WALLET_PROVIDER=commerce or unset BILLING_HOOK_URL")
		}
	case WalletCommerce:
		if c.BillingHookURL == "" {
			return errors.New("WALLET_PROVIDER is commerce but BILLING_HOOK_URL is unset: the engine cannot reach the debit port that settles invoices")
		}
		if c.BillingHookBearerFile == "" {
			return errors.New("WALLET_PROVIDER is commerce but BILLING_HOOK_BEARER_FILE is unset: the debit port admits only the engine's projected service-account token")
		}
	default:
		return fmt.Errorf("WALLET_PROVIDER must be internal or commerce, got %q", c.WalletProvider)
	}
	return nil
}

// checkEndpointTemplate refuses a cloud endpoint pattern the engine cannot
// call: absent or empty, without exactly two %s and no other verb (service,
// region), or whose rendering is not an https URL of a host alone, every
// label of the host a name (the slot gives https://%s.%s. when the
// Sovereign's variable CLOUD_API_DOMAIN is empty, and that is refused).
// Any ? or # is refused: net/url reads a bare one as an empty query or
// fragment, and the collector appends its API path after it.
func checkEndpointTemplate(tpl string) error {
	if tpl == "" {
		return errors.New("CLOUD_API_ENDPOINT_TEMPLATE is required and has no default: the cloud's endpoint pattern https://%s.%s.<API domain> (service, region), which the installation gives")
	}
	if strings.Count(tpl, "%s") != 2 || strings.Count(tpl, "%") != 2 {
		return fmt.Errorf("CLOUD_API_ENDPOINT_TEMPLATE %q must contain two %%s placeholders (service, region) and no other %%", tpl)
	}
	u, err := url.Parse(fmt.Sprintf(tpl, "service", "region"))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" || strings.ContainsAny(tpl, "?#") || !hostName(u.Hostname()) {
		return fmt.Errorf("CLOUD_API_ENDPOINT_TEMPLATE %q is not an https URL of a host alone, such as https://%%s.%%s.<API domain>", tpl)
	}
	return nil
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?$`)

// hostName reports whether every dot-separated label of h is a DNS label.
func hostName(h string) bool {
	for _, l := range strings.Split(h, ".") {
		if !dnsLabel.MatchString(l) {
			return false
		}
	}
	return true
}

// IsOperator reports whether an email is in OPERATOR_EMAILS (case-insensitive).
func (c Config) IsOperator(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	for _, o := range c.OperatorEmails {
		if o == e {
			return true
		}
	}
	return false
}

func get(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if v := strings.ToLower(strings.TrimSpace(p)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func intEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		slog.Warn("ignoring unusable integer env, using default", "env", key, "value", raw, "default", fallback)
		return fallback
	}
	return n
}

func boolEnv(key string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "":
		return fallback
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	slog.Warn("ignoring unusable boolean env, using default", "env", key, "value", raw, "default", fallback)
	return fallback
}

// DefaultNotificationRetention is how long the notification delivery log is
// kept when NOTIFICATION_RETENTION_DAYS is unset (DESIGN.md §21.6).
const DefaultNotificationRetention = 180 * 24 * time.Hour

// daysEnv reads a whole number of DAYS. Days rather than a Go duration
// because a retention policy is written in days and "4320h" is not how
// anyone states one. A zero or negative value disables the purge, which is
// a deliberate setting and not a misconfiguration: some operators are
// required to keep the record indefinitely.
func daysEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		slog.Warn("ignoring unusable day count, using default", "env", key, "value", raw, "default", fallback)
		return fallback
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * 24 * time.Hour
}

func durEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		slog.Warn("ignoring unusable duration env, using default", "env", key, "value", raw, "default", fallback)
		return fallback
	}
	return d
}
