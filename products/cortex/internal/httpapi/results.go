package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/ingest/web"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// FetchAudience is the audience of the token a fetch Job presents to the result route: the
// projected token of the fetch service account, which no other audience accepts.
const FetchAudience = "cortex-internal"

// ResultsPath is the internal route of the index process that a fetch Job posts to. The gateway
// never publishes it; only the fetch Jobs' network policy admits a call to it.
const ResultsPath = "/internal/v1/fetch-results"

// ClaimsChecker verifies a token for an audience and returns its claims; *auth.Checker is one.
type ClaimsChecker interface {
	Claims(ctx context.Context, compact, audience string) (map[string]json.RawMessage, error)
}

// RunStore is the part of the store the result route writes; *store.Postgres is one.
type RunStore interface {
	SyncRun(ctx context.Context, id string) (store.SyncRun, error)
	SeeItem(ctx context.Context, id, externalID, sum string, limit int, job store.Job) (bool, error)
	CompleteRun(ctx context.Context, id string, count int) (string, error)
	EndRun(ctx context.Context, id, state, reason string) (bool, error)
}

// Results serves the result route. A post is taken only from the pod of the running run's own
// Job: the token is the fetch service account's (Subject), for FetchAudience, and names a pod of
// the Job the run began, so a token of another Job, of another Organization's namespace, of a
// run that ended or of no Job at all is refused. A refusal answers 403 refused whatever the
// check, so the caller learns nothing; the check is logged, never the token or the body, and
// counted by cortex_fetch_results_refused_total. A post of an item the run saw before, or of
// the end of a run that is posted, changes nothing and answers 204, as the first one did.
type Results struct {
	Auth         ClaimsChecker
	Runs         RunStore
	Objects      ingest.Objects // the originals bucket
	Subject      string         // system:serviceaccount:<namespace>:<fetch service account>
	MaxItems     int            // the items of one run
	MaxItemBytes int64          // the bytes of one item
	Log          *slog.Logger   // nil: slog.Default()

	mu      sync.Mutex
	refused map[string]int64 // check -> refusals
}

// podSuffix is what the Job controller appends to a Job's name to name its pod.
var podSuffix = regexp.MustCompile(`^[a-z0-9]{5}$`)

// maxReason bounds the reason of a failed fetch that the source shows.
const maxReason = 300

// Handler serves POST ResultsPath.
func (x *Results) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+ResultsPath, x.post)
	return mux
}

// WriteMetrics writes the refusal counters in the Prometheus text format.
func (x *Results) WriteMetrics(w io.Writer) {
	x.mu.Lock()
	lines := make([]string, 0, len(x.refused))
	for check, n := range x.refused {
		lines = append(lines, fmt.Sprintf("cortex_fetch_results_refused_total{reason=%q} %d", check, n))
	}
	x.mu.Unlock()
	sort.Strings(lines)
	_, _ = fmt.Fprintf(w, "# HELP cortex_fetch_results_refused_total Posts of the fetch result route refused, by check.\n# TYPE cortex_fetch_results_refused_total counter\n%s\n",
		strings.Join(lines, "\n"))
}

// refuse answers 403 refused, logs the check and counts it.
func (x *Results) refuse(w http.ResponseWriter, check, run string) {
	x.mu.Lock()
	if x.refused == nil {
		x.refused = map[string]int64{}
	}
	x.refused[check]++
	x.mu.Unlock()
	x.log().Warn("fetch result refused", "check", check, "run", run)
	writeError(w, http.StatusForbidden, "refused")
}

func (x *Results) log() *slog.Logger {
	if x.Log == nil {
		return slog.Default()
	}
	return x.Log
}

// bodyLimit bounds a post: an item's content is base64 in JSON, a third larger than the bytes.
func (x *Results) bodyLimit() int64 { return x.MaxItemBytes*4/3 + 64<<10 }

