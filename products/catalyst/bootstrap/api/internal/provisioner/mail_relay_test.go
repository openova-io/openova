package provisioner

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// SOV-323: a request with a mail relay gives a child whose variables document
// says MAIL_MODE relay, with the relay's address, its sender and the name of
// the Secret that holds the credential issued for that child. Without a relay
// the child keeps its own mail server. The document never holds a credential.
func TestChildVariablesMailRelay(t *testing.T) {
	const apiURL = "https://console.openova.io/sovereign"
	mail := func(doc map[string]string) string {
		return strings.Join([]string{doc["MAIL_MODE"], doc["MAIL_RELAY_HOST"], doc["MAIL_RELAY_PORT"], doc["MAIL_FROM"], doc["MAIL_RELAY_SECRET"]}, "|")
	}
	for _, tc := range []struct {
		name  string
		relay *MailRelay
		want  string
	}{
		{"no relay", nil, "local||587||"},
		{"a relay on the default port", &MailRelay{Host: " smtp.relay.example.net ", From: "noreply@t31.omani.works"},
			"relay|smtp.relay.example.net|587|noreply@t31.omani.works|sovereign-mail-relay"},
		{"a relay on its own port", &MailRelay{Host: "smtp.relay.example.net", Port: "2525", From: "noreply@t31.omani.works"},
			"relay|smtp.relay.example.net|2525|noreply@t31.omani.works|sovereign-mail-relay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{SovereignFQDN: "t31.omani.works", MailRelay: tc.relay}
			doc, err := childVariables(req, apiURL)
			if err != nil {
				t.Fatalf("childVariables: %v", err)
			}
			checkVariablesDocument(t, tc.name, doc, req.SovereignFQDN)
			if got := mail(doc); got != tc.want {
				t.Errorf("mail keys = %q, want %q", got, tc.want)
			}
		})
	}
}

// SOV-323: a relay without a host or a sender is refused when the request is
// validated, and the variables document refuses it too (contract rule 3).
func TestValidateMailRelay(t *testing.T) {
	if err := (*MailRelay)(nil).validate(); err != nil {
		t.Errorf("no relay: %v", err)
	}
	if err := (&MailRelay{Host: "smtp.relay.example.net", From: "noreply@t31.omani.works"}).validate(); err != nil {
		t.Errorf("a whole relay: %v", err)
	}
	for _, r := range []*MailRelay{{From: "noreply@t31.omani.works"}, {Host: "smtp.relay.example.net"}, {Host: " ", From: " "}} {
		if err := r.validate(); err == nil {
			t.Errorf("relay %+v: validate passed, want an error", *r)
		}
		req := Request{SovereignFQDN: "t31.omani.works", MailRelay: r}
		if _, err := childVariables(req, "https://console.openova.io/sovereign"); err == nil || !strings.Contains(err.Error(), "rule 3") {
			t.Errorf("relay %+v: childVariables error = %v, want contract rule 3", *r, err)
		}
	}
	req := baseValidateRequest(t)
	req.MailRelay = &MailRelay{From: "noreply@acme.omani.works"}
	if err := req.Validate(); err == nil || !strings.Contains(err.Error(), "mailRelay") {
		t.Errorf("Validate = %v, want the mailRelay error", err)
	}
	req = baseValidateRequest(t)
	req.MailRelay = &MailRelay{Host: "smtp.relay.example.net", From: "noreply@acme.omani.works"}
	if err := req.Validate(); err != nil {
		t.Errorf("Validate with a whole relay: %v", err)
	}
}

