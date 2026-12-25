package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	Port        string
	Mode        string
	DatabaseURL string
	EventSource string
	KeyDir      string
	NATSURL     string
	Valkey      valkeyConfig
	Audience    string // of the tokens of this Sovereign's own callers
	Caller      caller.Config
	Limits      quota.Limits
	Mail        mail.Config
	Parent      parent.Config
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
		Port:        r.or("PORT", "8080"),
		Mode:        r.need("NOTIFY_MODE"),
		DatabaseURL: r.database(),
		EventSource: r.or("EVENT_SOURCE", ""),
		KeyDir:      r.need("KEY_DIR"),
		NATSURL:     r.need("NATS_URL"),
		Valkey: valkeyConfig{
			Addr:         r.need("VALKEY_ADDR"),
			Username:     r.or("VALKEY_USERNAME", ""),
			PasswordFile: r.or("VALKEY_PASSWORD_FILE", ""),
		},
		Audience: r.or("TOKEN_AUDIENCE", "notification"),
		Caller: caller.Config{
			AdminSubjects: r.list("ADMIN_SUBJECTS"),
			OfferOutside:  r.flag("OFFER_OUTSIDE"),
		},
		Limits: quota.Limits{
			Notices:     r.rate("QUOTA_NOTICES", quota.Rate{Burst: 120, Every: time.Second}),
			Credentials: r.rate("QUOTA_CREDENTIALS", quota.Rate{Burst: 60, Every: 2 * time.Second}),
			Recipient:   r.rate("QUOTA_RECIPIENT", quota.Rate{Burst: 5, Every: time.Minute}),
			Local:       r.rate("QUOTA_LOCAL", quota.Rate{Burst: 20, Every: 5 * time.Second}),
		},
	}
	switch c.Mode {
	case modeOwn:
		c.Mail = mail.Config{
			Host:         r.need("SMTP_HOST"),
			Port:         r.or("SMTP_PORT", "587"),
			From:         r.need("SMTP_FROM"),
			BounceDomain: r.need("SMTP_BOUNCE_DOMAIN"),
			UserFile:     r.need("SMTP_USER_FILE"),
			PasswordFile: r.need("SMTP_PASSWORD_FILE"),
		}
	case modeParent:
		c.Parent = parent.Config{
			BaseURL:   r.https("ORIGIN_PARENT_NOTIFY_URL"),
			TokenFile: r.need("PARENT_TOKEN_FILE"),
		}
		// A Sovereign that itself sends through a parent serves no child.
		c.Caller.OfferOutside = false
	case "":
	default:
		r.wrong("NOTIFY_MODE must be %s or %s", modeOwn, modeParent)
	}
	if c.Caller.OfferOutside {
		c.Caller.PublicURL = r.https("PUBLIC_URL")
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

// database reads the address from its mounted file, or from the environment
// where no file is named.
func (r *reader) database() string {
	path := r.or("DATABASE_URL_FILE", "")
	if path == "" {
		v := r.or("DATABASE_URL", "")
		if v == "" {
			r.wrong("DATABASE_URL_FILE is not set")
		}
		return v
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		r.wrong("DATABASE_URL_FILE cannot be read: %w", err)
		return ""
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		r.wrong("DATABASE_URL_FILE is empty")
	}
	return v
}
