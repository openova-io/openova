// Package mailsettings is the one reader of where a Sovereign submits mail:
// host, port, sender address and the login of the submission account. The
// catalyst-api's sign-in sender submits with what Read returns, and the
// cutover's independence proof dials the same, so the proof can never pass on
// a path the sender does not take.
//
// A Sovereign whose variables document (ConfigMap flux-system/
// sovereign-variables, contract C5) says MAIL_MODE relay runs no mail server
// of its own: its mail goes to MAIL_RELAY_HOST:MAIL_RELAY_PORT as MAIL_FROM,
// with the login the relay issued for this Sovereign alone, the keys
// smtp-user and smtp-pass of catalyst-system/sovereign-mail-relay
// (RelayObject). A document whose MAIL_RELAY_SECRET names another object is
// refused: that object is never mounted, so its login could never be read.
// Otherwise the object catalyst-system/sovereign-smtp-credentials
// (ObjectName), which the setup Job of the Sovereign's own mail server writes,
// answers when it holds a host, a user and a password, and the caller's own
// settings answer when it does not.
//
// MAIL_MODE parent means the Sovereign submits no mail over SMTP at all: its
// sign-in codes go as notices to the notification service of its parent
// (ADR-0044). Read then says Parent and refuses with ErrParent, so that a
// reader that knows only SMTP sends nothing instead of falling back to a
// server that does not exist. Any other value than local, relay, none and
// parent is refused by name; it is never taken for local.
package mailsettings

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// Namespace holds both mail login objects.
	Namespace = "catalyst-system"
	// ObjectName is the object the setup Job of the Sovereign's own mail
	// server writes: keys smtp-host, smtp-port, smtp-from, smtp-user, smtp-pass.
	ObjectName = "sovereign-smtp-credentials"
	// RelayObject is the one relay login object the catalyst chart mounts.
	RelayObject = "sovereign-mail-relay"
	// RelayMount is where the catalyst chart mounts RelayObject's keys.
	RelayMount = "/var/run/secrets/mail-relay"

	// DefaultHost, DefaultPort and DefaultFrom are the catalyst-api's own
	// settings when its environment names none.
	DefaultHost = "stalwart-web.stalwart.svc.cluster.local"
	DefaultPort = "587"
	DefaultFrom = "noreply@openova.io"
)

// ErrParent is the refusal of every SMTP submission in MAIL_MODE parent. A
// sender that can speak to the parent's notification service asks for it with
// errors.Is; every other mail has no way out in this mode.
var ErrParent = errors.New("MAIL_MODE parent: this Sovereign submits no mail over SMTP; " +
	"its sign-in codes go through the notification service of its parent, and other mail is not sent")

// Settings is where and as whom mail is submitted. Refused, when set, says
// why no mail may be sent at all.
type Settings struct {
	Host, Port, From, User, Pass string
	Refused                      error
}

// Addr is host:port for net/smtp.
func (s Settings) Addr() string { return s.Host + ":" + s.Port }

// Defaults is the catalyst-api's own host, port and sender, with no login.
func Defaults() Settings {
	return Settings{Host: DefaultHost, Port: DefaultPort, From: DefaultFrom}
}

// Source is where Read looks; each reader answers for one store.
type Source struct {
	// Variables returns the variables document; an error means no document.
	Variables func(ctx context.Context) (map[string]string, error)
	// Local returns the data of Namespace/ObjectName; an error or nil data
	// means the object cannot be read.
	Local func(ctx context.Context) (map[string][]byte, error)
	// RelayKey returns one key of RelayObject.
	RelayKey func(ctx context.Context, key string) (string, error)
	// RelayAt says where RelayObject is read from, for the refusal.
	RelayAt string
}

// Result is what Read found. Relay says the settings are the relay's. Parent
// says the document's MAIL_MODE is parent: there are no settings, and Refused
// is ErrParent.
// Incomplete names the key or object a store lacked: the sender then submits
// with less (the relay without a login, or its own settings instead of the
// local server's); the caller decides whether that may pass.
type Result struct {
	Settings
	Relay      bool
	Parent     bool
	Incomplete error
}

