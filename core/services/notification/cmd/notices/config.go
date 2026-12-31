package main

import (
	"errors"
	"fmt"
	netmail "net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/channel/mail"
	"github.com/openova-io/openova/core/services/notification/internal/channel/parent"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
)

// The ways a notice leaves this Sovereign.
const (
	modeOwn    = "own"    // through this Sovereign's own mail server
	modeParent = "parent" // through the notification service of the parent
)

// config is everything the command reads from its environment. A credential is
// named by the path of its mounted file, never by its value.
type config struct {
	ListenAddr  string
	Mode        string
	Database    databaseConfig
	EventSource string
	KeyDir      string
	NATSURL     string
	Valkey      valkeyConfig
	Audience    string // of the tokens of this Sovereign's own callers
	Caller      caller.Config
	Limits      quota.Limits
	Mail        mail.Config
	Parent      parent.Config
	ReportAddr  string   // where the mail server hands on delivery reports; empty: nowhere
	Reserved    []string // domains that no product may send from
}

// databaseConfig is the address of the database and, apart from it, the folder
// of the login's files.
type databaseConfig struct {
	URL            string
	CredentialsDir string // empty: the address carries the login
}

type valkeyConfig struct {
	Addr         string
	Username     string
	PasswordFile string
}

// loadConfig reads the settings and names every wrong one at once. An error
// carries the name of a setting, never its value: a database URL holds a
// password.
func loadConfig(getenv func(string) string) (config, error) {
	r := reader{getenv: getenv}
	c := config{
		ListenAddr: r.or("NOTIFICATION_LISTEN_ADDR", ":8080"),
		Mode:       r.need("NOTIFICATION_MODE"),
		Database: databaseConfig{
			URL:            r.need("NOTIFICATION_DATABASE_URL"),
			CredentialsDir: r.or("NOTIFICATION_DATABASE_CREDENTIALS_DIR", ""),
		},
		EventSource: r.or("NOTIFICATION_EVENT_SOURCE", ""),
		KeyDir:      r.need("NOTIFICATION_KEYS_DIR"),
		NATSURL:     r.need("NOTIFICATION_NATS_URL"),
		Valkey: valkeyConfig{
			Addr:         r.need("NOTIFICATION_VALKEY_ADDR"),
			Username:     r.or("NOTIFICATION_VALKEY_USERNAME", ""),
			PasswordFile: r.or("NOTIFICATION_VALKEY_PASSWORD_FILE", ""),
		},
		Audience: r.or("NOTIFICATION_TOKEN_AUDIENCE", "notification"),
		Caller: caller.Config{
			AdminSubjects: r.list("NOTIFICATION_ADMIN_SUBJECTS"),
			OfferOutside:  r.flag("NOTIFICATION_OFFER_OUTSIDE"),
		},
		Limits: quota.Limits{
			Notices:     r.rate("NOTIFICATION_QUOTA_NOTICES", quota.Rate{Burst: 120, Every: time.Second}),
			Credentials: r.rate("NOTIFICATION_QUOTA_CREDENTIALS", quota.Rate{Burst: 60, Every: 2 * time.Second}),
			Recipient:   r.rate("NOTIFICATION_QUOTA_RECIPIENT", quota.Rate{Burst: 5, Every: time.Minute}),
			Local:       r.rate("NOTIFICATION_QUOTA_LOCAL", quota.Rate{Burst: 20, Every: 5 * time.Second}),
		},
	}
	c.Reserved = r.list("NOTIFICATION_RESERVED_DOMAINS")
	switch c.Mode {
	case modeOwn:
		// Without a mail server the service starts all the same: it has no
		// channel then, and says so to the caller of each notice.
		if host := r.or("NOTIFICATION_MAIL_HOST", ""); host != "" {
			c.Mail = mail.Config{
				Host:         host,
				Port:         r.or("NOTIFICATION_MAIL_PORT", "587"),
				From:         r.sender("NOTIFICATION_MAIL_FROM"),
				BounceDomain: r.or("NOTIFICATION_MAIL_BOUNCE_DOMAIN", ""),
				UserFile:     r.need("NOTIFICATION_MAIL_USER_FILE"),
				PasswordFile: r.need("NOTIFICATION_MAIL_PASSWORD_FILE"),
			}
			c.ReportAddr = r.or("NOTIFICATION_REPORT_ADDR", "")
			if c.ReportAddr != "" && c.Mail.BounceDomain == "" {
				r.wrong("NOTIFICATION_REPORT_ADDR needs NOTIFICATION_MAIL_BOUNCE_DOMAIN")
			}
			c.Reserved = append(c.Reserved, c.Mail.Domains()...)
		}
	case modeParent:
		c.Parent = parent.Config{
			BaseURL:   r.https("NOTIFICATION_PARENT_URL"),
			TokenFile: r.need("NOTIFICATION_PARENT_TOKEN_FILE"),
		}
		// A Sovereign that itself sends through a parent serves no child.
		c.Caller.OfferOutside = false
	case "":
	default:
		r.wrong("NOTIFICATION_MODE must be %s or %s", modeOwn, modeParent)
	}
	if c.Caller.OfferOutside {
		c.Caller.PublicURL = r.https("NOTIFICATION_PUBLIC_URL")
	}
	return c, errors.Join(r.errs...)
}

type reader struct {
	getenv func(string) string
	errs   []error
}

func (r *reader) wrong(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

func (r *reader) or(name, otherwise string) string {
	if v := strings.TrimSpace(r.getenv(name)); v != "" {
		return v
	}
	return otherwise
}

func (r *reader) need(name string) string {
	v := r.or(name, "")
	if v == "" {
		r.wrong("%s is not set", name)
	}
	return v
}

// sender reads a bare address or "Name <address>".
func (r *reader) sender(name string) netmail.Address {
	v := r.need(name)
	if v == "" {
		return netmail.Address{}
	}
	from, err := mail.ParseSender(v)
	if err != nil {
		r.wrong(`%s must be an address or "Name <address>"`, name)
	}
	return from
}

func (r *reader) list(name string) []string {
	return strings.FieldsFunc(r.or(name, ""), func(c rune) bool { return c == ',' || c == ' ' })
}

func (r *reader) flag(name string) bool {
	v, err := strconv.ParseBool(r.or(name, "false"))
	if err != nil {
		r.wrong("%s must be true or false", name)
	}
	return v
}

// https reads the address of a service outside this cluster: no user, no query,
// and no slash at the end, because paths are appended to it.
func (r *reader) https(name string) string {
	v := r.need(name)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		r.wrong("%s must be an https address without a user, a query or a fragment", name)
		return ""
	}
	return strings.TrimRight(v, "/")
}

// rate reads "<burst>,<time for one more>", for example "60,2s".
func (r *reader) rate(name string, otherwise quota.Rate) quota.Rate {
	v := r.or(name, "")
	if v == "" {
		return otherwise
	}
	first, second, _ := strings.Cut(v, ",")
	burst, errBurst := strconv.Atoi(strings.TrimSpace(first))
	every, errEvery := time.ParseDuration(strings.TrimSpace(second))
	if errBurst != nil || errEvery != nil || burst < 1 || every <= 0 {
		r.wrong(`%s must look like "60,2s"`, name)
		return otherwise
	}
	return quota.Rate{Burst: burst, Every: every}
}