func (x *Results) post(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		x.refuse(w, "token", "")
		return
	}
	claims, err := x.Auth.Claims(ctx, token, FetchAudience)
	if err != nil {
		x.refuse(w, "token", "")
		return
	}
	var sub string
	if json.Unmarshal(claims["sub"], &sub) != nil || sub != x.Subject {
		x.refuse(w, "subject", "")
		return
	}
	var bound struct {
		Pod struct {
			Name string `json:"name"`
		} `json:"pod"`
	}
	if json.Unmarshal(claims["kubernetes.io"], &bound) != nil || bound.Pod.Name == "" {
		x.refuse(w, "pod", "")
		return
	}
	var res connector.Result
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, x.bodyLimit()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil || !errors.Is(dec.Decode(new(json.RawMessage)), io.EOF) || res.Kinds() != 1 {
		x.refuse(w, "body", "")
		return
	}
	run, err := x.Runs.SyncRun(ctx, res.Run)
	if errors.Is(err, store.ErrNotFound) {
		x.refuse(w, "run", "")
		return
	}
	if err != nil {
		x.log().Error("fetch result: the run was not read", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "internal")
		return
	}
	suffix, ok := strings.CutPrefix(bound.Pod.Name, run.JobName+"-")
	if run.JobName == "" || !ok || !podSuffix.MatchString(suffix) {
		x.refuse(w, "pod", run.ID)
		return
	}
	switch {
	case run.State == "posted" && res.Complete != nil:
		w.WriteHeader(http.StatusNoContent) // the end of a posted run, posted again
		return
	case run.State != "running":
		x.refuse(w, "run", run.ID)
		return
	}
	switch {
	case res.Item != nil:
		x.item(w, r, run, res.Item)
	case res.Complete != nil:
		state, err := x.Runs.CompleteRun(ctx, run.ID, res.Complete.Count)
		switch {
		case err != nil:
			x.log().Error("fetch result: the run was not completed", "run", run.ID, "error", err.Error())
			writeError(w, http.StatusInternalServerError, "internal")
		case state == "posted":
			w.WriteHeader(http.StatusNoContent)
		case state == "failed":
			writeError(w, http.StatusConflict, "incomplete")
		default:
			x.refuse(w, "run", run.ID)
		}
	default:
		if _, err := x.Runs.EndRun(ctx, run.ID, "failed", "fetch: "+cleanReason(res.Failed.Reason)); err != nil {
			x.log().Error("fetch result: the run was not ended", "run", run.ID, "error", err.Error())
			writeError(w, http.StatusInternalServerError, "internal")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// isText is the rule of text for an item of a run of the named connector: a page of a web run is
// the text the web connector extracted and is judged by the web rule (valid UTF-8, no NUL byte);
// a file of any other run is judged by connector.IsText, so a git run's .html file stays not text.
func isText(connectorName string, content []byte) bool {
	if connectorName == "web" {
		return web.IsText(content)
	}
	return connector.IsText(content)
}

// item stores one fetched file or page and queues its index job, unless the source holds it with
// the same content. Its external id is the run's connector and the path (git:docs/guide.md,
// web:docs.example.com/guide); its document id is derived from the source and the external id,
// so a later fetch of the same path replaces the same document.
func (x *Results) item(w http.ResponseWriter, r *http.Request, run store.SyncRun, it *connector.ResultItem) {
	ctx := r.Context()
	switch {
	case connector.CleanPath(it.Path) != nil:
		writeError(w, http.StatusUnprocessableEntity, "bad-path")
		return
	case int64(len(it.Content)) > x.MaxItemBytes:
		writeError(w, http.StatusUnprocessableEntity, "too-large")
		return
	case !isText(run.Connector, it.Content):
		writeError(w, http.StatusUnprocessableEntity, "not-text")
		return
	}
	sum := sha256.Sum256(it.Content)
	hexSum := hex.EncodeToString(sum[:])
	externalID := run.Connector + ":" + it.Path
	docID := DocumentID(run.SourceID, externalID)
	entry := ingest.Item{ExternalID: externalID, Title: itemTitle(it.Path), URI: "/v1/documents/" + docID + "/content",
		MediaType: "text/plain", SHA256: hexSum, Object: docID + "/" + hexSum}
	// The run records the item first: an item it refuses leaves no object behind.
	job, _ := json.Marshal(entry)
	_, err := x.Runs.SeeItem(ctx, run.ID, externalID, hexSum, x.MaxItems, store.Job{Kind: "index", DocumentID: docID, Item: job})
	if err == nil {
		err = x.Objects.Put(ctx, entry.Object, bytes.NewReader(it.Content), int64(len(it.Content)), hexSum)
	}
	switch {
	case errors.Is(err, store.ErrRunClosed):
		x.refuse(w, "run", run.ID)
	case errors.Is(err, store.ErrRunFull):
		if _, err := x.Runs.EndRun(ctx, run.ID, "failed", fmt.Sprintf("fetch: more than %d items", x.MaxItems)); err != nil {
			x.log().Error("fetch result: the run was not ended", "run", run.ID, "error", err.Error())
		}
		x.refuse(w, "full", run.ID)
	case err != nil:
		x.log().Error("fetch result: the item was not recorded", "run", run.ID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "internal")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// DocumentID is the document id of the fetched item externalID of the source sourceID: the
// first 16 bytes of their SHA-256 in the text form of a UUID.
func DocumentID(sourceID, externalID string) string {
	s := sha256.Sum256([]byte(sourceID + "\x00" + externalID))
	b := s[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// itemTitle is the title of a fetched item: the last name of its path, at most 200 characters.
func itemTitle(p string) string {
	t := []rune(path.Base(p))
	if len(t) > 200 {
		t = t[:200]
	}
	return string(t)
}

// cleanReason is the reason of a failed fetch as a source shows it: one line, without control
// characters, at most maxReason characters.
func cleanReason(s string) string {
	t := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)))
	if len(t) > maxReason {
		t = t[:maxReason]
	}
	if len(t) == 0 {
		return "the fetch failed"
	}
	return string(t)
}
