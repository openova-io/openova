package catalogue

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// ErrInvalidDefinition refuses a notice type that a product registers. The text
// behind it names a field, never what stands in it.
var ErrInvalidDefinition = errors.New("invalid-definition")

const (
	maxLanguages    = 10
	maxValues       = 20
	maxPattern      = 200
	maxValueLength  = 2000
	maxSubject      = 150
	maxProductText  = 8000
	maxRenderedText = 64 << 10
)

var (
	typeName     = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	languageName = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8})*$`)
	valueName    = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,39}$`)
	hostName     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	placeholder  = regexp.MustCompile(`\{\{([A-Za-z0-9]+)\}\}`)
)

// Definition is a notice type as a product registers it: its texts and the
// schema of its values.
type Definition struct {
	Credential      bool                 `json:"credential,omitempty"`
	DefaultLanguage string               `json:"defaultLanguage"`
	Values          map[string]ValueRule `json:"values,omitempty"`
	Texts           map[string]Text      `json:"texts"` // by language, in lower case
}

// ValueRule is what one value must be. A string has a pattern that the whole
// value must match, an integer its two limits, and a link the hosts it may
// point to.
type ValueRule struct {
	Type    string   `json:"type"`
	Pattern string   `json:"pattern,omitempty"`
	Minimum *int64   `json:"minimum,omitempty"`
	Maximum *int64   `json:"maximum,omitempty"`
	Hosts   []string `json:"hosts,omitempty"`
}

// Text is one language of a definition. The subject may name {{caller}} only;
// the text also {{<value>}}. It is plain text: the service makes the page.
type Text struct {
	Subject string `json:"subject"`
	Text    string `json:"text"`
}

// Product is one notice type of a product, ready to check and to render. No
// template of a product is ever executed: its placeholders are replaced.
type Product struct {
	Type
	organization string
	definition   Definition
	patterns     map[string]*regexp.Regexp
}

var _ channel.Renderer = (*Product)(nil)

// NewProduct reads a definition. The same check runs when a product registers
// and when a stored definition is used.
func NewProduct(organization, name string, raw []byte) (*Product, error) {
	var d Definition
	if json.Unmarshal(raw, &d) != nil {
		return nil, bad("the body")
	}
	if len(name) > 63 || !typeName.MatchString(name) {
		return nil, bad("name")
	}
	p := &Product{
		Type: Type{Name: name, Credential: d.Credential, Channels: []string{mail},
			DefaultLanguage: d.DefaultLanguage},
		organization: organization, definition: d, patterns: map[string]*regexp.Regexp{},
	}
	if len(d.Values) > maxValues {
		return nil, bad("values")
	}
	for value, r := range d.Values {
		if !valueName.MatchString(value) || value == "caller" {
			return nil, bad("values: a name")
		}
		if err := p.addRule(value, r); err != nil {
			return nil, err
		}
	}
	if _, ok := d.Texts[d.DefaultLanguage]; !ok || len(d.Texts) > maxLanguages {
		return nil, bad("texts")
	}
	for lang, t := range d.Texts {
		if len(lang) > 35 || !languageName.MatchString(lang) {
			return nil, bad("texts: a language")
		}
		if len(t.Subject) > maxSubject || strings.TrimSpace(t.Subject) == "" || t.Subject != oneLine(t.Subject) ||
			!p.onlyNames(t.Subject, false) {
			return nil, bad("texts." + lang + ".subject")
		}
		if len(t.Text) > maxProductText || strings.TrimSpace(t.Text) == "" || !p.onlyNames(t.Text, true) ||
			strings.ContainsFunc(strings.ReplaceAll(t.Text, "\r\n", "\n"), func(r rune) bool { return r != '\n' && r != '\t' && unicode.IsControl(r) }) {
			return nil, bad("texts." + lang + ".text")
		}
		p.Languages = append(p.Languages, lang)
	}
	slices.Sort(p.Languages)
	return p, nil
}

func bad(field string) error { return fmt.Errorf("%w: %s", ErrInvalidDefinition, field) }

func (p *Product) addRule(value string, r ValueRule) error {
	wrong := bad("values." + value)
	switch r.Type {
	case "string":
		if r.Pattern == "" || len(r.Pattern) > maxPattern || strings.ContainsFunc(r.Pattern, unicode.IsControl) ||
			r.Minimum != nil || r.Maximum != nil || r.Hosts != nil {
			return wrong
		}
		// Compiled alone first: a pattern must not close the group around it.
		if _, err := regexp.Compile(r.Pattern); err != nil {
			return wrong
		}
		whole, err := regexp.Compile(`^(?:` + r.Pattern + `)$`)
		if err != nil {
			return wrong
		}
		p.patterns[value] = whole
	case "integer":
		if r.Minimum == nil || r.Maximum == nil || *r.Minimum > *r.Maximum || r.Pattern != "" || r.Hosts != nil {
			return wrong
		}
	case "link":
		if len(r.Hosts) == 0 || len(r.Hosts) > maxValues || r.Pattern != "" || r.Minimum != nil || r.Maximum != nil {
			return wrong
		}
		for _, host := range r.Hosts {
			if len(host) > 253 || !hostName.MatchString(host) {
				return wrong
			}
		}
	default:
		return wrong
	}
	return nil
}

