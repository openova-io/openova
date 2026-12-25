// Package kubeconfigroute is what every kubeconfig route checks before it
// builds a path or stores a document: the region a caller names, and the
// document a caller sends.
//
// A region value becomes part of a file name in the kubeconfigs directory. So
// every route that takes one checks it against the deployment's own record
// first, and builds a path only from a value that passed.
package kubeconfigroute

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// SafeName is the only shape of a deployment id or a region that may become
// part of a file name.
var SafeName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// OwnRegion says whether region is one of the record's own regions, in one of
// the two shapes the platform writes: the bare name of a region (its cloud
// region or its code), and that name with the region's position, `<name>-<i>`,
// which the infrastructure modules and the hand-over export use.
func OwnRegion(req *provisioner.Request, region string) bool {
	if !SafeName.MatchString(region) {
		return false
	}
	if region == req.Region {
		return true
	}
	for _, r := range req.Regions {
		for _, name := range []string{r.CloudRegion, r.Code} {
			if name == "" {
				continue
			}
			if region == name {
				return true
			}
			for i := range req.Regions {
				if region == name+"-"+strconv.Itoa(i) {
					return true
				}
			}
		}
	}
	return false
}

// RefuseForeignRegion answers a request whose region is malformed (400) or is
// not a region of this deployment (404), and reports whether it did. An empty
// region names the primary and passes. mu guards req, the record's request.
func RefuseForeignRegion(w http.ResponseWriter, mu sync.Locker, req *provisioner.Request, region string) bool {
	if region == "" {
		return false
	}
	if !SafeName.MatchString(region) {
		refuse(w, http.StatusBadRequest, "invalid-region", "region must match "+SafeName.String())
		return true
	}
	mu.Lock()
	own := OwnRegion(req, region)
	mu.Unlock()
	if !own {
		refuse(w, http.StatusNotFound, "unknown-region", "this deployment has no such region")
		return true
	}
	return false
}

// RefuseDocument answers a request whose kubeconfig names a program or a file,
// or does not parse (422), and reports whether it did. The caller stores
// nothing then.
func RefuseDocument(w http.ResponseWriter, log *slog.Logger, id, region string, doc []byte) bool {
	err := kubeconfigrules.Check(doc)
	if err == nil {
		return false
	}
	log.Warn("kubeconfig refused; nothing was written", "id", id, "region", region, "bytes", len(doc), "err", err)
	refuse(w, http.StatusUnprocessableEntity, "kubeconfig-refused", err.Error())
	return true
}

func refuse(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}
