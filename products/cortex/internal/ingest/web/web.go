// Package web is the web connector: it fetches a source's list of https pages under the rules of
// the connector package and hands each page on as text. It runs in the fetch Job only
// (cmd/cortex-fetch); the index process uses Check to admit a source's definition and never
// dials out with it.
package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
)

// MaxURLs is the largest number of pages one web source names.
const MaxURLs = 200

// NotPublic begins the reason of a fetch that rule 3 stopped: the host resolved to an address
// that is not public, and no connection was opened.
const NotPublic = "address-not-public"

// Source is a web source: the https addresses of its pages.
type Source struct {
	URLs []string
}

// page is one address of a source and the path of its item.
type page struct {
	url  *url.URL
	path string
}

// Check refuses a list of addresses a web source cannot name: none or more than MaxURLs, one that
// rules 1, 2 and 6 refuse, one whose item path rule 7 refuses or two that name the same item.
func Check(urls []string) error {
	_, err := pages(urls)
	return err
}

func pages(urls []string) ([]page, error) {
	switch {
	case len(urls) == 0:
		return nil, &connector.Refusal{Rule: "8", Reason: "a web source names at least one address"}
	case len(urls) > MaxURLs:
		return nil, &connector.Refusal{Rule: "8", Reason: fmt.Sprintf("a web source names at most %d addresses", MaxURLs)}
	}
	out := make([]page, 0, len(urls))
	seen := map[string]bool{}
	for _, raw := range urls {
		u, err := connector.CheckURL(raw)
		if err != nil {
			return nil, err
		}
		p, err := ItemPath(u)
		if err != nil {
			return nil, err
		}
		if seen[p] {
			return nil, &connector.Refusal{Rule: "7", Reason: fmt.Sprintf("two addresses name the item %s", p)}
		}
		seen[p] = true
		out = append(out, page{url: u, path: p})
	}
	return out, nil
}

// ItemPath is the path of the item a page is: its host and its path, without a last '/'; the
// path of a host's root is <host>/index. An address's query never names an item (rule 6).
func ItemPath(u *url.URL) (string, error) {
	p := strings.TrimSuffix(u.Path, "/")
	if p == "" {
		p = "/index"
	}
	name := strings.ToLower(u.Host) + p
	if err := connector.CleanPath(name); err != nil {
		return "", err
	}
	return name, nil
}

// Fetch reads the pages of src one after another and calls emit with each that is text, an
// HTML page as its text, and returns their number. A page that is neither HTML nor text is not
// an item; a page over the bounds, more items than the bound or a page the remote does not serve
// fail the fetch, so a fetch either reads every page or fails. A failed fetch returns an error
// whose text is the rule or the class of answer that stopped it, never the remote's text; a
// fetch stopped by rule 3 names NotPublic.
func Fetch(ctx context.Context, f *connector.Fence, tlsConf *tls.Config, src Source, lim connector.Limits, emit func(connector.Item) error) (int, error) {
	list, err := pages(src.URLs)
	if err != nil {
		return 0, err
	}
	r := connector.NewRemote(f, tlsConf, lim.MaxBytes)
	count := 0
	for _, pg := range list {
		content, err := get(ctx, r, pg, lim)
		if err != nil {
			return 0, err
		}
		if len(content) == 0 || !IsText(content) {
			continue
		}
		if count++; count > lim.MaxItems {
			return 0, &connector.Refusal{Rule: "8", Reason: fmt.Sprintf("the source holds more than %d items", lim.MaxItems)}
		}
		if err := emit(connector.Item{Path: pg.path, Content: content}); err != nil {
			return 0, fmt.Errorf("connector: the hub did not take an item: %w", err)
		}
	}
	return count, nil
}

// IsText is the rule of text for an item of a web run: valid UTF-8 without a NUL byte. A web
// item is text by construction, the text this connector extracted from a page or a page served
// as text, so its content is not sniffed: the text of the page of the element <div> begins
// "<div>:" and is text. A file of a git run is judged by connector.IsText, which this rule never
// widens.
func IsText(content []byte) bool {
	return utf8.Valid(content) && bytes.IndexByte(content, 0) < 0
}

// get reads one page, as text when it is HTML.
func get(ctx context.Context, r *connector.Remote, pg page, lim connector.Limits) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pg.url.String(), nil)
	if err != nil {
		return nil, failure(ctx, r, pg.path, err, 0)
	}
	req.Header.Set("Accept", "text/html, text/plain;q=0.9")
	req.Header.Set("User-Agent", "cortex-fetch")
	res, err := r.Client.Do(req)
	if err != nil {
		return nil, failure(ctx, r, pg.path, err, 0)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, failure(ctx, r, pg.path, errors.New("status"), res.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(res.Body, lim.MaxItemBytes+1))
	if err != nil {
		return nil, failure(ctx, r, pg.path, err, 0)
	}
	if t := r.Tripped(); t != nil {
		return nil, mark(t)
	}
	if int64(len(content)) > lim.MaxItemBytes {
		return nil, &connector.Refusal{Rule: "8", Reason: fmt.Sprintf("the page %s is larger than %d bytes", pg.path, lim.MaxItemBytes)}
	}
	if !isHTML(res.Header.Get("Content-Type"), content) {
		return content, nil
	}
	text := Text(content)
	if int64(len(text)) > lim.MaxItemBytes {
		return nil, &connector.Refusal{Rule: "8", Reason: fmt.Sprintf("the text of the page %s is larger than %d bytes", pg.path, lim.MaxItemBytes)}
	}
	return text, nil
}

