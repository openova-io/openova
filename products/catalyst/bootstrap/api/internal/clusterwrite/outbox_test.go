package clusterwrite

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit/audittest"
)

// The message system stops between the intent, without which nothing is
// written, and the end of the write: the result still arrives, also over a
// restart of the API.
func TestTheResultOfAClusterWriteIsNeverLost(t *testing.T) {
	audittest.OutlivesStopAndRestart(t, func(bus *audit.Bus, stop func()) {
		rec := httptest.NewRecorder()
		finish, ok := BreakGlass(rec, request("owner"), bus, write)
		if !ok {
			t.Fatalf("the write was refused: %d %s", rec.Code, rec.Body.String())
		}
		stop()
		finish(context.Background(), nil)
	}, func(ev audit.Event) bool { return ev.AuditType == AuditTypeBreakGlass && ev.Phase == audit.PhaseResult })
}
