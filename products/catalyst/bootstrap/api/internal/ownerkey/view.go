// Package ownerkey is the owner's side of the Sovereign's cloud key (ADR-0060):
// the notice for a Sovereign that cannot replace the key by itself (KeyView),
// and the routes that read it, take a new key and look again (Route). The
// notice holds nothing up.
//
// sovereign-ops writes the state into the cutover status ConfigMap; this
// package only reads it. View is what a cutover of an earlier release waits
// for; the engine reads it for one more release.
package ownerkey

import (
	"encoding/json"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
)

// Keys of the cutover status ConfigMap that the steps write.
const (
	RequestKey             = "ownerKeyRequest"
	PivotOwedKey           = "pivotOwed"
	BootstrapDeadAtKey     = "ownerBootstrapKeyDeadAt"
	bootstrapSecretKeysKey = "pivot.bootstrapSecretKeys"
)

// pivotStep is the step that reads the own key.
const pivotStep = "ownership-pivot"

// Wait is one act of the owner that a step waits for.
type Wait struct {
	Reason    string `json:"reason"`
	Step      string `json:"step"`
	Provider  string `json:"provider"`
	Detail    string `json:"detail"`
	CheckedAt string `json:"checkedAt"`
}

// Request names the cloud and the fields of the key the owner may supply.
type Request struct {
	Provider string   `json:"provider"`
	Fields   []string `json:"fields"`
}

// View is the owner's part of the cutover status response.
type View struct {
	OwnerWait          *Wait    `json:"ownerWait,omitempty"`
	OwnerKeyRequest    *Request `json:"ownerKeyRequest,omitempty"`
	BootstrapKeyDeadAt string   `json:"bootstrapKeyDeadAt,omitempty"`
}

// ViewOf reads the owner's part of a cutover status. A wait stands only while
// the cutover is not complete and no other step, and no other error of its own
// step, has ended the run since. A record that does not parse is left out.
func ViewOf(status map[string]string) View {
	v := View{BootstrapKeyDeadAt: status[BootstrapDeadAtKey]}
	if status["cutoverComplete"] == "true" {
		return v
	}
	var w Wait
	if parse(status[cutoverreconcile.OwnerWaitKey], &w) && w.Reason != "" &&
		(status["failedStep"] == "" || status["failedStep"] == status[cutoverreconcile.OwnerWaitStepKey]) {
		v.OwnerWait = &w
	}
	var r Request
	if parse(status[RequestKey], &r) && r.Provider != "" && len(r.Fields) > 0 {
		v.OwnerKeyRequest = &r
	}
	return v
}

// PivotOwed tells whether the step named step is to run again although an
// earlier run of it ended well: it is the one that gives the Sovereign a key
// that works and takes over each of its clouds, and a later step found that the
// cloud refuses the key by now or that a cloud is not taken over. Only the
// release needs the clouds taken over: once it has ended well, a mark that
// stands, written while its Job still ran, asks for nothing.
func PivotOwed(status map[string]string, step string) bool {
	return step == pivotStep && (status[RequestKey] != "" ||
		status[PivotOwedKey] != "" && status["step."+cutoverreconcile.ReleaseStep+".result"] != "success")
}

func parse(raw string, into any) bool {
	return raw != "" && json.Unmarshal([]byte(raw), into) == nil
}
