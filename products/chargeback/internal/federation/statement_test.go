package federation

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const testInstance = "6f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e5f"

var testToday = time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)

func statementBody(day string, revision string, lines string) string {
	return `{"schema":"` + Schema + `","instanceId":"` + testInstance + `","day":"` + day + `","revision":` + revision + `,"lines":` + lines + `}`
}

// A signature made with the link secret verifies; the same body under
// another secret, a changed body, a header of another form or an empty
// secret does not.
func TestVerifySignature(t *testing.T) {
	secret := []byte("link-secret-of-the-child")
	body := []byte(statementBody("2026-12-12", "1", `[]`))
	sig := Sign(secret, body)
	if !strings.HasPrefix(sig, "sha256=") || len(sig) != len("sha256=")+64 {
		t.Fatalf("signature %q is not sha256=<64 hex>", sig)
	}
	if !Verify(secret, body, sig) {
		t.Fatal("the signature made with the secret does not verify")
	}
	cases := map[string]struct {
		secret []byte
		body   []byte
		header string
	}{
		"another secret":    {[]byte("another-secret"), body, sig},
		"a changed body":    {secret, []byte(statementBody("2026-12-12", "2", `[]`)), sig},
		"no prefix":         {secret, body, strings.TrimPrefix(sig, "sha256=")},
		"another algorithm": {secret, body, "sha1=" + strings.TrimPrefix(sig, "sha256=")},
		"a short sum":       {secret, body, sig[:len(sig)-2]},
		"a long sum":        {secret, body, sig + "00"},
		"not hex":           {secret, body, "sha256=" + strings.Repeat("z", 64)},
		"an empty header":   {secret, body, ""},
		"an empty secret":   {nil, body, Sign(nil, body)},
	}
	for name, c := range cases {
		if Verify(c.secret, c.body, c.header) {
			t.Errorf("%s: verified, want refused", name)
		}
	}
}

// A well-formed statement parses into its fields, and its Date is the UTC
// midnight of its day; a statement for today is accepted.
func TestParseAcceptsAWellFormedStatement(t *testing.T) {
	body := statementBody("2026-12-13", "3", `[{"sku":"k8s.vcpu","unit":"vcpu-hour","quantity":"48.5"},{"sku":"plan.s","unit":"hour","quantity":"24"}]`)
	st, err := Parse([]byte(body), testInstance, testToday)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if st.InstanceID != testInstance || st.Day != "2026-12-13" || st.Revision != 3 || len(st.Lines) != 2 {
		t.Fatalf("parsed %+v", st)
	}
	if st.Lines[0] != (Line{SKU: "k8s.vcpu", Unit: "vcpu-hour", Quantity: "48.5"}) {
		t.Fatalf("line 1 = %+v", st.Lines[0])
	}
	if want := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC); !st.Date().Equal(want) {
		t.Fatalf("Date = %v, want %v", st.Date(), want)
	}
	empty, err := Parse([]byte(statementBody("2026-12-01", "1", `[]`)), testInstance, testToday)
	if err != nil || len(empty.Lines) != 0 {
		t.Fatalf("a day without usage: %+v, %v", empty, err)
	}
}

// Every body not of the form is ErrInvalid, each for its own reason.
func TestParseRejects(t *testing.T) {
	line := func(sku, unit, qty string) string {
		return `[{"sku":"` + sku + `","unit":"` + unit + `","quantity":"` + qty + `"}]`
	}
	many := make([]string, MaxLines+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"sku":"s%d","unit":"u","quantity":"1"}`, i)
	}
	cases := map[string]string{
		"not json":                  `{`,
		"two statements":            statementBody("2026-12-12", "1", `[]`) + statementBody("2026-12-12", "2", `[]`),
		"trailing data":             statementBody("2026-12-12", "1", `[]`) + ` x`,
		"an unknown field":          strings.Replace(statementBody("2026-12-12", "1", `[]`), `"day"`, `"customer":"acme","day"`, 1),
		"an unknown line field":     statementBody("2026-12-12", "1", `[{"sku":"a","unit":"u","quantity":"1","price":"9"}]`),
		"another schema":            strings.Replace(statementBody("2026-12-12", "1", `[]`), Schema, "openova.io/usage-statement/v2", 1),
		"another instance":          strings.Replace(statementBody("2026-12-12", "1", `[]`), testInstance, "7f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e5f", 1),
		"an instance in upper case": strings.Replace(statementBody("2026-12-12", "1", `[]`), testInstance, strings.ToUpper(testInstance), 1),
		"a day not a date":          statementBody("2026-02-30", "1", `[]`),
		"a day with a time":         statementBody("2026-12-12T00:00:00Z", "1", `[]`),
		"a day after today":         statementBody("2026-12-14", "1", `[]`),
		"revision zero":             statementBody("2026-12-12", "0", `[]`),
		"a negative revision":       statementBody("2026-12-12", "-1", `[]`),
		"a revision past int32":     statementBody("2026-12-12", "2147483648", `[]`),
		"a fractional revision":     statementBody("2026-12-12", "1.5", `[]`),
		"no lines":                  statementBody("2026-12-12", "1", `null`),
		"too many lines":            statementBody("2026-12-12", "1", "["+strings.Join(many, ",")+"]"),
		"an empty sku":              statementBody("2026-12-12", "1", line("", "u", "1")),
		"a sku with spaces around":  statementBody("2026-12-12", "1", line(" a", "u", "1")),
		"a sku with a control":      statementBody("2026-12-12", "1", line(`a\u0007`, "u", "1")),
		"a sku too long":            statementBody("2026-12-12", "1", line(strings.Repeat("a", 129), "u", "1")),
		"a sku twice":               statementBody("2026-12-12", "1", `[{"sku":"a","unit":"u","quantity":"1"},{"sku":"a","unit":"u","quantity":"2"}]`),
		"an empty unit":             statementBody("2026-12-12", "1", line("a", "", "1")),
		"a unit too long":           statementBody("2026-12-12", "1", line("a", strings.Repeat("u", 33), "1")),
		"a negative quantity":       statementBody("2026-12-12", "1", line("a", "u", "-1")),
		"a quantity in exponent":    statementBody("2026-12-12", "1", line("a", "u", "1e3")),
		"a quantity too precise":    statementBody("2026-12-12", "1", line("a", "u", "1.1234567")),
		"a quantity too large":      statementBody("2026-12-12", "1", line("a", "u", "123456789012345")),
		"an empty quantity":         statementBody("2026-12-12", "1", line("a", "u", "")),
		"a quantity as a number":    statementBody("2026-12-12", "1", `[{"sku":"a","unit":"u","quantity":1}]`),
	}
	for name, body := range cases {
		if _, err := Parse([]byte(body), testInstance, testToday); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

// The body hash tells two bodies apart, is stable for one, and is the
// SHA-256 of the exact bytes in lower-case hex.
func TestBodyHash(t *testing.T) {
	a, b := []byte(statementBody("2026-12-12", "1", `[]`)), []byte(statementBody("2026-12-12", "1", ` []`))
	again := append([]byte(nil), a...)
	if BodyHash(a) != BodyHash(again) || BodyHash(a) == BodyHash(b) {
		t.Fatalf("BodyHash a=%s again=%s b=%s", BodyHash(a), BodyHash(again), BodyHash(b))
	}
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := BodyHash(nil); got != emptySHA256 {
		t.Fatalf("BodyHash(empty) = %s, want %s", got, emptySHA256)
	}
}
