package provisioner

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// MailRelaySecretName is the Secret in catalyst-system of a Sovereign in
// relay mode that holds the keys smtp-user and smtp-pass of the relay
// credential issued for that Sovereign alone (contract C5 MAIL_RELAY_SECRET).
const MailRelaySecretName = "sovereign-mail-relay"

// MailRelay is the SMTP submission relay of a new Sovereign whose sign-in
// codes cannot go through a mail server of its own (SOV-323). It carries no
// credential: the relay issues one for this Sovereign alone, and it is kept
// only in the Secret MailRelaySecretName inside that Sovereign.
type MailRelay struct {
	Host string `json:"host"`
	Port string `json:"port,omitempty"`
	From string `json:"from"`
}

// validate refuses a relay without a host or a sender address, the keys
// contract rule 3 requires in relay mode, before anything is provisioned.
func (r *MailRelay) validate() error {
	if r == nil {
		return nil
	}
	if strings.TrimSpace(r.Host) == "" || strings.TrimSpace(r.From) == "" {
		return errors.New("mailRelay needs a host and a from address")
	}
	return nil
}

// apply sets the mail keys of the variables document: MAIL_MODE local when
// r is nil, and relay with the relay's address, sender and Secret name
// otherwise. An empty port keeps the contract default.
func (r *MailRelay) apply(v *upstream.Variables) {
	if r == nil {
		v.MailMode = "local"
		return
	}
	v.MailMode = "relay"
	v.MailRelayHost = strings.TrimSpace(r.Host)
	if port := strings.TrimSpace(r.Port); port != "" {
		v.MailRelayPort = port
	}
	v.MailFrom = strings.TrimSpace(r.From)
	v.MailRelaySecret = MailRelaySecretName
}

// EnvNotificationPublicURL is the address, https://<host>, under which the
// Sovereigns this one creates reach its notification service (ADR-0044).
// Empty: this Sovereign offers none.
const EnvNotificationPublicURL = "CATALYST_NOTIFICATION_PUBLIC_URL"

// MailModeParent is the MAIL_MODE of a Sovereign without a mail server of its
// own, whose sign-in notices its parent sends (ADR-0044).
const MailModeParent = "parent"

func parentNotifyURL() string {
	return strings.TrimSpace(os.Getenv(EnvNotificationPublicURL))
}

// notifyUpstream is ORIGIN_PARENT_NOTIFY_URL of a child for the address this
// Sovereign offers: empty for none, refused when it is not https://<host>.
func notifyUpstream(address string) (string, error) {
	if address != "" && !modelGatewayAddress.MatchString(address) {
		return "", fmt.Errorf("%s is %q; it must be https://<host> with no port and no path, the address of the route the notification service publishes", EnvNotificationPublicURL, address)
	}
	return address, nil
}

// ErrMailMode says that a create asked for a mail mode this Sovereign cannot
// give its child.
var ErrMailMode = errors.New("the mail mode cannot be served")

// childMail is the mail mode of req's child and the address of the notification
// service it is offered. own is this Sovereign's document: one that sends
// through its own parent offers its children nothing (ADR-0044: one hop).
//
// A destroy needs neither: with the offer withdrawn or its address unusable
// the child is still destroyed, as one that keeps its own mail server.
func childMail(req Request, own *OwnDocResult) (mode, address string, err error) {
	offer := parentNotifyURL()
	if own != nil && own.Found && own.Own.MailMode == MailModeParent {
		offer = ""
	}
	if address, err = notifyUpstream(offer); err != nil {
		if !req.destroying {
			return "", "", err
		}
		address = ""
	}
	if mode, err = mailMode(req.MailMode, req.MailRelay, address); err != nil {
		if !req.destroying {
			return "", "", fmt.Errorf("%w: %w", ErrMailMode, err)
		}
		mode = "local"
	}
	return mode, address, nil
}

// mailMode is the MAIL_MODE of a child that asked for mode (empty: none) and
// relay, created by a Sovereign that offers its notification service at offer
// (empty: it offers none). An offer alone changes no mode: the child keeps its
// own mail server, and its API sends the sign-in codes for other mailboxes
// through the offer (ADR-0045).
func mailMode(mode string, relay *MailRelay, offer string) (string, error) {
	switch mode {
	case "":
		if relay != nil {
			return "relay", nil
		}
		return "local", nil
	case "relay":
		if relay == nil {
			return "", errors.New("mailMode relay needs mailRelay: the host and the sender of the relay")
		}
		return mode, nil
	case "local", MailModeParent:
		if relay != nil {
			return "", fmt.Errorf("mailMode %s and mailRelay exclude each other: leave one of them out", mode)
		}
		if mode == MailModeParent && offer == "" {
			return "", errors.New("mailMode parent: this Sovereign offers no notification service, so it cannot send the sign-in codes of the new one; choose local or give a mailRelay")
		}
		return mode, nil
	}
	return "", fmt.Errorf("mailMode is %q; it must be local, relay or parent", mode)
}
