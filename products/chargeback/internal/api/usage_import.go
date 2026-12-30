package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// maxUsageFileBytes caps one uploaded bill file. The upload is streamed into
// the source kind's importer, which holds one ledger row per resource, SKU
// and period of the file, so the cap is what keeps one request well inside
// the pod's memory.
const maxUsageFileBytes = 32 << 20

// usageFileField is the multipart field that carries the bill file.
const usageFileField = "file"

// importUsageFile reads an uploaded bill file into the ledger of a source
// whose kind takes its usage from a file (collector.FileImporter).
// Operator-only, like every other write to a source.
//
// An import is idempotent per key: the importer writes each row under the
// ledger's key of source, resource, SKU, period start, billing period and
// charge class (a correction, and a charge billed after its period, carry the
// billing period of their bill; the resource id is the resource's own), so
// importing the same file again writes the same keys with the same values
// and changes nothing. A source is the unit of an import: two
// files that hold the same key replace each other's row, and one file
// imported into two sources is booked in both.
//
// Refused with 409: a disabled source, and an import while another import
// into the same source holds it for longer than store.ImportLockWait.
func (h *Handler) importUsageFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.CustomersManage); !ok {
		return
	}
	src, err := h.Store.GetSource(r.Context(), store.OperatorScope, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	c, _ := collector.Get(src.Kind)
	imp, ok := c.(collector.FileImporter)
	if !ok {
		writeErr(w, http.StatusBadRequest, "a source of kind "+src.Kind+" takes no bill file")
		return
	}
	if src.Status == store.StatusDisabled {
		writeErr(w, http.StatusConflict, "the source is disabled; enable it before importing a bill file into it")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUsageFileBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "send the bill file as the multipart field "+usageFileField+": "+err.Error())
		return
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "multipart field \""+usageFileField+"\" is required")
			return
		}
		if err != nil {
			if !tooLarge(w, err) {
				writeErr(w, http.StatusBadRequest, "the multipart upload cannot be read: "+err.Error())
			}
			return
		}
		if part.FormName() != usageFileField {
			continue
		}
		name := strings.TrimSpace(part.FileName())
		if name == "" {
			name = usageFileField
		}
		res, err := imp.ImportFile(r.Context(), collectorSource(src), name, part)
		if err != nil {
			switch {
			case tooLarge(w, err):
			case errors.Is(err, io.ErrUnexpectedEOF):
				writeErr(w, http.StatusBadRequest, "the upload ended before the bill file did: "+err.Error())
			case errors.Is(err, store.ErrBusy):
				writeErr(w, http.StatusConflict, "another bill file is being imported into this source; send this file again when that import has ended")
			default:
				// store.ErrInvalid (not CSV, empty, a required column
				// missing) is the caller's 400; anything else is ours.
				storeErr(w, err)
			}
			return
		}
		h.audit(r, &src.CustomerID, "source.usage_import", map[string]any{
			"source_id": src.ID, "file": name, "rows": res.Rows, "written": res.Written, "skipped": res.Skipped,
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"source_id":       src.ID,
			"file":            name,
			"rows":            res.Rows,
			"written":         res.Written,
			"skipped":         res.Skipped,
			"skipped_reasons": res.SkippedReasons,
		})
		return
	}
}

// tooLarge answers 413 and reports true when err is the upload passing its
// size cap.
func tooLarge(w http.ResponseWriter, err error) bool {
	var tooBig *http.MaxBytesError
	if !errors.As(err, &tooBig) {
		return false
	}
	writeErr(w, http.StatusRequestEntityTooLarge, "the upload is larger than the cap of "+strconv.Itoa(maxUsageFileBytes>>20)+" MiB for one bill file")
	return true
}
