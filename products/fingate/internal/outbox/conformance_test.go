package outbox

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
)

// The push of the relay conforms to the event-notifications document of the profile: the request
// is the document's CreateEventNotification, and the claims of its token are OBEventNotification1.
// The same checks refuse a request without the financial id and claims without the events, so
// they do not pass on whatever they are given.
func TestPushConformsToTheDocument(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile(filepath.Join("..", "..", "profiles", "rw-4.0.0", "event-notifications-openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	openapi3filter.RegisterBodyDecoder(ContentType, func(body io.Reader, _ http.Header, _ *openapi3.SchemaRef, _ openapi3filter.EncodingFn) (any, error) {
		b, err := io.ReadAll(body)
		return string(b), err
	})
	t.Cleanup(func() { openapi3filter.UnregisterBodyDecoder(ContentType) })
	const docPath = "/event-notifications"
	item := doc.Paths.Value(docPath)
	if item == nil || item.Post == nil || len(doc.Servers) != 1 {
		t.Fatalf("the document has no POST %s under one server", docPath)
	}
	schema := doc.Components.Schemas["OBEventNotification1"]
	if schema == nil || schema.Value == nil {
		t.Fatal("the document has no schema OBEventNotification1")
	}

	f := newFixture(t, answerWith(http.StatusAccepted))
	f.authorise("aac-1")
	f.runOnce(1)
	got := f.received()
	if len(got) != 1 {
		t.Fatalf("the partner received %d requests, want 1", len(got))
	}
	p := got[0]
	if want := doc.Servers[0].URL + docPath; p.method != http.MethodPost || p.path != want {
		t.Errorf("request = %s %s, want POST %s", p.method, p.path, want)
	}
	validate := func(header http.Header) error {
		req := httptest.NewRequest(p.method, "https://example.com"+p.path, strings.NewReader(p.body))
		req.Header = header
		return openapi3filter.ValidateRequest(context.Background(), &openapi3filter.RequestValidationInput{
			Request: req,
			Route:   &routers.Route{Spec: doc, Path: docPath, PathItem: item, Method: http.MethodPost, Operation: item.Post},
			Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		})
	}
	if err := validate(p.header.Clone()); err != nil {
		t.Errorf("the push does not validate against the document: %v", err)
	}
	noID := p.header.Clone()
	noID.Del(FinancialIDHeader)
	if err := validate(noID); err == nil || !strings.Contains(err.Error(), FinancialIDHeader) {
		t.Errorf("a push without %s validates: %v", FinancialIDHeader, err)
	}

	claims := verifyToken(t, p.body)
	if err := schema.Value.VisitJSON(claims); err != nil {
		t.Errorf("the claims do not validate against OBEventNotification1: %v", err)
	}
	noEvents := maps.Clone(claims)
	delete(noEvents, "events")
	if err := schema.Value.VisitJSON(noEvents); err == nil || !strings.Contains(err.Error(), "events") {
		t.Errorf("claims without events validate: %v", err)
	}
}