// ADR-0045: a child keeps MAIL_MODE local unless it is asked for another mode,
// also where its parent offers a notification service; the address of the offer
// reaches it in every mode. A mode the parent cannot serve is refused before
// anything is created (ADR-0044).
func TestChildVariablesMailModeParent(t *testing.T) {
	const apiURL, offer = "https://console.example.org/sovereign", "https://notification.example.org"
	relay := &MailRelay{Host: "smtp.relay.example.net", From: "noreply@child.example.net"}
	for _, tc := range []struct {
		name, offer, mode string
		relay             *MailRelay
		want, refused     string
	}{
		{name: "nothing offered", want: "local|"},
		{name: "offered", offer: offer, want: "local|" + offer},
		{name: "offered, local chosen", offer: offer, mode: "local", want: "local|" + offer},
		{name: "offered, relay given", offer: offer, relay: relay, want: "relay|" + offer},
		{name: "relay named and given", mode: "relay", relay: relay, want: "relay|"},
		{name: "offered, parent chosen", offer: offer, mode: "parent", want: "parent|" + offer},
		{name: "parent chosen, nothing offered", mode: "parent", refused: "offers no notification service"},
		{name: "parent chosen with a relay", offer: offer, mode: "parent", relay: relay, refused: "exclude each other"},
		{name: "local chosen with a relay", mode: "local", relay: relay, refused: "exclude each other"},
		{name: "relay chosen without one", offer: offer, mode: "relay", refused: "needs mailRelay"},
		{name: "unknown mode", offer: offer, mode: "none", refused: `mailMode is "none"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNotificationPublicURL, tc.offer)
			doc, err := childVariables(Request{SovereignFQDN: "child.example.net", MailMode: tc.mode, MailRelay: tc.relay}, apiURL)
			req := baseValidateRequest(t)
			req.MailMode, req.MailRelay = tc.mode, tc.relay
			valid := req.Validate()
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) || valid == nil || !strings.Contains(valid.Error(), tc.refused) {
					t.Fatalf("childVariables: %v; Validate: %v; want both to say %q", err, valid, tc.refused)
				}
				return
			}
			if err != nil || valid != nil {
				t.Fatalf("childVariables: %v; Validate: %v", err, valid)
			}
			if got := doc["MAIL_MODE"] + "|" + doc["ORIGIN_PARENT_NOTIFY_URL"]; got != tc.want {
				t.Errorf("mode and address = %q, want %q", got, tc.want)
			}
		})
	}
}

// ADR-0044: a parent that sends through its own parent offers its children
// nothing, and an address that is not https://<host> is refused by name.
func TestMailModeParentIsOneHop(t *testing.T) {
	const apiURL = "https://console.example.org/sovereign"
	t.Setenv(EnvNotificationPublicURL, "https://notification.example.org")
	_, own, err := legacyOwnVariables(apiURL)
	if err != nil {
		t.Fatal(err)
	}
	own.Mode, own.MailMode = "mothership", MailModeParent
	req := Request{SovereignFQDN: "child.example.net", OwnDoc: &OwnDocResult{Own: own, Found: true}}
	doc, err := childVariables(req, apiURL)
	if err != nil {
		t.Fatal(err)
	}
	if doc["MAIL_MODE"] != "local" || doc["ORIGIN_PARENT_NOTIFY_URL"] != "" {
		t.Errorf("a child of a parent in mode parent: %s, %q; want local and no address", doc["MAIL_MODE"], doc["ORIGIN_PARENT_NOTIFY_URL"])
	}
	req.MailMode = MailModeParent
	if _, err := childVariables(req, apiURL); err == nil || !strings.Contains(err.Error(), "offers no notification service") {
		t.Errorf("parent chosen there: %v, want the refusal", err)
	}
	for _, bad := range []string{"http://notification.example.org", "https://notification.example.org/v1", "https://notification.example.org:8443", "notification.example.org"} {
		t.Setenv(EnvNotificationPublicURL, bad)
		if _, err := childVariables(Request{SovereignFQDN: "child.example.net"}, apiURL); err == nil || !strings.Contains(err.Error(), EnvNotificationPublicURL+" is ") {
			t.Errorf("address %q: %v, want the refusal that names the variable", bad, err)
		}
	}
}

// ADR-0044: the create decides the mail mode once. A run after the offer came
// or went keeps the mode that the first one was given, and a mode this parent
// cannot serve is a refusal of the create that names it.
func TestCreateDecidesTheMailModeOnce(t *testing.T) {
	const apiURL, offer = "https://console.example.org/sovereign", "https://notification.example.org"
	_, own, err := legacyOwnVariables(apiURL)
	if err != nil {
		t.Fatal(err)
	}
	own.Mode = "mothership"
	parent := &OwnDocResult{Own: own, Found: true}
	own.MailMode = MailModeParent
	secondHop := &OwnDocResult{Own: own, Found: true}
	relay := &MailRelay{Host: "smtp.relay.example.net", From: "noreply@child.example.net"}
	for _, tc := range []struct {
		name, offer, later, mode string
		relay                    *MailRelay
		own                      *OwnDocResult
		want, refused            string
		status                   int
	}{
		{name: "offered later", later: offer, own: parent, want: "local"},
		{name: "offered", offer: offer, later: offer, own: parent, want: "local"},
		{name: "parent chosen", offer: offer, later: offer, mode: "parent", own: parent, want: "parent"},
		{name: "relay", offer: offer, relay: relay, own: parent, want: "relay"},
		{name: "local chosen", offer: offer, mode: "local", own: parent, want: "local"},
		{name: "a parent that sends through its own", offer: offer, later: offer, own: secondHop, want: "local"},
		{name: "parent chosen there", offer: offer, mode: "parent", own: secondHop, refused: "mail-mode-not-served", status: http.StatusConflict},
		{name: "unusable address", offer: offer + "/", own: parent, refused: "variables-document-not-built", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNotificationPublicURL, tc.offer)
			req := Request{SovereignFQDN: "child.example.net", MailMode: tc.mode, MailRelay: tc.relay}
			decided, refusal := DecideCreate(req, tc.own, nil, nil, nil)
			if tc.refused != "" {
				if refusal == nil || refusal.Error != tc.refused || refusal.Status != tc.status {
					t.Fatalf("refused %+v, want %d %s", refusal, tc.status, tc.refused)
				}
				return
			}
			if refusal != nil || decided.MailMode != tc.want {
				t.Fatalf("refused %+v, mode %q; want %q", refusal, decided.MailMode, tc.want)
			}
			t.Setenv(EnvNotificationPublicURL, tc.later)
			doc, err := childVariables(decided, apiURL)
			if err != nil || doc["MAIL_MODE"] != tc.want {
				t.Errorf("the next run: MAIL_MODE %q, %v; want %q", doc["MAIL_MODE"], err, tc.want)
			}
		})
	}
	t.Setenv(EnvNotificationPublicURL, "")
	if _, err := childVariables(Request{SovereignFQDN: "child.example.net", MailMode: MailModeParent, OwnDoc: parent}, apiURL); !errors.Is(err, ErrMailMode) {
		t.Errorf("a run in mode parent after the offer went: %v, want the refusal", err)
	}
}

// ADR-0044: a child is destroyed whatever became of its parent's offer: one in
// mode parent after the offer was withdrawn, and one of any mode while the
// address of the offer is unusable.
func TestDestroyDoesNotNeedTheNotificationOffer(t *testing.T) {
	const offer = "https://notification.example.org"
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "tofu"), "#!/bin/sh\necho \"$1\" >> '"+bin+"'/verbs\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
	withParent(t, "", testInstallation)
	withOwnVariables(t, noDocument, false)
	module, err := filepath.Abs(filepath.Join(ProvidersDir, "hetzner"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, mode, now string }{
		{"parent, still offered", "parent", offer},
		{"local, nothing offered", "local", ""},
		{"parent, offer withdrawn", "parent", ""},
		{"parent, address unusable", "parent", offer + "/"},
		{"local, address unusable", "local", offer + "/"},
		{"a record without a mode, address unusable", "", offer + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNotificationPublicURL, offer)
			req := *baseValidateRequest(t)
			req.DeploymentID, req.MailMode = "0123456789abcdef", tc.mode
			if err := req.Validate(); err != nil {
				t.Fatalf("Validate at the create: %v", err)
			}
			work := t.TempDir()
			dir := filepath.Join(work, req.workdirKey())
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeVariables(dir, req, nil); err != nil {
				t.Fatalf("writeVariables at the create: %v", err)
			}
			t.Setenv(EnvNotificationPublicURL, tc.now)
			_ = os.Remove(filepath.Join(bin, "verbs"))
			err := (&Provisioner{WorkDir: work, ModulePath: module}).Destroy(context.Background(), req, make(chan Event, 256))
			verbs, _ := os.ReadFile(filepath.Join(bin, "verbs")) //nolint:gosec // the call list of the test's own stand-in
			if err != nil || !strings.Contains(string(verbs), "destroy") {
				t.Errorf("Destroy = %v; tofu ran %q, want destroy", err, verbs)
			}
		})
	}
}