// onlyNames says whether every {{...}} is a name this text may use.
func (p *Product) onlyNames(text string, values bool) bool {
	for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
		_, declared := p.definition.Values[m[1]]
		if m[1] != "caller" && (!values || !declared) {
			return false
		}
	}
	rest := placeholder.ReplaceAllString(text, "")
	return !strings.Contains(rest, "{{") && !strings.Contains(rest, "}}")
}

// Offers leaves the parent out: a child cannot bring a text to its parent
// (ADR-0044 N11), and the parent does not hold this type.
func (p *Product) Offers(offered []channel.Channel, to notice.Recipient) []channel.Channel {
	return slices.DeleteFunc(p.Type.Offers(offered, to), func(c channel.Channel) bool { return c.Name() == Parent })
}

// Schema is what a caller must give, by name.
func (p *Product) Schema() map[string]ValueRule { return p.definition.Values }

// Check says whether the values are exactly the ones the type declares.
func (p *Product) Check(values map[string]json.RawMessage) error {
	_, err := p.read(values)
	return err
}

func (p *Product) read(values map[string]json.RawMessage) (map[string]string, error) {
	if len(values) != len(p.definition.Values) {
		return nil, ErrInvalidValues
	}
	out := make(map[string]string, len(values))
	for name, r := range p.definition.Values {
		raw, ok := values[name]
		if !ok || string(raw) == "null" {
			return nil, ErrInvalidValues
		}
		if r.Type == "integer" {
			var n int64
			if json.Unmarshal(raw, &n) != nil || n < *r.Minimum || n > *r.Maximum {
				return nil, ErrInvalidValues
			}
			out[name] = fmt.Sprint(n)
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil || len(s) > maxValueLength || strings.ContainsFunc(s, unicode.IsControl) {
			return nil, ErrInvalidValues
		}
		if r.Type == "link" {
			if !points(s, r.Hosts) {
				return nil, ErrInvalidValues
			}
		} else if strings.Contains(s, "://") || !p.patterns[name].MatchString(s) {
			return nil, ErrInvalidValues // a link has its own type, with its hosts
		}
		out[name] = s
	}
	return out, nil
}

// points says whether the link is https to one of the hosts. A user part, a
// port or a blank would let a link look like one to another host.
func points(link string, hosts []string) bool {
	u, err := url.Parse(link)
	return err == nil && u.Scheme == "https" && u.User == nil && slices.Contains(hosts, u.Host) &&
		!strings.ContainsFunc(link, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune(`"<>\`, r) })
}

// Render makes the mail. Its last line says who sends it and is the service's:
// the display name is chosen by the product, the Organization is not.
func (p *Product) Render(channelName string, m channel.Message) (channel.Rendered, error) {
	if channelName != mail {
		return channel.Rendered{}, fmt.Errorf("catalogue: notice %s has no text for the channel %s", p.Name, channelName)
	}
	values, err := p.read(m.Request.Values)
	if err != nil {
		return channel.Rendered{}, err
	}
	for name, v := range values {
		values[name] = oneLine(v)
	}
	caller := oneLine(m.CallerName)
	values["caller"] = caller
	lang := pick(m.Request.Language, p.DefaultLanguage, func(l string) bool { _, ok := p.definition.Texts[l]; return ok })
	t := p.definition.Texts[lang]

	text := replace(strings.ReplaceAll(t.Text, "\r\n", "\n"), values)
	if len(text) > maxRenderedText {
		return channel.Rendered{}, ErrInvalidValues
	}
	sender := caller + " | " + p.organization + " | " + oneLine(m.Operator)
	page := `<!doctype html>
<html lang="` + html.EscapeString(lang) + `"><body>
<div dir="auto">` + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>\n") + `</div>
<hr>
<p><small>` + html.EscapeString(sender) + `</small></p>
</body></html>
`
	return channel.Rendered{
		Subject: replace(t.Subject, map[string]string{"caller": caller}),
		Text:    text + "\n\n-- \n" + sender + "\n",
		HTML:    page,
	}, nil
}

// replace fills the placeholders in one pass, so that a value that looks like a
// placeholder stays what it is.
func replace(text string, values map[string]string) string {
	return placeholder.ReplaceAllStringFunc(text, func(s string) string { return values[s[2:len(s)-2]] })
}
