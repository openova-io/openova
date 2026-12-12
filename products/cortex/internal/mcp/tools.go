package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/search"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// MaxAnswer is the largest answer, in characters, that a tool gives an agent.
const MaxAnswer = 24000

// MaxDocument is the largest number of characters of text knowledge_get_document returns, and
// the number it returns when maxChars is not given.
const MaxDocument = 20000

type tool struct {
	name, description, schema string
	run                       func(ctx context.Context, s *Server, caller auth.Caller, args json.RawMessage) (string, error)
}

var tools = []tool{
	{
		name:        "knowledge_search",
		description: "Search the documents this agent may read. Returns passages, best first, each with its document, page and relevance score.",
		schema: fmt.Sprintf(`{"type":"object","properties":{`+
			`"query":{"type":"string","minLength":1,"maxLength":%d,"description":"what to look for, in words"},`+
			`"sources":{"type":"array","items":{"type":"string"},"description":"the source ids to search; none: every source the agent may read"},`+
			`"topK":{"type":"integer","minimum":1,"maximum":%d,"default":%d},`+
			`"rerank":{"type":"boolean","description":"rerank the passages when cortex has a reranker; default true"}},`+
			`"required":["query"],"additionalProperties":false}`, search.MaxQuery, search.MaxTopK, search.DefaultTopK),
		run: knowledgeSearch,
	},
	{
		name:        "knowledge_get_document",
		description: "Read a document this agent may read, by the documentId a search returned: its title, address, state and text, cut to maxChars characters.",
		schema: fmt.Sprintf(`{"type":"object","properties":{`+
			`"documentId":{"type":"string","description":"the documentId of a search result"},`+
			`"maxChars":{"type":"integer","minimum":1,"maximum":%d,"default":%d}},`+
			`"required":["documentId"],"additionalProperties":false}`, MaxDocument, MaxDocument),
		run: knowledgeGetDocument,
	},
}

// decode reads the arguments into v and refuses a field v does not have.
func decode(args json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("the arguments are not valid: %v", err)
	}
	return nil
}

// hit is one result of knowledge_search.
type hit struct {
	DocumentID string  `json:"documentId"`
	SourceID   string  `json:"sourceId"`
	Title      string  `json:"title"`
	URI        string  `json:"uri"`
	Page       *int    `json:"page,omitempty"`
	Score      float64 `json:"score"`
	Text       string  `json:"text"`
}

func knowledgeSearch(ctx context.Context, s *Server, caller auth.Caller, args json.RawMessage) (string, error) {
	var req search.Request
	if err := decode(args, &req); err != nil {
		return "", err
	}
	results, err := s.Search.Search(ctx, caller.Principals, req)
	switch {
	case errors.Is(err, search.ErrInvalid):
		return "", fmt.Errorf("the search was refused: %s", strings.TrimPrefix(err.Error(), search.ErrInvalid.Error()+": "))
	case errors.Is(err, search.ErrForbidden):
		return "", errors.New("the search was refused: a source in sources is not one this agent may read")
	case errors.Is(err, search.ErrUnavailable):
		s.log().Warn("mcp: the gateway failed", "subject", caller.Subject, "error", err.Error())
		return "", errors.New("the model gateway cannot embed or rank the query now; try again later")
	case err != nil:
		s.log().Error("mcp: the search failed", "subject", caller.Subject, "error", err.Error())
		return "", errors.New("the search failed; cortex logged the cause")
	}
	hits := make([]hit, 0, len(results))
	for _, r := range results {
		hits = append(hits, hit{DocumentID: r.DocumentID, SourceID: r.SourceID, Title: Inert(r.Title), URI: Inert(r.URI),
			Page: r.Chunk.Page, Score: r.Chunk.Score, Text: Inert(r.Chunk.Text)})
	}
	// The results are best first: a long answer drops the last ones.
	for dropped := 0; ; dropped++ {
		text, err := marshal(map[string]any{"results": hits[:len(hits)-dropped], "dropped": dropped})
		if err != nil {
			return "", fmt.Errorf("the answer cannot be written: %v", err)
		}
		if utf8.RuneCountInString(text) <= MaxAnswer || dropped == len(hits) {
			return text, nil
		}
	}
}

// document is the answer of knowledge_get_document. Characters counts the whole text as it
// is returned, made inert, in the unit of Text and of maxChars; Truncated says the text was cut.
type document struct {
	DocumentID string `json:"documentId"`
	SourceID   string `json:"sourceId"`
	Title      string `json:"title"`
	URI        string `json:"uri"`
	State      string `json:"state"`
	Characters int    `json:"characters"`
	Truncated  bool   `json:"truncated"`
	Text       string `json:"text"`
}

