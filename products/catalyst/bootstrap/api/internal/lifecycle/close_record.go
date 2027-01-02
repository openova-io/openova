package lifecycle

import (
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// RecordDeleted is the wire shape of DELETE /api/v1/deployments/{id}.
type RecordDeleted struct {
	DeploymentID  string `json:"deploymentId"`
	SovereignFQDN string `json:"sovereignFQDN,omitempty"`
	StoreDeleted  bool   `json:"storeDeleted"`
	PDMReleased   bool   `json:"pdmReleased,omitempty"`
	Mode          string `json:"mode"`
	Note          string `json:"note,omitempty"`
	RecordFiles
}

// CloseAsk is a record-only delete as JudgeClose needs it.
type CloseAsk struct {
	ID       string
	Request  provisioner.Request
	Status   string
	Adopted  bool
	Admin    bool   // the caller is a sovereign-admin
	Workdirs string // the root of the work folders
	Last     *store.LastReading
}

// JudgeClose says whether the record-only delete r closes the record of an
// installation whose cloud account nothing tells any more
// (providergroup.CheckClose): its name then goes back to the pool of domains, as
// after a wipe. Only a sovereign-admin closes one, and only with the
// installation's domain in ConfirmFQDNHeader: nobody but a person can see that
// nothing stands. refused is the answer for the record of an adopted
// installation that does not fit, and for every record whose last wipe read
// objects that still stand; any other record is deleted as it always was, and
// one that ended keeps its own rule for the name.
func JudgeClose(r *http.Request, a CloseAsk) (closes bool, refused string) {
	if a.Last.Names() && a.Status != "wiped" {
		return false, "nothing was deleted: the last wipe read objects of the installation that still stand (" + a.Last.Kinds() + "): ask for the wipe again with the access to its account; once it reads none of them, the record can be closed"
	}
	if !a.Adopted && (a.Status == "failed" || a.Status == "wiped") {
		return false, ""
	}
	why := ""
	switch {
	case !a.Admin:
		why = "only a sovereign-admin closes it, once nothing tells its cloud account any more"
	case !namesFQDN(a.Request.SovereignFQDN, r.Header.Get(ConfirmFQDNHeader)):
		why = "once nothing tells its cloud account any more, send the request again with the header " + ConfirmFQDNHeader + " set to the installation's domain"
	default:
		calls := providergroup.Calls(a.ID, a.Request, a.Workdirs, nil, providergroup.CallCredentials)
		fe := providergroup.CheckClose(r.Context(), calls)
		if fe == nil {
			return true, ""
		}
		why = fe.Message
	}
	if !a.Adopted {
		return false, ""
	}
	return false, "nothing was deleted: the deployment has been adopted by a customer and its record is protected; " + why
}

// ClosingNote joins the notes of a record-only delete and says what it did and
// did not do: for a record that closes, and for a failed one.
func ClosingNote(closes, released bool, status string, notes ...string) string {
	var said []string
	if closes || status == "failed" {
		name := "its name was not given back"
		if released {
			name = "its name can be used again"
		}
		said = append(said, "the record was closed without a wipe: nothing was removed at the cloud, and "+name)
	}
	for _, n := range notes {
		if n != "" {
			said = append(said, n)
		}
	}
	return strings.Join(said, "; ")
}
