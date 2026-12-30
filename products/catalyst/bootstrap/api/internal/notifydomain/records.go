// Package notifydomain publishes the DNS records of the domains that the
// Sovereign's mail server sends from: the domain of the notification service
// (ADR-0044 N12; records.go, publish.go) and the Sovereign's own domain (own.go).
// It reads what the chart of the mail server and its setup Job left in the
// records ConfigMap.
package notifydomain

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// The data keys of the records ConfigMap (platform/stalwart-sovereign/chart):
// the chart renders the first, its setup Job writes the second.
const (
	KeyDomain = "notify.json"
	KeyDKIM   = "notify-dkim.json"
)

// ttl is short, so that a changed DKIM selector or sending address is seen soon.
const ttl = 300

// maxTXTString is the length limit of one character-string of a TXT record
// (RFC 1035 section 3.3.14); an RSA key needs more than one.
const maxTXTString = 255

var (
	// ErrNotOffered: the ConfigMap describes no notify domain.
	ErrNotOffered = errors.New("notifydomain: the records ConfigMap names no notify domain")
	// ErrNotReady: the setup Job has not written the DKIM keys of the domain
	// yet. No record is given then: mail that DMARC rejects for want of a
	// signature must not be announced.
	ErrNotReady = errors.New("notifydomain: the setup job has not written the DKIM keys yet")
)

type domainDoc struct {
	Domain     string   `json:"domain"`
	MailHost   string   `json:"mailHost"`
	MXPriority int      `json:"mxPriority"`
	SPF        string   `json:"spf"`
	DMARC      string   `json:"dmarc"`
	Selectors  []string `json:"selectors"`
}

type dkimDoc struct {
	Domain  string `json:"domain"`
	Records []struct {
		Selector string `json:"selector"`
		Value    string `json:"value"`
		// Retire is the Unix time from which nobody needs the key any more. 0:
		// the server signs with it, or is about to.
		Retire int64 `json:"retire,omitempty"`
	} `json:"records"`
}

var (
	hostName  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	dkimValue = regexp.MustCompile(`^v=DKIM1;[A-Za-z0-9=; ]* p=[A-Za-z0-9+/]+=*$`)
	// txtValue has no quote and no backslash, so quoting needs no escape.
	txtValue = regexp.MustCompile(`^[ !#-\[\]-~]+$`)
)

// Records gives the five record sets of the notify domain from the data of the
// records ConfigMap: MX, SPF, one DKIM key for each of the two selectors, DMARC.
// It refuses data that would weaken them: an SPF record that does not end in
// -all, a DMARC policy other than reject with strict alignment, a missing key.
func Records(data map[string]string) ([]powerdns.RRSet, error) {
	if strings.TrimSpace(data[KeyDomain]) == "" {
		return nil, ErrNotOffered
	}
	var d domainDoc
	if err := json.Unmarshal([]byte(data[KeyDomain]), &d); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyDomain, err)
	}
	if err := d.check(); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyDomain, err)
	}
	if strings.TrimSpace(data[KeyDKIM]) == "" {
		return nil, ErrNotReady
	}
	var k dkimDoc
	if err := json.Unmarshal([]byte(data[KeyDKIM]), &k); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyDKIM, err)
	}
	if k.Domain != d.Domain {
		// The domain was changed and the Job has not run again.
		return nil, ErrNotReady
	}

	sets := []powerdns.RRSet{
		set(d.Domain, "MX", fmt.Sprintf("%d %s.", d.MXPriority, d.MailHost)),
		set(d.Domain, "TXT", quote(d.SPF)),
	}
	for _, sel := range d.Selectors {
		value := ""
		for _, r := range k.Records {
			if r.Selector == sel {
				value = r.Value
			}
		}
		if value == "" {
			return nil, ErrNotReady
		}
		if !dkimValue.MatchString(value) {
			return nil, fmt.Errorf("notifydomain: %s: selector %q holds no DKIM key record", KeyDKIM, sel)
		}
		sets = append(sets, set(sel+"._domainkey."+d.Domain, "TXT", quote(value)))
	}
	return append(sets, set("_dmarc."+d.Domain, "TXT", quote(d.DMARC))), nil
}

func (d domainDoc) check() error {
	switch {
	case !hostName.MatchString(d.Domain):
		return fmt.Errorf("domain %q is no domain name", d.Domain)
	case !hostName.MatchString(d.MailHost):
		return fmt.Errorf("mailHost %q is no host name", d.MailHost)
	case d.MXPriority < 0 || d.MXPriority > 65535:
		return fmt.Errorf("mxPriority %d is out of range", d.MXPriority)
	case !txtValue.MatchString(d.SPF) || !strings.HasPrefix(d.SPF, "v=spf1 ") || !strings.HasSuffix(d.SPF, " -all"):
		return errors.New("spf is not a v=spf1 record that ends in -all")
	case !txtValue.MatchString(d.DMARC) || !strictDMARC(d.DMARC):
		return errors.New("dmarc is not p=reject with adkim=s, aspf=s and a report address")
	case len(d.Selectors) != 2 || d.Selectors[0] == d.Selectors[1]:
		return errors.New("selectors are not two different names")
	}
	for _, s := range d.Selectors {
		if !hostName.MatchString(s + ".x") {
			return fmt.Errorf("selector %q is no DNS label", s)
		}
	}
	return nil
}

func strictDMARC(v string) bool {
	tags := strings.Split(v, ";")
	for i := range tags {
		tags[i] = strings.TrimSpace(tags[i])
	}
	return tags[0] == "v=DMARC1" && slices.Contains(tags, "p=reject") &&
		slices.Contains(tags, "adkim=s") && slices.Contains(tags, "aspf=s") &&
		slices.ContainsFunc(tags, func(t string) bool { return strings.HasPrefix(t, "rua=mailto:") && strings.Contains(t, "@") })
}

func set(name, typ, content string) powerdns.RRSet {
	return powerdns.RRSet{
		Name: name + ".", Type: typ, TTL: ttl, ChangeType: "REPLACE",
		Records: []powerdns.Record{{Content: content}},
	}
}

// quote gives the zone-file form of a TXT value: quoted strings of at most 255
// characters, which a reader joins without a space.
func quote(v string) string {
	var parts []string
	for part := range slices.Chunk([]byte(v), maxTXTString) {
		parts = append(parts, `"`+string(part)+`"`)
	}
	return strings.Join(parts, " ")
}
