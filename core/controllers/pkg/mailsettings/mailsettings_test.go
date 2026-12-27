package mailsettings

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func source(doc map[string]string, local map[string][]byte, relay map[string]string) Source {
	return Source{
		Variables: func(context.Context) (map[string]string, error) {
			if doc == nil {
				return nil, errors.New("not found")
			}
			return doc, nil
		},
		Local: func(context.Context) (map[string][]byte, error) {
			if local == nil {
				return nil, errors.New("not found")
			}
			return local, nil
		},
		RelayKey: func(_ context.Context, k string) (string, error) {
			s, ok := relay[k]
			if !ok {
				return "", errors.New("not found")
			}
			return s, nil
		},
		RelayAt: "/mnt/relay",
	}
}

func relayDoc(extra map[string]string) map[string]string {
	d := map[string]string{"MAIL_MODE": " relay ", "MAIL_RELAY_HOST": " smtp.relay.example.invalid ",
		"MAIL_RELAY_PORT": "2525", "MAIL_FROM": "no-reply@t1.example.invalid", "MAIL_RELAY_SECRET": RelayObject}
	for k, v := range extra {
		d[k] = v
	}
	return d
}

func TestRead(t *testing.T) {
	login := map[string]string{"smtp-user": " u ", "smtp-pass": "p\n"}
	full := map[string][]byte{"smtp-host": []byte("mail.t1.example.invalid"), "smtp-user": []byte("u"), "smtp-pass": []byte("p")}
	own := Settings{Host: "own.example.invalid", Port: "25", From: "own@example.invalid"}
	cases := []struct {
		name       string
		src        Source
		want       Settings
		relay      bool
		incomplete string
		refused    string
	}{
		{"relay", source(relayDoc(nil), full, login),
			Settings{Host: "smtp.relay.example.invalid", Port: "2525", From: "no-reply@t1.example.invalid", User: "u", Pass: "p"}, true, "", ""},
		{"relay default port", source(relayDoc(map[string]string{"MAIL_RELAY_PORT": ""}), full, login),
			Settings{Host: "smtp.relay.example.invalid", Port: "587", From: "no-reply@t1.example.invalid", User: "u", Pass: "p"}, true, "", ""},
		{"relay object not mounted", source(relayDoc(map[string]string{"MAIL_RELAY_SECRET": "other"}), full, login),
			Settings{Host: "smtp.relay.example.invalid", Port: "2525", From: "no-reply@t1.example.invalid"}, true, "", "catalyst-system/other, but the chart mounts only catalyst-system/sovereign-mail-relay under /mnt/relay"},
		{"relay names no object", source(relayDoc(map[string]string{"MAIL_RELAY_SECRET": ""}), full, login),
			Settings{Host: "smtp.relay.example.invalid", Port: "2525", From: "no-reply@t1.example.invalid"}, true, "no MAIL_RELAY_SECRET", ""},
		{"relay login lacks a key", source(relayDoc(nil), full, map[string]string{"smtp-user": "u", "smtp-pass": " "}),
			Settings{Host: "smtp.relay.example.invalid", Port: "2525", From: "no-reply@t1.example.invalid"}, true, "sovereign-mail-relay holds no smtp-pass", ""},
		{"relay login cannot be read", source(relayDoc(nil), full, map[string]string{"smtp-pass": "p"}),
			Settings{Host: "smtp.relay.example.invalid", Port: "2525", From: "no-reply@t1.example.invalid"}, true, "holds no smtp-user", ""},
		{"relay without host", source(relayDoc(map[string]string{"MAIL_RELAY_HOST": ""}), full, login),
			Settings{Port: "2525", From: "no-reply@t1.example.invalid", User: "u", Pass: "p"}, true, "no MAIL_RELAY_HOST", ""},
		{"local", source(map[string]string{"MAIL_MODE": "local", "MAIL_RELAY_HOST": "smtp.relay.example.invalid"}, full, login),
			Settings{Host: "mail.t1.example.invalid", Port: "587", From: "own@example.invalid", User: "u", Pass: "p"}, false, "", ""},
		{"local with port and sender", source(nil, map[string][]byte{"smtp-host": []byte("h"), "smtp-port": []byte("465"), "smtp-from": []byte("f@x"), "smtp-user": []byte("u"), "smtp-pass": []byte("p")}, nil),
			Settings{Host: "h", Port: "465", From: "f@x", User: "u", Pass: "p"}, false, "", ""},
		{"local lacks a key", source(nil, map[string][]byte{"smtp-host": []byte("h"), "smtp-pass": []byte("p")}, nil),
			own, false, "sovereign-smtp-credentials holds no smtp-user", ""},
		{"local lacks its host", source(nil, map[string][]byte{"smtp-user": []byte("u"), "smtp-pass": []byte("p")}, nil),
			own, false, "holds no smtp-host", ""},
		{"local absent", source(nil, nil, nil), own, false, "catalyst-system/sovereign-smtp-credentials cannot be read", ""},
		{"no readers", Source{}, own, false, "cannot be read", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Read(context.Background(), c.src, own)
			got := r.Settings
			got.Refused = nil
			if got != c.want || r.Relay != c.relay {
				t.Fatalf("Read = %+v relay=%v, want %+v relay=%v", got, r.Relay, c.want, c.relay)
			}
			if (c.incomplete == "") != (r.Incomplete == nil) || (r.Incomplete != nil && !strings.Contains(r.Incomplete.Error(), c.incomplete)) {
				t.Fatalf("Incomplete = %v, want %q", r.Incomplete, c.incomplete)
			}
			if (c.refused == "") != (r.Refused == nil) || (r.Refused != nil && !strings.Contains(r.Refused.Error(), c.refused)) {
				t.Fatalf("Refused = %v, want %q", r.Refused, c.refused)
			}
		})
	}
}

