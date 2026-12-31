package dkim

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/dkim/dkimtest"
)

const mail = "From: \"Acme  Shop\" <no-reply@shop.example.org>\r\nTo: <owner@example.net>\r\n" +
	"Subject: A long\r\n subject\r\nDate: Sat, 02 Jan 2027 03:04:05 +0000\r\n\r\n" +
	"Hello  \t you \r\n.\r\n\r\n\r\n"

// The example of RFC 6376 section 3.4.5, and its hash of an empty body (3.4.4).
func TestRelaxedFormOfTheStandard(t *testing.T) {
	if got := relaxedField("a", " X") + "|" + relaxedField("b", " Y\t\r\n\tZ  "); got != "a:X|b:Y Z" {
		t.Errorf("header %q", got)
	}
	if got := string(relaxedBody([]byte(" C \r\nD \t E\r\n\r\n\r\n"))); got != " C\r\nD E\r\n" {
		t.Errorf("body %q", got)
	}
	sum := sha256.Sum256(relaxedBody([]byte("\r\n\r\n")))
	if got := base64.StdEncoding.EncodeToString(sum[:]); got != "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=" {
		t.Errorf("empty body %s", got)
	}
}

func TestSignatureVerifies(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	record, err := Record(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	txt := func(name string) string {
		if name != "s1._domainkey.shop.example.org" {
			t.Errorf("the key is looked for at %s", name)
		}
		return record
	}
	out, err := (&Signer{Domain: "shop.example.org", Selector: "s1", Key: key}).Sign([]byte(mail), time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	signed := string(out)
	if domain, err := dkimtest.Verify(signed, txt); err != nil || domain != "shop.example.org" {
		t.Fatalf("signed by %q: %v", domain, err)
	}
	if !strings.HasSuffix(signed, mail) {
		t.Error("the message itself was changed")
	}
	// A receiver sees a server on the way fold a line or add a trace field.
	if _, err := dkimtest.Verify("Received: from here\r\n"+strings.Replace(signed, "A long\r\n subject", "A long subject", 1), txt); err != nil {
		t.Errorf("a harmless change breaks the signature: %v", err)
	}
	for what, changed := range map[string]string{
		"another sender":    strings.Replace(signed, "no-reply@", "owner@", 1),
		"a second sender":   strings.Replace(signed, "\r\nTo:", "\r\nFrom: <a@example.com>\r\nTo:", 1),
		"an answer address": strings.Replace(signed, "\r\nTo:", "\r\nReply-To: <a@example.com>\r\nTo:", 1),
		"another text":      strings.Replace(signed, "Hello", "Hullo", 1),
	} {
		if _, err := dkimtest.Verify(changed, txt); err == nil {
			t.Errorf("%s passes", what)
		}
	}
}

func TestSignRefusesAMessageWithoutOneSender(t *testing.T) {
	for _, message := range []string{"Subject: x\r\n\r\nbody", "From: <a@example.org>\r\nFrom: <b@example.org>\r\n\r\nbody", "From: <a@example.org>\r\n", "From: <a@example.org>\r\nnothing\r\n\r\n"} {
		if _, err := (&Signer{}).Sign([]byte(message), time.Unix(1, 0)); err == nil {
			t.Errorf("signed %q", message)
		}
	}
}
