// Package dkim signs a mail with the key of its sender's domain (RFC 6376,
// rsa-sha256, relaxed/relaxed), and writes the DNS record of that key.
package dkim

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

const foldAt = 72

// signedHeaders are the fields the signature covers. From stands twice and
// Reply-To is named although the service writes none: nobody can add one later
// without breaking the signature.
var signedHeaders = []string{"from", "from", "reply-to", "to", "subject", "date",
	"message-id", "auto-submitted", "mime-version", "content-type"}

// Signer is one domain with its key.
type Signer struct {
	Domain   string
	Selector string
	Key      *rsa.PrivateKey
}

// Record is the value of the TXT record <selector>._domainkey.<domain>.
func Record(key *rsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", fmt.Errorf("dkim: %w", err)
	}
	return "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(der), nil
}

// Sign returns the message with its DKIM-Signature in front. The message has
// CRLF line ends.
func (s *Signer) Sign(message []byte, at time.Time) ([]byte, error) {
	head, body, ok := bytes.Cut(message, []byte("\r\n\r\n"))
	if !ok {
		return nil, errors.New("dkim: the message has no end of its header")
	}
	fields := map[string][]string{}
	for _, field := range unfold(string(head)) {
		name, value, ok := strings.Cut(field, ":")
		if !ok {
			return nil, errors.New("dkim: a line of the header is no field")
		}
		name = strings.ToLower(strings.TrimSpace(name))
		fields[name] = append(fields[name], value)
	}
	if len(fields["from"]) != 1 {
		return nil, errors.New("dkim: the message needs exactly one From")
	}

	bodySum := sha256.Sum256(relaxedBody(body))
	signature := fmt.Sprintf(" v=1; a=rsa-sha256; c=relaxed/relaxed; d=%s; s=%s; t=%d;\r\n h=%s;\r\n bh=%s;\r\n b=",
		s.Domain, s.Selector, at.Unix(), strings.Join(signedHeaders, ":"), base64.StdEncoding.EncodeToString(bodySum[:]))
	signed := sha256.New()
	for _, name := range signedHeaders {
		// The last field of a name comes first; a name without a field adds nothing.
		if left := fields[name]; len(left) > 0 {
			signed.Write([]byte(relaxedField(name, left[len(left)-1]) + "\r\n"))
			fields[name] = left[:len(left)-1]
		}
	}
	signed.Write([]byte(relaxedField("dkim-signature", signature)))
	raw, err := rsa.SignPKCS1v15(rand.Reader, s.Key, crypto.SHA256, signed.Sum(nil))
	if err != nil {
		return nil, fmt.Errorf("dkim: %w", err)
	}

	var out bytes.Buffer
	out.WriteString("DKIM-Signature:" + signature)
	text := base64.StdEncoding.EncodeToString(raw)
	for len(text) > foldAt {
		out.WriteString(text[:foldAt] + "\r\n ")
		text = text[foldAt:]
	}
	out.WriteString(text + "\r\n")
	out.Write(message)
	return out.Bytes(), nil
}

// unfold returns one string for each field of the header.
func unfold(head string) []string {
	var fields []string
	for _, line := range strings.Split(head, "\r\n") {
		if len(fields) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			fields[len(fields)-1] += line
			continue
		}
		fields = append(fields, line)
	}
	return fields
}

func relaxedField(name, value string) string {
	return name + ":" + strings.Trim(oneSpace(strings.ReplaceAll(value, "\r\n", "")), " ")
}

func relaxedBody(body []byte) []byte {
	lines := strings.Split(string(body), "\r\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(oneSpace(line), " ")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// oneSpace turns each run of spaces and tabs into one space.
func oneSpace(s string) string {
	var out strings.Builder
	space := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			space = true
			continue
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		out.WriteByte(s[i])
	}
	if space {
		out.WriteByte(' ')
	}
	return out.String()
}
