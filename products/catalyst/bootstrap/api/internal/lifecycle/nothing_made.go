package lifecycle

import "net/http"

// NothingMade is the Error of a record whose create stopped, or still waits,
// before a name was reserved and anything was made for it. The domain in such a
// record is only asked for: another deployment may hold it.
const NothingMade = "the create stopped before anything was made for this deployment; create it again"

// RefuseNothingMade answers 409 and returns true when recordError is
// NothingMade: such a record has nothing to go on with, to destroy or to give
// back, and only a delete of the record alone ends it.
func RefuseNothingMade(w http.ResponseWriter, recordError string) bool {
	if recordError != NothingMade {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": "nothing-made", "message": NothingMade + ", or delete this record"})
	return true
}
