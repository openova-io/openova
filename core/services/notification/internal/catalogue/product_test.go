package catalogue

import (
	"encoding/json"
	"errors"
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
