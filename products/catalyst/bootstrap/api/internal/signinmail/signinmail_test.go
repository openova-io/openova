package signinmail

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/mailsettings"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// withClient makes Resolve read from cli (or fail to get a client when err is set).
func withClient(t *testing.T, cli kubernetes.Interface, err error) {
	t.Helper()
	prev := ClientFor
	ClientFor = func() (kubernetes.Interface, error) { return cli, err }
	t.Cleanup(func() { ClientFor = prev })
}

// withEnv sets the environment a catalyst-api rendered before the mail server's
// Secret existed: the chart's default host and no credential.
func withEnv(t *testing.T, host, user, pass string) {
	t.Helper()
	t.Setenv("CATALYST_SMTP_HOST", host)
	t.Setenv("CATALYST_SMTP_PORT", "")
	t.Setenv("CATALYST_SMTP_FROM", "")
	t.Setenv("CATALYST_SMTP_USER", user)
	t.Setenv("CATALYST_SMTP_PASS", pass)
}

func mailSecret(data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: ObjectName}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

var written = map[string]string{
	"smtp-host": "mail.t1.example.test", "smtp-port": "587", "smtp-from": "noreply@t1.example.test",
	"smtp-user": "noreply", "smtp-pass": "generated-in-cluster",
}

// TestResolve_SecretWrittenAfterStart: the mail server's setup Job wrote the
// Secret after the process started with no credential in its environment. The
// next sign-in code goes to the Sovereign's own server with its credential.
func TestResolve_SecretWrittenAfterStart(t *testing.T) {
	withEnv(t, "", "", "")
	withClient(t, fake.NewSimpleClientset(mailSecret(written)), nil)
	got := Resolve(context.Background())
	want := Settings{Host: "mail.t1.example.test", Port: "587", From: "noreply@t1.example.test", User: "noreply", Pass: "generated-in-cluster"}
	if got != want {
		t.Fatalf("Resolve = %+v, want %+v", got, want)
	}
	if got.Addr() != "mail.t1.example.test:587" {
		t.Fatalf("Addr = %q", got.Addr())
	}
}

// TestResolve_SecretWinsOverEnvironment: an environment rendered from an older
// Secret does not override the one the mail server holds now.
func TestResolve_SecretWinsOverEnvironment(t *testing.T) {
	withEnv(t, "old.example.test", "old-user", "old-pass")
	withClient(t, fake.NewSimpleClientset(mailSecret(written)), nil)
	if got := Resolve(context.Background()); got.Host != "mail.t1.example.test" || got.User != "noreply" || got.Pass != "generated-in-cluster" {
		t.Fatalf("Resolve = %+v, want the Secret's host and credential", got)
	}
}

// TestResolve_EnvironmentWhenNoSecret: no Secret, no in-cluster identity, or a
// Secret without host, user or password: the environment answers, with the
// defaults for host, port and sender, and the two credentials are never mixed.
func TestResolve_EnvironmentWhenNoSecret(t *testing.T) {
	withEnv(t, "relay.example.test", "env-user", "env-pass")
	envWant := Settings{Host: "relay.example.test", Port: "587", From: "noreply@openova.io", User: "env-user", Pass: "env-pass"}

	withClient(t, fake.NewSimpleClientset(), nil)
	if got := Resolve(context.Background()); got != envWant {
		t.Fatalf("no Secret: Resolve = %+v, want %+v", got, envWant)
	}
	withClient(t, nil, errors.New("not in a cluster"))
	if got := Resolve(context.Background()); got != envWant {
		t.Fatalf("no client: Resolve = %+v, want %+v", got, envWant)
	}
	for _, drop := range []string{"smtp-host", "smtp-user", "smtp-pass"} {
		partial := map[string]string{}
		for k, v := range written {
			if k != drop {
				partial[k] = v
			}
		}
		withClient(t, fake.NewSimpleClientset(mailSecret(partial)), nil)
		if got := Resolve(context.Background()); got != envWant {
			t.Fatalf("Secret without %s: Resolve = %+v, want %+v", drop, got, envWant)
		}
	}
}

// TestFromEnv_Defaults: an empty environment gives the catalyst-api's defaults.
func TestFromEnv_Defaults(t *testing.T) {
	withEnv(t, "", "", "")
	want := Settings{Host: "stalwart-web.stalwart.svc.cluster.local", Port: "587", From: "noreply@openova.io"}
	if got := FromEnv(); got != want {
		t.Fatalf("FromEnv = %+v, want %+v", got, want)
	}
}

