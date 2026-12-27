package catalogue

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const code = "482913"

func values(pairs ...string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for i := 0; i < len(pairs); i += 2 {
		out[pairs[i]] = json.RawMessage(pairs[i+1])
	}
	return out
}

func newCatalogue(t *testing.T) *Embedded {
	t.Helper()
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSignInCodeIsACredentialForMail(t *testing.T) {
	c := newCatalogue(t)
	got, err := c.Lookup("sign-in-code")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Credential || len(got.Channels) != 1 || got.Channels[0] != "mail" || got.DefaultLanguage != "en" {
		t.Fatalf("unexpected type: %+v", got)
	}
	if _, err := c.Lookup("no-such-notice"); !errors.Is(err, ErrUnknownNotice) {
		t.Fatalf("unknown notice: %v", err)
	}
	if err := c.Check("no-such-notice", nil); !errors.Is(err, ErrUnknownNotice) {
		t.Fatalf("unknown notice: %v", err)
	}
}

func TestCheckTakesExactlyTheValuesOfTheNotice(t *testing.T) {
	c := newCatalogue(t)
	cases := map[string]struct {
		values map[string]json.RawMessage
		ok     bool
	}{
		"good":              {values("code", `"482913"`, "validMinutes", `10`), true},
		"none":              {nil, false},
		"one missing":       {values("code", `"482913"`), false},
		"one unknown":       {values("code", `"482913"`, "validMinutes", `10`, "link", `"x"`), false},
		"another name":      {values("code", `"482913"`, "minutes", `10`), false},
		"letters":           {values("code", `"48291a"`, "validMinutes", `10`), false},
		"a line after":      {values("code", `"482913\n"`, "validMinutes", `10`), false},
		"a number":          {values("code", `482913`, "validMinutes", `10`), false},
		"null code":         {values("code", `null`, "validMinutes", `10`), false},
		"null minutes":      {values("code", `"482913"`, "validMinutes", `null`), false},
		"a fraction":        {values("code", `"482913"`, "validMinutes", `1.5`), false},
		"text as minutes":   {values("code", `"482913"`, "validMinutes", `"10"`), false},
		"too short a time":  {values("code", `"482913"`, "validMinutes", `0`), false},
		"too long a time":   {values("code", `"482913"`, "validMinutes", `16`), false},
		"an object as code": {values("code", `{"a":1}`, "validMinutes", `10`), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := c.Check("sign-in-code", tc.values)
			if tc.ok != (err == nil) {
				t.Fatalf("ok = %v, want %v", err == nil, tc.ok)
			}
			if err != nil && err.Error() != ErrInvalidValues.Error() {
				t.Fatal("the error says more than its name")
			}
		})
	}
}

func message(callerName, language string) channel.Message {
	return channel.Message{NoticeID: "n", CallerName: callerName, Operator: "notify.example.com", Request: notice.Request{
		Notice: "sign-in-code", Language: language,
		Values: values("code", `"`+code+`"`, "validMinutes", `10`),
	}}
}

func TestRenderPutsTheCodeInTheTextAndNeverInTheSubject(t *testing.T) {
	c := newCatalogue(t)
	for _, lang := range []string{"", "en", "en-GB", "EN", "xx", "xx-YY"} {
		r, err := c.Render("mail", message("Example Cloud", lang))
		if err != nil {
			t.Fatal(err)
		}
		if r.Subject != "Your sign-in code for Example Cloud" {
			t.Fatalf("language %q: the subject is %q", lang, r.Subject)
		}
		for what, body := range map[string]string{"text": r.Text, "page": r.HTML} {
			if !strings.Contains(body, code) || !strings.Contains(body, "10 minutes") || !strings.Contains(body, "Example Cloud") {
				t.Fatalf("language %q: the %s misses a value", lang, what)
			}
		}
	}
}

// A reader must see who asked, what to do when it was not him, and who sent it.
// Mailbox readers of tests find the code by the words before it.
func TestRenderSaysWhoAskedAndWhoSent(t *testing.T) {
	r, err := newCatalogue(t).Render("mail", message("Example Cloud", "en"))
	if err != nil {
		t.Fatal(err)
	}
	for what, body := range map[string]string{"text": r.Text, "page": r.HTML} {
		for _, want := range []string{
			"Someone asked to sign in to Example Cloud with this mail address.",
			"If this was not you, ignore this mail",
			"Sent for Example Cloud by the notification service of notify.example.com.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the %s does not say %q", what, want)
			}
		}
	}
	if !strings.Contains(r.Text, "\nYour sign-in code: "+code+"\n") {
		t.Error("the text has no line with the words and the code")
	}
	for _, m := range regexp.MustCompile(`font-size:(\d+)px`).FindAllStringSubmatch(r.HTML, -1) {
		if size, _ := strconv.Atoi(m[1]); size < 13 || size > 18 {
			t.Errorf("the page has type of %d px", size)
		}
	}
	if strings.Contains(r.HTML, "letter-spacing") {
		t.Error("the page spaces the code out")
	}
}