// isHTML reports whether a page is HTML by the type the remote names or, without one, by its
// content.
func isHTML(contentType string, content []byte) bool {
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		switch mt {
		case "text/html", "application/xhtml+xml":
			return true
		case "text/plain":
			return false
		}
	}
	return strings.HasPrefix(http.DetectContentType(content), "text/html")
}

// failure is the reason of a page that was not read, from what stopped it, never from the
// remote's text.
func failure(ctx context.Context, r *connector.Remote, item string, err error, status int) error {
	if t := r.Tripped(); t != nil {
		return mark(t)
	}
	if rf := (*connector.Refusal)(nil); errors.As(err, &rf) {
		return mark(rf)
	}
	text := fmt.Sprintf("the page %s could not be read", item)
	switch {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		text = "the fetch ran out of time"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		text = fmt.Sprintf("the remote refused access to the page %s", item)
	case status == http.StatusNotFound || status == http.StatusGone:
		text = fmt.Sprintf("the remote has no page %s", item)
	case status != 0:
		text = fmt.Sprintf("the remote answered HTTP %d for the page %s", status, item)
	}
	return errors.New("connector: " + text)
}

// mark names NotPublic in a refusal of rule 3; other errors pass unchanged.
func mark(err error) error {
	if rf := (*connector.Refusal)(nil); errors.As(err, &rf) && rf.Rule == "3" {
		return &connector.Refusal{Rule: "3", Reason: NotPublic + ": " + rf.Reason}
	}
	return err
}

// hidden are the elements whose content is never text of the page. The head is not one: its end
// tag may be left out, and what it holds besides the title is a script, a style or no text.
var hidden = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true,
	atom.Iframe: true, atom.Svg: true, atom.Object: true,
}

// raw are the hidden elements the tokenizer reads as raw text up to their end tag even when the
// start tag is written self-closing (<script src=a.js/>): their content is hidden all the same.
var raw = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Iframe: true, atom.Noscript: true}

// cell are the elements whose start and end separate two words of a line: the cells of a row.
var cell = map[atom.Atom]bool{atom.Td: true, atom.Th: true}

// block are the elements that begin and end a line of the text.
var block = map[atom.Atom]bool{
	atom.Address: true, atom.Article: true, atom.Aside: true, atom.Blockquote: true, atom.Br: true,
	atom.Caption: true, atom.Dd: true, atom.Div: true, atom.Dl: true, atom.Dt: true,
	atom.Fieldset: true, atom.Figcaption: true, atom.Figure: true, atom.Footer: true, atom.Form: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
	atom.Header: true, atom.Hr: true, atom.Li: true, atom.Main: true, atom.Nav: true, atom.Ol: true,
	atom.P: true, atom.Pre: true, atom.Section: true, atom.Table: true, atom.Title: true, atom.Tr: true,
	atom.Ul: true,
}

// Text is the text of an HTML page: its title and the text of its body, without scripts, styles
// or markup, one line per block, a space between the cells of a row, white space folded outside
// <pre>; nil when it holds no text.
func Text(page []byte) []byte {
	z := html.NewTokenizer(bytes.NewReader(page))
	var w textWriter
	hide, pre := 0, 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return w.bytes()
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, _ := z.TagName()
			a := atom.Lookup(name)
			start, end := tt == html.StartTagToken, tt == html.EndTagToken
			switch {
			case hidden[a] && (start || (raw[a] && tt == html.SelfClosingTagToken)):
				hide++
			case hidden[a] && end && hide > 0:
				hide--
			case a == atom.Pre && start:
				pre++
			case a == atom.Pre && end && pre > 0:
				pre--
			}
			if block[a] {
				w.newline()
			}
			if cell[a] {
				w.space = true
			}
		case html.TextToken:
			if hide == 0 {
				w.text(string(z.Text()), pre > 0)
			}
		}
	}
}

// textWriter folds the text of a page into lines.
type textWriter struct {
	b     strings.Builder
	space bool // white space is due before the next word
}

func (w *textWriter) atLineStart() bool {
	s := w.b.String()
	return s == "" || s[len(s)-1] == '\n'
}

func (w *textWriter) newline() {
	w.space = false
	if !w.atLineStart() {
		w.b.WriteByte('\n')
	}
}

func (w *textWriter) text(s string, keep bool) {
	switch {
	case s == "":
		return
	case keep:
		w.b.WriteString(s)
		w.space = false
		return
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	w.space = w.space || unicode.IsSpace(first)
	for _, word := range strings.Fields(s) {
		if w.space && !w.atLineStart() {
			w.b.WriteByte(' ')
		}
		w.b.WriteString(word)
		w.space = true
	}
	w.space = unicode.IsSpace(last)
}

// bytes is the text without white space at the end of a line and without a blank line before
// the first line or after the last. A blank line between two lines is kept: only the text of a
// <pre> writes one, since newline never begins a line twice.
func (w *textWriter) bytes() []byte {
	lines := strings.Split(w.b.String(), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	first, last := 0, len(lines)
	for first < last && lines[first] == "" {
		first++
	}
	for last > first && lines[last-1] == "" {
		last--
	}
	if first == last {
		return nil
	}
	return []byte(strings.Join(lines[first:last], "\n") + "\n")
}
