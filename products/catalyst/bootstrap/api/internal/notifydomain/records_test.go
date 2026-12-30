package notifydomain

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// The two documents as platform/stalwart-sovereign/chart writes them;
// chart/tests/notify-domain.sh holds the same shape on the other side.
const domainJSON = `{
  "domain": "notify.example.org",
  "mailHost": "mail.sov.example.org",
  "mxPriority": 10,
  "spf": "v=spf1 a:mail.sov.example.org -all",
  "dmarc": "v=DMARC1; p=reject; adkim=s; aspf=s; rua=mailto:dmarc@sov.example.org",
  "selectors": ["a","b"]
}`

var rsaKey = strings.Repeat("Ab1+", 98) // 392 characters, as a key of 2048 bits has

func dkimJSON() string {
	return `{"domain":"notify.example.org","records":[` +
		`{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=` + rsaKey + `"},` +
		`{"selector":"b","value":"v=DKIM1; k=ed25519; h=sha256; p=c3RhbmRpbg=="}]}`
}

func rr(name, typ, content string) powerdns.RRSet {
	return powerdns.RRSet{Name: name, Type: typ, TTL: 300, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: content}}}
}

func TestRecords(t *testing.T) {
	got, err := Records(map[string]string{KeyDomain: domainJSON, KeyDKIM: dkimJSON(), "records.json": "{}"})
	if err != nil {
		t.Fatal(err)
	}
	rsa := "v=DKIM1; k=rsa; h=sha256; p=" + rsaKey
	want := []powerdns.RRSet{
		rr("notify.example.org.", "MX", "10 mail.sov.example.org."),
		rr("notify.example.org.", "TXT", `"v=spf1 a:mail.sov.example.org -all"`),
		rr("a._domainkey.notify.example.org.", "TXT", `"`+rsa[:255]+`" "`+rsa[255:]+`"`),
		rr("b._domainkey.notify.example.org.", "TXT", `"v=DKIM1; k=ed25519; h=sha256; p=c3RhbmRpbg=="`),
		rr("_dmarc.notify.example.org.", "TXT", `"v=DMARC1; p=reject; adkim=s; aspf=s; rua=mailto:dmarc@sov.example.org"`),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records:\n got %v\nwant %v", got, want)
	}
}

func TestRecordsNotOfferedAndNotReady(t *testing.T) {
	for name, c := range map[string]struct {
		data map[string]string
		want error
	}{
		"no notify domain":          {map[string]string{"records.json": "{}"}, ErrNotOffered},
		"job has not run":           {map[string]string{KeyDomain: domainJSON}, ErrNotReady},
		"keys of a former domain":   {map[string]string{KeyDomain: domainJSON, KeyDKIM: strings.Replace(dkimJSON(), "notify.example.org", "old.example.org", 1)}, ErrNotReady},
		"keys of a former selector": {map[string]string{KeyDomain: domainJSON, KeyDKIM: strings.Replace(dkimJSON(), `"selector":"b"`, `"selector":"c"`, 1)}, ErrNotReady},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Records(c.data)
			if !errors.Is(err, c.want) || got != nil {
				t.Fatalf("got %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestRecordsRefusesWeakOrBrokenData(t *testing.T) {
	for name, c := range map[string]struct{ key, from, to string }{
		"domain is no json":       {KeyDomain, "{", ""},
		"spf softfail":            {KeyDomain, "-all", "~all"},
		"spf with a quote":        {KeyDomain, "v=spf1 a", `v=spf1 \" a`},
		"dmarc quarantine":        {KeyDomain, "p=reject", "p=quarantine"},
		"dmarc relaxed dkim":      {KeyDomain, "adkim=s", "adkim=r"},
		"dmarc relaxed spf":       {KeyDomain, "aspf=s", "aspf=r"},
		"dmarc without a report":  {KeyDomain, "rua=mailto:", "ruf=mailto:"},
		"domain with a dot":       {KeyDomain, "notify.example.org", "notify.example.org."},
		"mail host is no name":    {KeyDomain, `"mail.sov.example.org"`, `"mail sov"`},
		"mx priority":             {KeyDomain, "10", "70000"},
		"one selector":            {KeyDomain, `["a","b"]`, `["a"]`},
		"the same selector twice": {KeyDomain, `["a","b"]`, `["a","a"]`},
		"selector is no label":    {KeyDomain, `["a","b"]`, `["a","b_"]`},
		"dkim is no json":         {KeyDKIM, "{", ""},
		"dkim without a key":      {KeyDKIM, "p=c3RhbmRpbg==", "p="},
		"dkim with another value": {KeyDKIM, "v=DKIM1; k=ed", "v=spf1; k=ed"},
	} {
		t.Run(name, func(t *testing.T) {
			data := map[string]string{KeyDomain: domainJSON, KeyDKIM: dkimJSON()}
			changed := strings.Replace(data[c.key], c.from, c.to, 1)
			if changed == data[c.key] {
				t.Fatal("the change is not in the document")
			}
			data[c.key] = changed
			if got, err := Records(data); err == nil || errors.Is(err, ErrNotReady) || got != nil {
				t.Fatalf("got %v, %v; want a refusal", got, err)
			}
		})
	}
}
