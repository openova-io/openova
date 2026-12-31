package catalogue

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const order = `{
	"defaultLanguage": "en",
	"values": {
		"name":  {"type": "string", "pattern": "[^\\n]{1,60}"},
		"count": {"type": "integer", "minimum": 1, "maximum": 99},
		"link":  {"type": "link", "hosts": ["shop.example.org"]}
	},
	"texts": {
		"en": {"subject": "Your order at {{caller}}", "text": "Dear {{name}},\n{{count}} things are ready: {{link}}"},
		"de": {"subject": "Ihre Bestellung", "text": "{{name}}: {{count}}, {{link}}"}
	}
}`

func product(t *testing.T, definition string) *Product {
	t.Helper()
	p, err := NewProduct("acme", "order-ready", []byte(definition))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func orderValues(name, count, link string) map[string]json.RawMessage {
	quoted := func(s string) json.RawMessage { b, _ := json.Marshal(s); return b }
	return map[string]json.RawMessage{"name": quoted(name), "count": json.RawMessage(count), "link": quoted(link)}
}

const goodLink = "https://shop.example.org/orders/7?a=1&b=2"

func TestProductRendersItsTextWithTheCallersName(t *testing.T) {
	p := product(t, order)
	m := channel.Message{CallerName: "Acme Shop", Operator: "Example Cloud",
		Request: notice.Request{Notice: "order-ready", Language: "en", Values: orderValues(`<b>Ann</b> {{link}}`, "3", goodLink)}}
	got, err := p.Render("mail", m)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "Your order at Acme Shop" {
		t.Errorf("subject %q", got.Subject)
	}
	// A value that looks like a placeholder stays what it is.
	if want := "Dear <b>Ann</b> {{link}},\n3 things are ready: " + goodLink; !strings.HasPrefix(got.Text, want) {
		t.Errorf("text %q", got.Text)
	}
	if !strings.Contains(got.Text, "Acme Shop | acme | Example Cloud") {
		t.Errorf("the text does not say who sent it: %q", got.Text)
	}
	if strings.Contains(got.HTML, "<b>") || !strings.Contains(got.HTML, "&lt;b&gt;Ann") || !strings.Contains(got.HTML, "a=1&amp;b=2") {
		t.Errorf("a value is not escaped: %q", got.HTML)
	}
	for language, want := range map[string]string{"de": "Ihre Bestellung", "de-AT": "Ihre Bestellung", "fr": "Your order at Acme Shop"} {
		m.Request.Language = language
		if got, err := p.Render("mail", m); err != nil || got.Subject != want {
			t.Errorf("%s: %q, %v", language, got.Subject, err)
		}
	}
}

func TestProductChecksItsValues(t *testing.T) {
	p := product(t, order)
	if err := p.Check(orderValues("Ann", "3", goodLink)); err != nil {
		t.Fatal(err)
	}
	extra := orderValues("Ann", "3", goodLink)
	extra["other"] = json.RawMessage(`"x"`)
	missing := orderValues("Ann", "3", goodLink)
	delete(missing, "name")
	for what, v := range map[string]map[string]json.RawMessage{
		"an undeclared value":     extra,
		"a missing value":         missing,
		"a line break":            orderValues("Ann\nBcc: x", "3", goodLink),
		"a link as text":          orderValues("https://elsewhere.example.com", "3", goodLink),
		"too many":                orderValues("Ann", "100", goodLink),
		"too few":                 orderValues("Ann", "0", goodLink),
		"a fraction":              orderValues("Ann", "1.5", goodLink),
		"text for a number":       orderValues("Ann", `"3"`, goodLink),
		"another host":            orderValues("Ann", "3", "https://elsewhere.example.com/"),
		"a host that begins well": orderValues("Ann", "3", "https://shop.example.org.example.com/"),
		"a user before the host":  orderValues("Ann", "3", "https://shop.example.org@example.com/"),
		"a port":                  orderValues("Ann", "3", "https://shop.example.org:8443/"),
		"no encryption":           orderValues("Ann", "3", "http://shop.example.org/"),
		"a script":                orderValues("Ann", "3", "javascript:alert(1)"),
	} {
		if err := p.Check(v); !errors.Is(err, ErrInvalidValues) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestDefinitionIsRefused(t *testing.T) {
	change := func(old, now string) string {
		if !strings.Contains(order, old) {
			t.Fatalf("the definition has no %s", old)
		}
		return strings.Replace(order, old, now, 1)
	}
	for what, definition := range map[string]string{
		"not JSON":                    `{`,
		"no text":                     `{"defaultLanguage": "en", "texts": {}}`,
		"no text in the default":      change(`"defaultLanguage": "en"`, `"defaultLanguage": "fr"`),
		"a value in the subject":      change(`Your order at {{caller}}`, `Your order {{name}}`),
		"a value that is not there":   change(`Dear {{name}}`, `Dear {{surname}}`),
		"a line break in the subject": change(`Ihre Bestellung`, `Ihre\r\nBcc: x`),
		"an unknown kind":             change(`"type": "integer"`, `"type": "html"`),
		"a string without a pattern":  change(`, "pattern": "[^\\n]{1,60}"`, ``),
		"a pattern that is none":      change(`[^\\n]{1,60}`, `(`),
		"a link to any host":          change(`"hosts": ["shop.example.org"]`, `"hosts": []`),
		"a link to every host":        change(`shop.example.org`, `*`),
		"the caller's name as value":  change(`"count": {`, `"caller": {`),
	} {
		if _, err := NewProduct("acme", "order-ready", []byte(definition)); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, name := range []string{"", "Order", "order ready", "../x", strings.Repeat("a", 200)} {
		if _, err := NewProduct("acme", name, []byte(order)); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("the name %q: %v", name, err)
		}
	}
}

// withPatterns is a type with count values that all have this pattern.
func withPatterns(count int, pattern string) []byte {
	d := Definition{DefaultLanguage: "en", Values: map[string]ValueRule{},
		Texts: map[string]Text{"en": {Subject: "Hello", Text: "Hello"}}}
	for i := range count {
		d.Values[fmt.Sprintf("v%d", i)] = ValueRule{Type: "string", Pattern: pattern}
	}
	raw, _ := json.Marshal(d)
	return raw
}

// A short pattern can compile to a large program, and any product may register
// one: what a definition can cost is limited, not only how long it is.
func TestPatternsAreLimitedByWhatTheyCost(t *testing.T) {
	for _, tc := range []struct {
		count   int
		pattern string
		ok      bool
	}{
		{1, `[A-Za-z]+`, true},
		{20, `[^\n]{1,200}`, true},
		{2, `[\pL ]{1,100}`, true},
		{1, `[A-Z]{3}-[0-9]{4,12}(/[a-z]{2})?`, true},
		{20, `(?:a{1,1000}){0,1}[^\n]{1,1000}`, false},
		{6, `[^\n]{1,1000}`, false},
		{1, `\pL{1,1000}`, false},
		{1, `(?:[^\n]{1,1000}){0,1}(?:x{500,}|y{1000}|(z{31}){32}){1}` + strings.Repeat(`[^\n]{1,1000}`, 9), false},
	} {
		raw := withPatterns(tc.count, tc.pattern)
		if _, err := NewProduct("acme", "order-ready", raw); (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalidDefinition)) {
			t.Errorf("%d x %s: %v, want accepted %v", tc.count, tc.pattern, err, tc.ok)
		}
	}
}

// The largest definitions that are accepted: 50 of them are the list of one
// caller, and one is checked with each notice.
func TestTheLargestDefinitionsStaySmallInMemory(t *testing.T) {
	const mebibyte = 1 << 20
	memory := func() (held, allocated uint64) {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc, m.TotalAlloc
	}
	for _, tc := range []struct {
		count          int
		pattern, value string
	}{
		{5, `[^\n]{1,999}`, "a"},
		{20, `[^\n]{1,249}`, "a"},
		{1, `\pL{1,230}`, "a"},
		{1, `\pL{230}`, strings.Repeat("a", 230)},
		{1, `(?i:` + strings.Repeat("k", 190) + `){52}`, ""},
	} {
		raw := withPatterns(tc.count, tc.pattern)
		before, _ := memory()
		var list []*Product
		for range 50 {
			p, err := NewProduct("acme", "order-ready", raw)
			if err != nil {
				t.Fatalf("%d x %.20s: %v", tc.count, tc.pattern, err)
			}
			list = append(list, p)
		}
		after, start := memory()
		if held := int64(after) - int64(before); held > 5*mebibyte { //nolint:gosec // far below the limit of int64
			t.Errorf("%d x %.20s: a list of 50 types holds %d MiB", tc.count, tc.pattern, held/mebibyte)
		}
		values := map[string]json.RawMessage{}
		for name := range list[0].Schema() {
			values[name], _ = json.Marshal(tc.value)
		}
		if err := list[0].Check(values); (err == nil) != (tc.value != "") {
			t.Errorf("%d x %.20s: %v", tc.count, tc.pattern, err)
		}
		if _, end := memory(); end-start > 16*mebibyte {
			t.Errorf("%d x %.20s: one check allocates %d MiB", tc.count, tc.pattern, (end-start)/mebibyte)
		}
		runtime.KeepAlive(list)
	}
}

type outlet struct {
	channel.Channel
	name string
}

func (o outlet) Name() string                  { return o.name }
func (o outlet) Carries(notice.Recipient) bool { return true }

// A parent would need the text of the product, and a child brings no text to
// its parent.
func TestProductNeverGoesThroughTheParent(t *testing.T) {
	got := product(t, order).Offers([]channel.Channel{outlet{name: Parent}, outlet{name: "mail"}}, notice.Recipient{Mail: "a@example.org"})
	if len(got) != 1 || got[0].Name() != "mail" {
		t.Errorf("%d channels offered", len(got))
	}
}
