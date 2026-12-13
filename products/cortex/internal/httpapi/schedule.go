package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/openova-io/openova/products/cortex/internal/store"
)

// SchedulePath is the internal route of the index process that a source's schedule calls to start
// its sync. The gateway never publishes it; only the schedule pods' network policy admits a call.
const SchedulePath = "/internal/v1/sources/{id}/sync"

// SyncStarter opens a sync run of a source; *store.Postgres is one.
type SyncStarter interface {
	StartSync(ctx context.Context, sourceID string) (string, error)
}

// Schedule serves the schedule route. A call is taken only from a pod of the source's own
// CronJob: the token is the schedule service account's (Subject), for FetchAudience, and names a
// pod whose name begins with the source's CronJob name (CronJobName), so the schedule of one
// source never starts the sync of another. A refusal answers 403 refused whatever the check; the
// check is logged, never the token, and counted by cortex_schedule_sync_refused_total.
type Schedule struct {
	Auth    ClaimsChecker
	Syncs   SyncStarter
	Subject string       // system:serviceaccount:<namespace>:<schedule service account>
	Prefix  string       // the start of every CronJob's name: <release>-sync-
	Log     *slog.Logger // nil: slog.Default()

	mu      sync.Mutex
	refused map[string]int64 // check -> refusals
}

// CronJobName is the name of the CronJob of the source id: prefix and the first ten hex digits of
// the SHA-256 of the id, as the chart names it, so that every name keeps within 52 characters.
func CronJobName(prefix, id string) string {
	s := sha256.Sum256([]byte(id))
	return prefix + hex.EncodeToString(s[:])[:10]
}

// Handler serves POST SchedulePath.
func (x *Schedule) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+SchedulePath, x.post)
	return mux
}

// WriteMetrics writes the refusal counters in the Prometheus text format.
func (x *Schedule) WriteMetrics(w io.Writer) {
	x.mu.Lock()
	lines := make([]string, 0, len(x.refused))
	for check, n := range x.refused {
		lines = append(lines, fmt.Sprintf("cortex_schedule_sync_refused_total{reason=%q} %d", check, n))
	}
	x.mu.Unlock()
	sort.Strings(lines)
	_, _ = fmt.Fprintf(w, "# HELP cortex_schedule_sync_refused_total Calls of the schedule route refused, by check.\n# TYPE cortex_schedule_sync_refused_total counter\n%s\n",
		strings.Join(lines, "\n"))
}

func (x *Schedule) refuse(w http.ResponseWriter, check, source string) {
	x.mu.Lock()
	if x.refused == nil {
		x.refused = map[string]int64{}
	}
	x.refused[check]++
	x.mu.Unlock()
	x.log().Warn("scheduled sync refused", "check", check, "source", source)
	writeError(w, http.StatusForbidden, "refused")
}

func (x *Schedule) log() *slog.Logger {
	if x.Log == nil {
		return slog.Default()
	}
	return x.Log
}

func (x *Schedule) post(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		x.refuse(w, "token", id)
		return
	}
	claims, err := x.Auth.Claims(ctx, token, FetchAudience)
	if err != nil {
		x.refuse(w, "token", id)
		return
	}
	var sub string
	if json.Unmarshal(claims["sub"], &sub) != nil || sub != x.Subject {
		x.refuse(w, "subject", id)
		return
	}
	var bound struct {
		Pod struct {
			Name string `json:"name"`
		} `json:"pod"`
	}
	if json.Unmarshal(claims["kubernetes.io"], &bound) != nil || x.Prefix == "" ||
		!strings.HasPrefix(bound.Pod.Name, CronJobName(x.Prefix, id)+"-") {
		x.refuse(w, "pod", id)
		return
	}
	jobID, err := x.Syncs.StartSync(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not-found")
	case errors.Is(err, store.ErrNotFetched):
		writeError(w, http.StatusConflict, "not-a-fetched-source")
	case errors.Is(err, store.ErrSyncRunning):
		writeError(w, http.StatusConflict, "sync-running")
	case errors.Is(err, store.ErrBadCredential):
		writeError(w, http.StatusConflict, "bad-credential")
	case err != nil:
		x.log().Error("scheduled sync: the run was not opened", "source", id, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "internal")
	default:
		x.log().Info("scheduled sync started", "source", id, "job", jobID)
		writeJSON(w, http.StatusAccepted, map[string]string{"jobId": jobID})
	}
}