func knowledgeGetDocument(ctx context.Context, s *Server, caller auth.Caller, args json.RawMessage) (string, error) {
	var a struct {
		DocumentID string `json:"documentId"`
		MaxChars   *int   `json:"maxChars"`
	}
	if err := decode(args, &a); err != nil {
		return "", err
	}
	limit := MaxDocument
	if a.MaxChars != nil {
		limit = *a.MaxChars
	}
	if a.DocumentID == "" || limit < 1 || limit > MaxDocument {
		return "", fmt.Errorf("the arguments are not valid: documentId is required and maxChars must be 1 to %d", MaxDocument)
	}
	notFound := fmt.Errorf("document %q is not found or this agent may not read it", a.DocumentID)
	passages, err := s.Store.Passages(ctx, caller.Principals, a.DocumentID)
	if errors.Is(err, store.ErrNotFound) {
		return "", notFound
	}
	var docs []store.Document
	if err == nil {
		docs, err = s.Store.Documents(ctx, caller.Principals, []string{a.DocumentID})
	}
	if err != nil {
		s.log().Error("mcp: reading a document failed", "subject", caller.Subject, "document", a.DocumentID, "error", err.Error())
		return "", errors.New("the document cannot be read now; cortex logged the cause")
	}
	if len(docs) != 1 {
		return "", notFound
	}
	texts := make([]string, len(passages))
	for i, p := range passages {
		texts[i] = p.Text
	}
	full := []rune(Inert(strings.Join(texts, "\n\n")))
	d := docs[0]
	answer := document{DocumentID: d.ID, SourceID: d.SourceID, Title: Inert(d.Title), URI: Inert(d.URI), State: d.State, Characters: len(full)}
	render := func(keep int) (string, error) {
		answer.Text, answer.Truncated = string(full[:keep]), keep < len(full)
		return marshal(answer)
	}
	fits := func(keep int) bool {
		text, err := render(keep)
		return err == nil && utf8.RuneCountInString(text) <= MaxAnswer
	}
	keep := min(len(full), limit)
	// The title and the address alone can fill an answer: then no answer fits and none is sent.
	if !fits(0) {
		return "", fmt.Errorf("document %q has a title and address longer than an answer of %d characters may hold", a.DocumentID, MaxAnswer)
	}
	// Escaping can make the answer longer than its text: keep the longest text whose answer fits.
	if !fits(keep) {
		keep = max(0, sort.Search(keep, func(k int) bool { return !fits(k) })-1)
	}
	text, err := render(keep)
	if err != nil {
		return "", fmt.Errorf("the answer cannot be written: %v", err)
	}
	return text, nil
}

// zeroWidthSpace (U+200B) is what Inert puts between two opening brackets.
const zeroWidthSpace = string(rune(0x200b))

// roleLabel matches the start of a line that names a role: blanks or invisible characters
// (U+00A0, U+200B, U+2060, U+FEFF), then "system", "assistant" or "user" with optional blanks
// and a colon, or "tool result" as a word. Case is ignored.
var roleLabel = regexp.MustCompile(`(?i)^[ \t\x{00a0}\x{200b}\x{2060}\x{feff}]*(?:(?:system|assistant|user)[ \t]*:|tool[ \t]+result\b)`)

// lineEnd reports whether r ends a line: line feed, carriage return, next line (U+0085),
// line separator (U+2028) or paragraph separator (U+2029).
func lineEnd(r rune) bool {
	switch r {
	case '\n', '\r', 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

// Inert makes text from a document read as quoted text, not as a turn or a link of the
// agent's runtime: it breaks every "[[" with a zero-width space, so "[[[" becomes "[", ZWSP,
// "[", ZWSP, "[", and puts "> " before every line that starts with a role label. Every other
// byte is kept. It is the rule of the operations-records service's guard.
func Inert(text string) string {
	var b strings.Builder
	b.Grow(len(text) + 8)
	start, prev := true, rune(0)
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		if start && roleLabel.MatchString(text[i:]) {
			b.WriteString("> ")
		}
		if r == '[' && prev == '[' {
			b.WriteString(zeroWidthSpace)
		}
		b.WriteString(text[i : i+n])
		prev = r
		start = lineEnd(r)
		i += n
	}
	return b.String()
}