func TestRenderEscapesTheCallerName(t *testing.T) {
	c := newCatalogue(t)
	r, err := c.Render("mail", message("<b>Bad</b>\r\nBcc: x", "en"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.HTML, "<b>Bad") {
		t.Fatal("the name is markup in the page")
	}
	if strings.Contains(r.Text, "\r") || strings.Contains(r.Text, "\nBcc") {
		t.Fatal("the name starts a new line in the text")
	}
	if strings.ContainsAny(r.Subject, "\r\n") {
		t.Fatal("the name starts a new line in the subject")
	}
	bare := message("", "en")
	bare.Operator = ""
	r, err = c.Render("mail", bare)
	if err != nil {
		t.Fatal(err)
	}
	if r.Subject != "Your sign-in code" {
		t.Fatalf("without a name the subject is %q", r.Subject)
	}
	for _, body := range []string{r.Text, r.HTML} {
		if !strings.Contains(body, "Someone asked to sign in with this mail address.") || strings.Contains(body, "Sent") {
			t.Fatal("an empty name leaves half a sentence")
		}
	}
}

func TestRenderErrorsRepeatNoValue(t *testing.T) {
	c := newCatalogue(t)
	bad := message("Example Cloud", "en")
	bad.Request.Values["code"] = json.RawMessage(`"9` + code + `"`)
	_, err := c.Render("mail", bad)
	if !errors.Is(err, ErrInvalidValues) || strings.Contains(err.Error(), code) {
		t.Fatal("bad values are not refused quietly")
	}
	if _, err = c.Render("sms", message("Example Cloud", "en")); err == nil || strings.Contains(err.Error(), code) {
		t.Fatal("a channel without a text is not refused quietly")
	}
	other := message("Example Cloud", "en")
	other.Request.Notice = "no-such-notice"
	if _, err = c.Render("mail", other); !errors.Is(err, ErrUnknownNotice) {
		t.Fatal("an unknown notice is rendered")
	}
}

type named struct {
	name    string
	carries bool
}

func (n named) Name() string                  { return n.name }
func (n named) Carries(notice.Recipient) bool { return n.carries }
func (named) Render(context.Context, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{}, nil
}
func (named) Send(context.Context, channel.Message, channel.Rendered) (channel.Result, error) {
	return channel.Result{}, nil
}

func TestOffersFollowsTheOrderOfTheNotice(t *testing.T) {
	typ := Type{Channels: []string{"push", "mail"}}
	got := typ.Offers([]channel.Channel{
		named{"parent", true}, named{"sms", true}, named{"mail", true}, named{"push", true},
	}, notice.Recipient{})
	var names []string
	for _, c := range got {
		names = append(names, c.Name())
	}
	if strings.Join(names, " ") != "push mail parent" {
		t.Fatalf("order: %v", names)
	}
	if len(typ.Offers([]channel.Channel{named{"mail", false}}, notice.Recipient{})) != 0 {
		t.Fatal("a channel that cannot reach the recipient is offered")
	}
}

func TestLoadRefusesABrokenFolder(t *testing.T) {
	const good = `{"name":"a","channels":["mail"],"defaultLanguage":"en","subjects":{"en":"A"},"values":{}}`
	text := &fstest.MapFile{Data: []byte("text")}
	described := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	cases := map[string]fstest.MapFS{
		"no description":     {"a/mail.en.txt": text},
		"another name":       {"b/type.json": described(good), "b/mail.en.txt": text, "b/mail.en.html": text},
		"no page":            {"a/type.json": described(good), "a/mail.en.txt": text},
		"no text":            {"a/type.json": described(good), "a/mail.en.html": text},
		"an unknown field":   {"a/type.json": described(`{"name":"a","x":1}`)},
		"a channel, no text": {"a/type.json": described(strings.Replace(good, `"mail"`, `"sms"`, 1))},
		"a value in the subject": {
			"a/type.json": described(strings.Replace(strings.Replace(good, `"values":{}`, `"values":{"v":{"type":"integer"}}`, 1),
				`{"en":"A"}`, `{"en":"A {{.Values.v}}"}`, 1)),
			"a/mail.en.txt": text, "a/mail.en.html": text,
		},
		"a subject that can be empty": {
			"a/type.json":   described(strings.Replace(good, `{"en":"A"}`, `{"en":"{{.Caller}}"}`, 1)),
			"a/mail.en.txt": text, "a/mail.en.html": text,
		},
		"a free string": {
			"a/type.json":   described(strings.Replace(good, `"values":{}`, `"values":{"v":{"type":"string"}}`, 1)),
			"a/mail.en.txt": text, "a/mail.en.html": text,
		},
	}
	for name, files := range cases {
		if _, err := load(files); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	whole := fstest.MapFS{"a/type.json": described(good), "a/mail.en.txt": text, "a/mail.en.html": text}
	if _, err := load(whole); err != nil {
		t.Errorf("the good folder: %v", err)
	}
}