// variablesDocument is the ConfigMap flux-system/sovereign-variables with the
// given keys.
func variablesDocument(kv ...string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name}, Data: map[string]string{}}
	for i := 0; i+1 < len(kv); i += 2 {
		cm.Data[kv[i]] = kv[i+1]
	}
	return cm
}

// relayFiles makes the chart's mount of the relay Secret hold user and pass;
// a key whose value is "" is absent from the mount.
func relayFiles(t *testing.T, user, pass string) {
	t.Helper()
	d := t.TempDir()
	for k, v := range map[string]string{"smtp-user": user, "smtp-pass": pass} {
		if v == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(d, k), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prev := RelayDir
	RelayDir = d
	t.Cleanup(func() { RelayDir = prev })
}

// apiRelaySecret is the relay Secret as the Kubernetes API returns it. The
// credential is read only from the mounted files (SEC-224), so its values
// never reach the settings.
func apiRelaySecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "sovereign-mail-relay"},
		Data:       map[string][]byte{"smtp-user": []byte("api-user"), "smtp-pass": []byte("read-through-the-api")},
	}
}

var relayVariables = []string{
	"MAIL_MODE", "relay", "MAIL_RELAY_HOST", "smtp.relay.example.net", "MAIL_RELAY_PORT", "2525",
	"MAIL_FROM", "noreply@t2.example.test", "MAIL_RELAY_SECRET", "sovereign-mail-relay",
}

// TestResolve_RelayMode (SOV-323): the variables document says MAIL_MODE
// relay. The code goes to the relay, as MAIL_FROM, with the credential the
// relay issued for this Sovereign, read from the mounted files, even when the
// local Secret, the environment and the relay Secret as the API returns it
// hold another one.
func TestResolve_RelayMode(t *testing.T) {
	withEnv(t, "env.example.test", "env-user", "env-pass")
	relayFiles(t, "t2", "issued-for-t2")
	withClient(t, fake.NewSimpleClientset(variablesDocument(relayVariables...), mailSecret(written), apiRelaySecret()), nil)
	want := Settings{Host: "smtp.relay.example.net", Port: "2525", From: "noreply@t2.example.test", User: "t2", Pass: "issued-for-t2"}
	if got := Resolve(context.Background()); got != want {
		t.Fatalf("Resolve = %+v, want %+v", got, want)
	}
}

// TestResolve_RelayWithoutCredential (SOV-323): in relay mode a relay Secret
// that is not mounted, unnamed or incomplete gives the relay's address with no
// credential. The local Secret, the environment and the relay Secret through
// the API are never used instead.
func TestResolve_RelayWithoutCredential(t *testing.T) {
	withEnv(t, "env.example.test", "env-user", "env-pass")
	want := Settings{Host: "smtp.relay.example.net", Port: "2525", From: "noreply@t2.example.test"}
	unnamed := append(append([]string{}, relayVariables[:8]...), "MAIL_RELAY_SECRET", "")
	for name, c := range map[string]struct {
		doc        []string
		user, pass string
	}{
		"no relay Secret mounted": {relayVariables, "", ""},
		"no Secret named":         {unnamed, "t2", "issued-for-t2"},
		"no smtp-pass":            {relayVariables, "t2", ""},
		"no smtp-user":            {relayVariables, "", "issued-for-t2"},
	} {
		relayFiles(t, c.user, c.pass)
		withClient(t, fake.NewSimpleClientset(variablesDocument(c.doc...), mailSecret(written), apiRelaySecret()), nil)
		if got := Resolve(context.Background()); got != want {
			t.Errorf("%s: Resolve = %+v, want %+v", name, got, want)
		}
	}
	noPort := append(append([]string{}, relayVariables...), "MAIL_RELAY_PORT", "")
	relayFiles(t, "t2", "issued-for-t2")
	withClient(t, fake.NewSimpleClientset(variablesDocument(noPort...)), nil)
	if got := Resolve(context.Background()); got.Port != "587" || got.User != "t2" {
		t.Errorf("no MAIL_RELAY_PORT: Resolve = %+v, want port 587 and the relay credential", got)
	}
}

