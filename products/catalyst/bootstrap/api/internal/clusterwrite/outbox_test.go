package clusterwrite

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit/audittest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

// The message system stops between the intent, without which nothing is
// written, and the end of the write: the result still arrives, also over a
// restart of the API.
func TestTheResultOfAClusterWriteIsNeverLost(t *testing.T) {
	audittest.OutlivesStopAndRestart(t, startNATS(t), func(bus *audit.Bus, stop func()) {
		rec := httptest.NewRecorder()
		finish, ok := BreakGlass(rec, request("owner"), bus, write)
		if !ok {
			t.Fatalf("the write was refused: %d %s", rec.Code, rec.Body.String())
		}
		stop()
		finish(context.Background(), nil)
	}, func(ev audit.Event) bool { return ev.AuditType == AuditTypeBreakGlass && ev.Phase == audit.PhaseResult })
}

// startNATS starts the message system with the stream of the audit records.
func startNATS(t *testing.T) *natstest.Server {
	t.Helper()
	srv := natstest.Start(t, t.TempDir())
	if _, err := srv.JetStream(t).CreateStream(context.Background(), natstest.CatalystOrg); err != nil {
		t.Fatal(err)
	}
	return srv
}
