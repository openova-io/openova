package kubeconfigroute

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// MaxReportBytes is the largest report of a region that is read. A report is
// the kubeconfig of the region and its peer kubeconfig, about 3 KB each, with
// three short names around them.
const MaxReportBytes = 64 << 10

// ReadReport reads the report of a region into report. It answers one that is
// larger than MaxReportBytes (413) or is not one JSON document (400) and
// reports false; never more than the limit is held in memory. The caller has
// checked who calls before.
func ReadReport(w http.ResponseWriter, r *http.Request, report any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxReportBytes))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		refuse(w, http.StatusRequestEntityTooLarge, "body-too-large", "a report has at most "+strconv.Itoa(MaxReportBytes)+" bytes")
		return false
	}
	if err == nil {
		err = json.Unmarshal(raw, report)
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "expect JSON {deploymentId, regionKey, kubeconfigYaml}")
		return false
	}
	return true
}

// RefuseName answers a report whose field, a deployment id or a region, cannot
// be part of a file name (400), and reports whether it did.
func RefuseName(w http.ResponseWriter, field, name string) bool {
	if SafeName.MatchString(name) {
		return false
	}
	refuse(w, http.StatusBadRequest, "invalid-"+field, "must match "+SafeName.String())
	return true
}
