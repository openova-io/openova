// Package catalogue holds the notices the service knows: one folder per notice
// with its values, its mark "credential" and its texts, inside the signed
// image (ADR-0044 N11).
package catalogue

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	texttemplate "text/template"
	"unicode"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// The two refusals of a request the catalogue makes. Their texts repeat no
// value.
var (
	ErrUnknownNotice = errors.New("unknown-notice")
	ErrInvalidValues = errors.New("invalid-values")
)

// Parent is the name of the channel that hands a notice to the parent
// Sovereign. It stands in for every channel of a notice: the parent chooses.
const Parent = "parent"

const mail = "mail"

//go:embed notices
var files embed.FS

// Type is one notice of the catalogue.
type Type struct {
	Name            string
	Credential      bool
	Channels        []string // in the order they are tried
	DefaultLanguage string
	Languages       []string
}

// Offers returns the offered channels that may carry this notice to this
// recipient, in the order they are tried.
func (t Type) Offers(offered []channel.Channel, to notice.Recipient) []channel.Channel {
	var out []channel.Channel
	for _, name := range append(slices.Clone(t.Channels), Parent) {
		for _, c := range offered {
			if c.Name() == name && c.Carries(to) {
				out = append(out, c)
			}
		}
	}
	return out
}

// Catalogue is the read-only list of notices. It also renders.
type Catalogue interface {
	channel.Renderer
	Lookup(name string) (Type, error)
	List() []Type
	Schema(name string) map[string]ValueRule
	Check(name string, values map[string]json.RawMessage) error
}

// Embedded is the catalogue of the image.
type Embedded struct {
	entries map[string]entry
}

var _ Catalogue = (*Embedded)(nil)

type entry struct {
	Type
	subjects map[string]*texttemplate.Template // by language; made from a subjectData, so it can hold no value
	values   map[string]rule
	texts    map[string]*texttemplate.Template
	pages    map[string]*htmltemplate.Template
}

// subjectData is all a subject can name: mail servers log subjects, so a value
// of the notice is out of its reach (ADR-0044 N11).
type subjectData struct{ Caller string }

// rule is what one value must be.
type rule struct {
	Type    string `json:"type"`
	Pattern string `json:"pattern"`
	Minimum int64  `json:"minimum"`
	Maximum int64  `json:"maximum"`

	pattern *regexp.Regexp
}

// New returns the catalogue of the image.
func New() (*Embedded, error) {
	root, err := fs.Sub(files, "notices")
	if err != nil {
		return nil, fmt.Errorf("catalogue: %w", err)
	}
	return load(root)
}

func load(root fs.FS) (*Embedded, error) {
	folders, err := fs.ReadDir(root, ".")
	if err != nil {
		return nil, fmt.Errorf("catalogue: %w", err)
	}
	e := &Embedded{entries: map[string]entry{}}
	for _, f := range folders {
		one, err := loadEntry(root, f.Name())
		if err != nil {
			return nil, fmt.Errorf("catalogue: notice %s: %w", f.Name(), err)
		}
		e.entries[one.Name] = one
	}
	return e, nil
}