// full is a local server's object that would answer in mode local.
func full() map[string][]byte {
	return map[string][]byte{"smtp-host": []byte("mail.t1.example.invalid"), "smtp-user": []byte("u"), "smtp-pass": []byte("p")}
}

func TestUnknownModeIsRefused(t *testing.T) {
	for _, mode := range []string{"Parent", "smtp", "locale", "relay2"} {
		r := Read(context.Background(), source(relayDoc(map[string]string{"MAIL_MODE": mode}), full(), nil), Defaults())
		if r.Refused == nil || !strings.Contains(r.Refused.Error(), "unknown MAIL_MODE \""+mode+"\"") {
			t.Fatalf("MAIL_MODE %s: Refused = %v, want a refusal that names it", mode, r.Refused)
		}
		if r.Host != "" || r.User != "" || r.Relay || r.Parent || errors.Is(r.Refused, ErrParent) {
			t.Fatalf("MAIL_MODE %s was answered as another mode: relay=%v parent=%v host=%q", mode, r.Relay, r.Parent, r.Host)
		}
	}
}

func TestParentIsNotLocal(t *testing.T) {
	r := Read(context.Background(), source(relayDoc(map[string]string{"MAIL_MODE": " parent "}), full(),
		map[string]string{"smtp-user": "u", "smtp-pass": "p"}), Defaults())
	if !r.Parent || r.Relay || !errors.Is(r.Refused, ErrParent) {
		t.Fatalf("parent=%v relay=%v refused=%v, want the refusal of mode parent", r.Parent, r.Relay, r.Refused)
	}
	if r.Host != "" || r.User != "" || r.Pass != "" {
		t.Fatalf("mode parent took a mail server: host=%q", r.Host)
	}
	for _, mode := range []string{"", "local", "none"} {
		r := Read(context.Background(), source(map[string]string{"MAIL_MODE": mode}, full(), nil), Defaults())
		if r.Parent || r.Refused != nil || r.Host != "mail.t1.example.invalid" {
			t.Fatalf("MAIL_MODE %q: parent=%v refused=%v host=%q, want the local server", mode, r.Parent, r.Refused, r.Host)
		}
	}
}

func TestDefaultsAndAddr(t *testing.T) {
	if got := Defaults().Addr(); got != DefaultHost+":"+DefaultPort {
		t.Fatalf("Defaults().Addr() = %q", got)
	}
	if Defaults().From != DefaultFrom || Defaults().User != "" {
		t.Fatalf("Defaults() = %+v", Defaults())
	}
	if RelayName(RelayObject, "x") != nil || RelayName("", "x") != nil {
		t.Fatal("RelayName refuses the mounted object or no name")
	}
}
