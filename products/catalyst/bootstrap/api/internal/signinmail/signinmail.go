// Package signinmail says where the catalyst-api submits a sign-in code:
// host, port, sender address and the credential of the submission account.
// The reading itself is core/controllers/pkg/mailsettings, the one reader the
// cutover's independence proof dials with as well; this package gives it the
// catalyst-api's stores.
//
// On a Sovereign the setup Job of its own mail server (bootstrap-kit slot
// 95, chart platform/stalwart-sovereign) writes these settings into the
// Secret catalyst-system/sovereign-smtp-credentials once the server knows
// the credential. The process environment (CATALYST_SMTP_*) is filled from
// that Secret only when the catalyst chart renders, and a container's
// environment is fixed at its start. On a new Sovereign the chart renders
// before the mail server has written the Secret, so the environment alone
// would hold no credential until some later upgrade and restart. Resolve
// therefore reads the Secret on every send and falls back to the
// environment, the same way as the live read of the Anthropic credential
// (#6163).
//
// A Sovereign whose variables document (ConfigMap
// flux-system/sovereign-variables, contract C5) says MAIL_MODE relay runs no
// mail server of its own. Its codes go to MAIL_RELAY_HOST:MAIL_RELAY_PORT as
// MAIL_FROM, with the credential the relay issued for this Sovereign alone:
// the keys smtp-user and smtp-pass of the Secret
// catalyst-system/sovereign-mail-relay (RelaySecretName), the one relay
// Secret the chart mounts, as files under RelayDir (SEC-224). They are read
// from those files on every send, never through the Kubernetes API and never
// from the environment. In relay mode neither the Secret of the local mail
// server nor the environment is read; a relay credential that is absent or
// incomplete gives the relay's address with no credential, so the relay
// refuses the code and no other server ever receives it. A document whose
// MAIL_RELAY_SECRET names another Secret is refused with a message: the
// catalyst-api does not start (CheckRelay), and no code is sent (Settings
// Refused), since that Secret is never mounted.
package signinmail

import (
	"context"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/secretfile"
)

// RelayDir is where the chart mounts the relay Secret's keys smtp-user and
// smtp-pass. Tests may change it.
var RelayDir = mailsettings.RelayMount

// RelaySecretName is the one relay Secret the chart mounts under RelayDir
// (volume mail-relay of the catalyst-api Deployment).
const RelaySecretName = mailsettings.RelayObject

const (
	// Namespace and ObjectName name the Secret the mail server's setup Job
	// writes, and which the catalyst chart reads with Helm lookup.
	Namespace  = mailsettings.Namespace
	ObjectName = mailsettings.ObjectName

	readBudget = 5 * time.Second
)

// Settings is where and as whom a sign-in code is submitted. Refused, when
// set, says why no code may be sent at all.
type Settings = mailsettings.Settings

// ClientFor builds the client that reads the Secret. A test replaces it; an
// error or a nil client means no in-cluster identity, and Resolve answers
// from the environment.
var ClientFor = func() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

// FromEnv returns the settings of the process environment, with the
// defaults of the catalyst-api for host, port and sender.
func FromEnv() Settings {
	s := Settings{
		Host: os.Getenv("CATALYST_SMTP_HOST"),
		Port: os.Getenv("CATALYST_SMTP_PORT"),
		From: os.Getenv("CATALYST_SMTP_FROM"),
		User: os.Getenv("CATALYST_SMTP_USER"),
		Pass: os.Getenv("CATALYST_SMTP_PASS"),
	}
	d := mailsettings.Defaults()
	if s.Host == "" {
		s.Host = d.Host
	}
	if s.Port == "" {
		s.Port = d.Port
	}
	if s.From == "" {
		s.From = d.From
	}
	return s
}

// Resolve returns the settings of the Secret when it holds a host, a user
// and a password, and the settings of the environment otherwise: when the
// Secret is absent, unreadable or incomplete, or when the process has no
// in-cluster identity. It never mixes the two credentials. When the variables
// document says MAIL_MODE relay, the relay answers instead. When it says
// parent, Refused is mailsettings.ErrParent: the code goes to the parent's
// notification service, never to a mail server.
func Resolve(ctx context.Context) Settings {
	env := FromEnv()
	cli, err := ClientFor()
	if err != nil || cli == nil {
		return env
	}
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	return mailsettings.Read(ctx, source(cli), env).Settings
}

// onOwnMailServer says whether the mailbox of address is on this Sovereign's
// own mail server: its domain is exactly ownMailDomain, in any letter case.
func onOwnMailServer(ctx context.Context, address string) bool {
	own := ownMailDomain(ctx)
	return own != "" && strings.EqualFold(domainOf(address), own)
}

// ownMailDomain is the domain this Sovereign's own mail server sends from: that
// of smtp-from in the Secret the server's setup Job writes. It is "" when no
// such server answers for this Sovereign: the variables document says relay,
// none or parent, or the Secret is absent, incomplete or names no sender. The
// environment is not asked, since its default sender is not this Sovereign's.
func ownMailDomain(ctx context.Context) string {
	cli, err := ClientFor()
	if err != nil || cli == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	src := source(cli)
	src.RelayKey = nil
	// The reader takes the mode none for local; here none has no own server.
	none, variables := false, src.Variables
	src.Variables = func(ctx context.Context) (map[string]string, error) {
		doc, err := variables(ctx)
		none = strings.TrimSpace(doc["MAIL_MODE"]) == "none"
		return doc, err
	}
	r := mailsettings.Read(ctx, src, Settings{})
	if none || r.Relay || r.Parent || r.Refused != nil || r.Incomplete != nil {
		return ""
	}
	return domainOf(r.From)
}

// domainOf returns what follows the last @ of address, "" without one.
func domainOf(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return ""
	}
	return strings.TrimSpace(address[at+1:])
}

// CheckRelay is the start check of the catalyst-api: it returns the refusal
// of a variables document in relay mode whose MAIL_RELAY_SECRET names a
// Secret other than RelaySecretName, and nil otherwise, also when there is no
// in-cluster identity or the document cannot be read. MAIL_MODE parent and an
// unknown mode do not stop the start: they are refused where a mail is sent.
func CheckRelay(ctx context.Context) error {
	cli, err := ClientFor()
	if err != nil || cli == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	src := source(cli)
	src.Local, src.RelayKey = nil, nil
	r := mailsettings.Read(ctx, src, Settings{})
	if !r.Relay {
		return nil
	}
	return r.Refused
}

// source gives the reader the catalyst-api's stores: the variables document
// and the local server's Secret through the Kubernetes API, the relay's keys
// from the files under RelayDir only.
func source(cli kubernetes.Interface) mailsettings.Source {
	return mailsettings.Source{
		Variables: func(ctx context.Context) (map[string]string, error) {
			cm, err := cli.CoreV1().ConfigMaps(upstream.Namespace).Get(ctx, upstream.Name, metav1.GetOptions{})
			if err != nil || cm == nil {
				return nil, err
			}
			return cm.Data, nil
		},
		Local: func(ctx context.Context) (map[string][]byte, error) {
			sec, err := cli.CoreV1().Secrets(Namespace).Get(ctx, ObjectName, metav1.GetOptions{})
			if err != nil || sec == nil {
				return nil, err
			}
			return sec.Data, nil
		},
		RelayKey: func(_ context.Context, key string) (string, error) {
			return secretfile.ReadFrom(RelayDir, key)
		},
		RelayAt: RelayDir,
	}
}
