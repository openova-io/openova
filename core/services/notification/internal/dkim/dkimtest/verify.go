// Package dkimtest reads a signed mail the way a receiving server does. It
// shares no code with the signer, so a mistake there does not hide here.
package dkimtest

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	folded   = regexp.MustCompile(`\r\n([ \t])`)
	blanks   = regexp.MustCompile(`[ \t]+`)
	lineEnds = regexp.MustCompile(`[ \t]+\r\n`)
	lastEnds = regexp.MustCompile(`(\r\n)*$`)
	valueOfB = regexp.MustCompile(`(;[ \t\r\n]*b=)[^;]*`)
)

// Verify checks the first DKIM-Signature of the message with the record that
// txt returns for its name, and returns the domain that signed.
func Verify(message string, txt func(name string) string) (string, error) {
	head, body, ok := strings.Cut(message, "\r\n\r\n")
	if !ok {
		return "", errors.New("no end of the header")
	}
	fields := strings.Split(folded.ReplaceAllString(head, "$1"), "\r\n")
	own := ""
	for _, field := range fields {
		if strings.HasPrefix(strings.ToLower(field), "dkim-signature:") {
			own = field
			break
		}
	}
	tags := tagsOf(own[strings.Index(own, ":")+1:])
	if tags["v"] != "1" || tags["a"] != "rsa-sha256" || tags["c"] != "relaxed/relaxed" {
		return "", errors.New("no signature of the expected kind")
	}

	body = blanks.ReplaceAllString(lineEnds.ReplaceAllString(body, "\r\n"), " ")
	if body = lastEnds.ReplaceAllString(body, ""); body != "" {
		body += "\r\n"
	}
	sum := sha256.Sum256([]byte(body))
	if base64.StdEncoding.EncodeToString(sum[:]) != tags["bh"] {
		return "", errors.New("the body was changed")
	}

	var signed strings.Builder
	used := make([]bool, len(fields))
	for _, name := range strings.Split(tags["h"], ":") {
		for i := len(fields) - 1; i >= 0; i-- {
			if !used[i] && strings.HasPrefix(strings.ToLower(fields[i]), name+":") {
				used[i] = true
				signed.WriteString(relaxed(fields[i]) + "\r\n")
				break
			}
		}
	}
	signed.WriteString(relaxed(valueOfB.ReplaceAllString(own, "$1")))

	record := tagsOf(txt(tags["s"] + "._domainkey." + tags["d"]))
	der, err := base64.StdEncoding.DecodeString(record["p"])
	if err != nil {
		return "", fmt.Errorf("the record: %w", err)
	}
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", fmt.Errorf("the record: %w", err)
	}
	public, ok := key.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("the record holds another kind of key")
	}
	raw, err := base64.StdEncoding.DecodeString(tags["b"])
	if err != nil {
		return "", fmt.Errorf("the signature: %w", err)
	}
	digest := sha256.Sum256([]byte(signed.String()))
	if err := rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], raw); err != nil {
		return "", errors.New("the signature does not fit the header")
	}
	return tags["d"], nil
}

func relaxed(field string) string {
	name, value, _ := strings.Cut(field, ":")
	return strings.ToLower(strings.TrimSpace(name)) + ":" + strings.TrimSpace(blanks.ReplaceAllString(value, " "))
}

func tagsOf(s string) map[string]string {
	tags := map[string]string{}
	for _, tag := range strings.Split(s, ";") {
		name, value, _ := strings.Cut(tag, "=")
		tags[strings.TrimSpace(name)] = strings.Join(strings.Fields(value), "")
	}
	return tags
}
