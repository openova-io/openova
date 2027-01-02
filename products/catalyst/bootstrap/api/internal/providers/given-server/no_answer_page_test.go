package givenserver_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	givenserver "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/given-server"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// INF-651: the answer that the page shows is the sentence of the events, for a
// closed port and for a silent machine.
func TestThePageReadsTheSentenceOfTheEvents(t *testing.T) {
	before := provisioner.ProvidersDir
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers")
	t.Cleanup(func() { provisioner.ProvidersDir = before })
	h := handler.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for where, try := range givenserver.UnansweredTries(t) {
		body, _ := json.Marshal(map[string]any{"provider": givenserver.Name, "credentials": try})
		w := httptest.NewRecorder()
		h.ValidateCredentials(w, httptest.NewRequest(http.MethodPost, "/api/v1/credentials/validate", bytes.NewReader(body)))
		var got struct{ Message string }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusServiceUnavailable || got.Message != givenserver.NoAnswerSentence {
			t.Errorf("%s: %d %s (%v); want 503 with the one sentence", where, w.Code, w.Body, err)
		}
	}
}
