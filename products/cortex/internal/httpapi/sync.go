package httpapi

import (
	"errors"
	"net/http"

	"github.com/openova-io/openova/products/cortex/internal/auth"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// startSync serves POST /v1/sources/{id}/sync: a manager of a git or web source opens a sync run
// and queues its sync job, which the index process turns into a fetch Job. Beside this call,
// only a source's schedule starts a sync, through the internal route of Schedule. 202 with the
// job's id; 403 not-manager when the caller does not manage the source or it does not exist; 409
// not-a-fetched-source for a source that takes uploads; 409 sync-running while a run of the
// source is open; 409 bad-credential when the source's credential is not the name of a secret
// of its own namespace.
func (s *Server) startSync(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	id := r.PathValue("id")
	src, err := s.cfg.Store.Source(r.Context(), c.Principals, id)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && !src.Manager):
		writeError(w, http.StatusForbidden, "not-manager")
		return
	case err != nil:
		s.cfg.Log.Error("sync: the source failed", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "internal")
		return
	case src.Connector != "git" && src.Connector != "web":
		writeError(w, http.StatusConflict, "not-a-fetched-source")
		return
	}
	jobID, err := s.cfg.Store.StartSync(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFetched):
		writeError(w, http.StatusConflict, "not-a-fetched-source")
	case errors.Is(err, store.ErrSyncRunning):
		writeError(w, http.StatusConflict, "sync-running")
	case errors.Is(err, store.ErrBadCredential):
		writeError(w, http.StatusConflict, "bad-credential")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusForbidden, "not-manager")
	case err != nil:
		s.cfg.Log.Error("sync: the run was not opened", "error", err.Error())
		writeError(w, http.StatusInternalServerError, "internal")
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"jobId": jobID})
	}
}
