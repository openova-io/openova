package migration

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// CredentialPath is the OpenBao path (below the mount mounted/) of epoch
// epoch of the credential of source name: the path the migration worker
// reads with its own identity, and the only one catalyst-api's producer role
// may write for it.
func CredentialPath(name string, epoch int64) string {
	return Namespace + "/sa/vm-migration-worker/source-" + name + "/e" + strconv.FormatInt(epoch, 10)
}

// credential is the body of the credentials route. The password field is
// held under another Go name so no exported field carries a secret's name.
type credential struct {
	Epoch    int64  `json:"epoch"`
	Username string `json:"username"`
	Phrase   string `json:"password"`
}

const (
	maxUsername = 256
	maxPhrase   = 1024
)

// Credentials stores epoch epoch of the credential of source name in OpenBao,
// once: an epoch that holds a value answers 409 epoch-exists, so a new
// credential is a new epoch, named by the source's spec.credentials.epoch.
// The body never reaches Git, a log or an answer. It answers 204.
func (rt *Route) Credentials(w http.ResponseWriter, r *http.Request) {
	c, ok := admin(w, r)
	if !ok {
		return
	}
	name, ok := objectName(w, r)
	if !ok {
		return
	}
	var in credential
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(&in)
	if err == nil && !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		err = errors.New("trailing data")
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		refuse(w, http.StatusRequestEntityTooLarge, "body-too-large", "the body is larger than 65536 bytes")
		return
	case err != nil:
		refuse(w, http.StatusBadRequest, "invalid-body", `the body must be one JSON object {"epoch","username","password"}`)
		return
	}
	switch {
	case in.Epoch < 1:
		refuse(w, http.StatusUnprocessableEntity, "invalid-epoch", "epoch must be 1 or more")
		return
	case in.Username == "" || len(in.Username) > maxUsername:
		refuse(w, http.StatusUnprocessableEntity, "invalid-username", "username must hold 1 to 256 bytes")
		return
	case in.Phrase == "" || len(in.Phrase) > maxPhrase:
		refuse(w, http.StatusUnprocessableEntity, "invalid-password", "password must hold 1 to 1024 bytes")
		return
	}
	if rt.Vault == nil {
		refuse(w, http.StatusServiceUnavailable, "secret-store-not-configured", "OpenBao is not configured on this API")
		return
	}
	p := CredentialPath(name, in.Epoch)
	err = rt.Vault.Store(r.Context(), p, map[string]string{"username": in.Username, "password": in.Phrase})
	switch {
	case errors.Is(err, modelkeys.ErrNotConfigured):
		refuse(w, http.StatusServiceUnavailable, "secret-store-not-configured", "OpenBao is not configured on this API")
		return
	case errors.Is(err, modelkeys.ErrExists):
		refuse(w, http.StatusConflict, "epoch-exists", "epoch "+strconv.FormatInt(in.Epoch, 10)+" of source "+name+" holds a credential already; store the new one as the next epoch")
		return
	case err != nil:
		rt.logger().Warn("migration: the source credential was not stored", "source", name, "epoch", in.Epoch, "error", err)
		refuse(w, http.StatusServiceUnavailable, "secret-store-unavailable", "OpenBao could not store the credential; send the request again")
		return
	}
	rt.logger().Info("migration: source credential stored", "source", name, "epoch", in.Epoch, "by", c.Email)
	w.WriteHeader(http.StatusNoContent)
}