// Read returns the relay's settings when the variables document says
// MAIL_MODE relay, otherwise the local server's when its object holds a host,
// a user and a password, otherwise own. MAIL_MODE parent and an unknown mode
// are refused, whatever the stores hold. It never mixes two logins.
func Read(ctx context.Context, src Source, own Settings) Result {
	if r, ok := byMode(ctx, src); ok {
		return r
	}
	var data map[string][]byte
	err := errors.New("no reader")
	if src.Local != nil {
		data, err = src.Local(ctx)
	}
	if err != nil || data == nil {
		return Result{Settings: own, Incomplete: fmt.Errorf("%s/%s cannot be read (%v)", Namespace, ObjectName, err)}
	}
	return local(data, own)
}

// RelayName refuses a relay login object other than RelayObject: it is never
// mounted, so every message would go to the relay without a login.
func RelayName(name, at string) error {
	if name == "" || name == RelayObject {
		return nil
	}
	return fmt.Errorf("the variables document (MAIL_RELAY_SECRET) names the relay Secret %s/%s, "+
		"but the chart mounts only %s/%s under %s: no sign-in code is sent without the relay's credential; "+
		"name %s in MAIL_RELAY_SECRET", Namespace, name, Namespace, RelayObject, at, RelayObject)
}

// byMode answers when the document can be read and names another mode than
// local or none (an empty mode is local, the contract's default).
func byMode(ctx context.Context, src Source) (Result, bool) {
	if src.Variables == nil {
		return Result{}, false
	}
	doc, err := src.Variables(ctx)
	if err != nil || doc == nil {
		return Result{}, false
	}
	v := func(k string) string { return strings.TrimSpace(doc[k]) }
	switch mode := v("MAIL_MODE"); mode {
	case "", "local", "none":
		return Result{}, false
	case "relay":
	case "parent":
		return Result{Settings: Settings{Refused: ErrParent}, Parent: true}, true
	default:
		return Result{Settings: Settings{Refused: fmt.Errorf("the variables document names the unknown MAIL_MODE %q "+
			"(known: local, relay, none, parent): no mail is sent", mode)}}, true
	}
	r := Result{Settings: Settings{Host: v("MAIL_RELAY_HOST"), Port: v("MAIL_RELAY_PORT"), From: v("MAIL_FROM")}, Relay: true}
	if r.Port == "" {
		r.Port = DefaultPort
	}
	if r.Refused = RelayName(v("MAIL_RELAY_SECRET"), src.RelayAt); r.Refused != nil {
		return r, true
	}
	if v("MAIL_RELAY_SECRET") == "" {
		r.Incomplete = errors.New("the variables document names no MAIL_RELAY_SECRET: the relay is reached without a login")
	} else {
		r.User, r.Pass, r.Incomplete = relayLogin(ctx, src)
	}
	if r.Host == "" {
		r.Incomplete = errors.New("the variables document names no MAIL_RELAY_HOST")
	}
	return r, true
}

// relayLogin reads smtp-user and smtp-pass of RelayObject: both, or neither
// and the key it lacks.
func relayLogin(ctx context.Context, src Source) (user, pass string, missing error) {
	got := map[string]string{}
	for _, k := range []string{"smtp-user", "smtp-pass"} {
		var s string
		err := errors.New("no reader")
		if src.RelayKey != nil {
			s, err = src.RelayKey(ctx, k)
		}
		if s = strings.TrimSpace(s); err != nil || s == "" {
			return "", "", fmt.Errorf("%s/%s holds no %s: the relay is reached without a login", Namespace, RelayObject, k)
		}
		got[k] = s
	}
	return got["smtp-user"], got["smtp-pass"], nil
}

// local reads the keys smtp-host, smtp-port, smtp-from, smtp-user and
// smtp-pass. The object wins only as a whole: without its host, user and
// password own answers, and Incomplete names the first key it lacks.
func local(data map[string][]byte, own Settings) Result {
	v := func(k string) string { return strings.TrimSpace(string(data[k])) }
	for _, k := range []string{"smtp-host", "smtp-user", "smtp-pass"} {
		if v(k) == "" {
			return Result{Settings: own, Incomplete: fmt.Errorf("%s/%s holds no %s", Namespace, ObjectName, k)}
		}
	}
	s := Settings{Host: v("smtp-host"), Port: v("smtp-port"), From: v("smtp-from"), User: v("smtp-user"), Pass: v("smtp-pass")}
	if s.Port == "" {
		s.Port = DefaultPort
	}
	if s.From == "" {
		s.From = own.From
	}
	return Result{Settings: s}
}