// TestResolve_RelaySecretNotMounted (SEC-224): a document that names a relay
// Secret other than the one the chart mounts is refused with a message that
// names both, and carries no credential, even when the mounted files hold one.
func TestResolve_RelaySecretNotMounted(t *testing.T) {
	withEnv(t, "env.example.test", "env-user", "env-pass")
	relayFiles(t, "t2", "issued-for-t2")
	other := append(append([]string{}, relayVariables[:8]...), "MAIL_RELAY_SECRET", "another-relay")
	withClient(t, fake.NewSimpleClientset(variablesDocument(other...), mailSecret(written), apiRelaySecret()), nil)
	got := Resolve(context.Background())
	if got.Refused == nil {
		t.Fatalf("Resolve = %+v, want a refusal", got)
	}
	for _, want := range []string{"catalyst-system/another-relay", "catalyst-system/" + RelaySecretName, RelayDir} {
		if !strings.Contains(got.Refused.Error(), want) {
			t.Errorf("the refusal %q does not say %q", got.Refused, want)
		}
	}
	if got.User != "" || got.Pass != "" {
		t.Errorf("the refused settings carry the credential %q/%q", got.User, got.Pass)
	}
}

// TestCheckRelay (SEC-224): the start check refuses only a relay Secret the
// chart does not mount; the mounted name, no name, local mode, an unreadable
// document and no in-cluster identity all start.
func TestCheckRelay(t *testing.T) {
	relayFiles(t, "t2", "issued-for-t2")
	other := append(append([]string{}, relayVariables[:8]...), "MAIL_RELAY_SECRET", "another-relay")
	withClient(t, fake.NewSimpleClientset(variablesDocument(other...)), nil)
	if err := CheckRelay(context.Background()); err == nil || !strings.Contains(err.Error(), "catalyst-system/another-relay") {
		t.Errorf("another relay Secret: CheckRelay = %v, want the refusal", err)
	}
	unnamed := append(append([]string{}, relayVariables[:8]...), "MAIL_RELAY_SECRET", "")
	localOther := append(append([]string{}, other...), "MAIL_MODE", "local")
	parentOther := append(append([]string{}, other...), "MAIL_MODE", "parent")
	unknownOther := append(append([]string{}, other...), "MAIL_MODE", "pigeon")
	for name, objs := range map[string][]runtime.Object{
		"the mounted Secret":    {variablesDocument(relayVariables...)},
		"no Secret named":       {variablesDocument(unnamed...)},
		"local mode":            {variablesDocument(localOther...)},
		"parent mode":           {variablesDocument(parentOther...)},
		"unknown mode":          {variablesDocument(unknownOther...)},
		"no variables document": nil,
	} {
		withClient(t, fake.NewSimpleClientset(objs...), nil)
		if err := CheckRelay(context.Background()); err != nil {
			t.Errorf("%s: CheckRelay = %v, want nil", name, err)
		}
	}
	withClient(t, nil, errors.New("not in a cluster"))
	if err := CheckRelay(context.Background()); err != nil {
		t.Errorf("no in-cluster identity: CheckRelay = %v, want nil", err)
	}
}

// TestResolve_ParentModeHasNoServer: MAIL_MODE parent names no mail server, also
// where a local Secret and the environment name one. An unknown mode is refused
// too, and is not taken for parent.
func TestResolve_ParentModeHasNoServer(t *testing.T) {
	withEnv(t, "env.example.test", "env-user", "env-pass")
	for mode, parent := range map[string]bool{"parent": true, "pigeon": false} {
		withClient(t, fake.NewSimpleClientset(variablesDocument("MAIL_MODE", mode), mailSecret(written)), nil)
		got := Resolve(context.Background())
		if got.Refused == nil || errors.Is(got.Refused, mailsettings.ErrParent) != parent {
			t.Errorf("mode %s: refused = %v", mode, got.Refused)
		}
		if got.Host != "" || got.Pass != "" {
			t.Errorf("mode %s: a mail server is still named: %q", mode, got.Host)
		}
	}
}

// TestResolve_LocalModeIgnoresRelay (SOV-323): MAIL_MODE local, or a document
// that holds no MAIL_MODE, keeps the local path: the relay Secret is not read.
func TestResolve_LocalModeIgnoresRelay(t *testing.T) {
	withEnv(t, "", "", "")
	relayFiles(t, "t2", "issued-for-t2")
	local := Settings{Host: "mail.t1.example.test", Port: "587", From: "noreply@t1.example.test", User: "noreply", Pass: "generated-in-cluster"}
	localKeys := append(append([]string{}, relayVariables...), "MAIL_MODE", "local")
	for name, doc := range map[string]*corev1.ConfigMap{
		"MAIL_MODE local": variablesDocument(localKeys...),
		"no MAIL_MODE":    variablesDocument("RELEASE_CHANNEL", "stable"),
	} {
		withClient(t, fake.NewSimpleClientset(doc, mailSecret(written), apiRelaySecret()), nil)
		if got := Resolve(context.Background()); got != local {
			t.Errorf("%s: Resolve = %+v, want %+v", name, got, local)
		}
	}
}