func loadEntry(root fs.FS, folder string) (entry, error) {
	raw, err := fs.ReadFile(root, folder+"/type.json")
	if err != nil {
		return entry{}, err
	}
	var file struct {
		Name            string            `json:"name"`
		Credential      bool              `json:"credential"`
		Channels        []string          `json:"channels"`
		DefaultLanguage string            `json:"defaultLanguage"`
		Subjects        map[string]string `json:"subjects"`
		Values          map[string]rule   `json:"values"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return entry{}, err
	}
	if file.Name != folder {
		return entry{}, errors.New("the name differs from the folder")
	}
	if !slices.Equal(file.Channels, []string{mail}) {
		return entry{}, errors.New("the only channel with texts is mail")
	}
	if file.Subjects[file.DefaultLanguage] == "" {
		return entry{}, errors.New("no subject in the default language")
	}
	one := entry{
		Type: Type{Name: file.Name, Credential: file.Credential, Channels: file.Channels,
			DefaultLanguage: file.DefaultLanguage},
		subjects: map[string]*texttemplate.Template{},
		values:   map[string]rule{},
		texts:    map[string]*texttemplate.Template{},
		pages:    map[string]*htmltemplate.Template{},
	}
	for name, r := range file.Values {
		switch r.Type {
		case "string":
			if r.Pattern == "" {
				return entry{}, fmt.Errorf("value %s has no pattern", name)
			}
			if r.pattern, err = regexp.Compile(r.Pattern); err != nil {
				return entry{}, err
			}
		case "integer":
		default:
			return entry{}, fmt.Errorf("value %s has an unknown type", name)
		}
		one.values[name] = r
	}
	for lang, subject := range file.Subjects {
		if one.subjects[lang], err = parseSubject(subject); err != nil {
			return entry{}, err
		}
		base := folder + "/mail." + lang
		if one.texts[lang], err = texttemplate.New("mail."+lang+".txt").Option("missingkey=error").
			ParseFS(root, base+".txt"); err != nil {
			return entry{}, err
		}
		if one.pages[lang], err = htmltemplate.New("mail."+lang+".html").Option("missingkey=error").
			ParseFS(root, base+".html"); err != nil {
			return entry{}, err
		}
		one.Languages = append(one.Languages, lang)
	}
	slices.Sort(one.Languages)
	return one, nil
}

// parseSubject reads a subject and tries it with and without a caller, so that
// one that names anything else is refused at the start and not at the first mail.
func parseSubject(s string) (*texttemplate.Template, error) {
	t, err := texttemplate.New("subject").Parse(s)
	if err != nil {
		return nil, err
	}
	for _, caller := range []string{"", "Caller"} {
		var out bytes.Buffer
		if err := t.Execute(&out, subjectData{caller}); err != nil {
			return nil, err
		}
		if strings.TrimSpace(out.String()) == "" {
			return nil, errors.New("a subject is empty")
		}
	}
	return t, nil
}

// Lookup returns the notice with this name.
func (e *Embedded) Lookup(name string) (Type, error) {
	one, ok := e.entries[name]
	if !ok {
		return Type{}, ErrUnknownNotice
	}
	return one.Type, nil
}

// List returns every notice of the image by name.
func (e *Embedded) List() []Type {
	out := make([]Type, 0, len(e.entries))
	for _, one := range e.entries {
		out = append(out, one.Type)
	}
	slices.SortFunc(out, func(a, b Type) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Schema returns what each value of the notice must be.
func (e *Embedded) Schema(name string) map[string]ValueRule {
	out := map[string]ValueRule{}
	for value, r := range e.entries[name].values {
		out[value] = ValueRule{Type: r.Type, Pattern: r.Pattern}
		if r.Type == "integer" {
			out[value] = ValueRule{Type: r.Type, Minimum: &r.Minimum, Maximum: &r.Maximum}
		}
	}
	return out
}

// Check says whether the values are exactly the ones the notice needs.
func (e *Embedded) Check(name string, values map[string]json.RawMessage) error {
	one, ok := e.entries[name]
	if !ok {
		return ErrUnknownNotice
	}
	_, err := one.read(values)
	return err
}

// read checks the values and returns them as the templates see them.
func (one entry) read(values map[string]json.RawMessage) (map[string]any, error) {
	if len(values) != len(one.values) {
		return nil, ErrInvalidValues
	}
	out := make(map[string]any, len(values))
	for name, r := range one.values {
		raw, ok := values[name]
		if !ok || string(raw) == "null" {
			return nil, ErrInvalidValues
		}
		if r.Type == "integer" {
			var n int64
			if json.Unmarshal(raw, &n) != nil || n < r.Minimum || n > r.Maximum {
				return nil, ErrInvalidValues
			}
			out[name] = n
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil || !r.pattern.MatchString(s) {
			return nil, ErrInvalidValues
		}
		out[name] = s
	}
	return out, nil
}

// Render makes the subject and the two texts of a mail.
func (e *Embedded) Render(channelName string, m channel.Message) (channel.Rendered, error) {
	one, ok := e.entries[m.Request.Notice]
	if !ok {
		return channel.Rendered{}, ErrUnknownNotice
	}
	if channelName != mail {
		return channel.Rendered{}, fmt.Errorf("catalogue: notice %s has no text for the channel %s", one.Name, channelName)
	}
	values, err := one.read(m.Request.Values)
	if err != nil {
		return channel.Rendered{}, err
	}
	lang := one.language(m.Request.Language)
	data := struct {
		Caller   string
		Operator string
		Values   map[string]any
	}{oneLine(m.CallerName), oneLine(m.Operator), values}
	var subject, text, page bytes.Buffer
	// A template's error can quote a value, so its text is not passed on.
	if one.subjects[lang].Execute(&subject, subjectData{data.Caller}) != nil ||
		one.texts[lang].Execute(&text, data) != nil || one.pages[lang].Execute(&page, data) != nil {
		return channel.Rendered{}, fmt.Errorf("catalogue: the text of the notice %s in %s cannot be made", one.Name, lang)
	}
	return channel.Rendered{Subject: subject.String(), Text: text.String(), HTML: page.String()}, nil
}

// language picks the best text: the exact tag, its main language, the default.
func (one entry) language(want string) string {
	return pick(want, one.DefaultLanguage, func(l string) bool { _, ok := one.subjects[l]; return ok })
}

func pick(want, otherwise string, has func(string) bool) string {
	want = strings.ToLower(want)
	main, _, _ := strings.Cut(want, "-")
	for _, l := range []string{want, main} {
		if has(l) {
			return l
		}
	}
	return otherwise
}

// oneLine drops everything that could start a new line or hide text.
func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s))
}
