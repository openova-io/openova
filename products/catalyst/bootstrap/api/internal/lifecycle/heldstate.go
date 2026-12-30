package lifecycle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// HeldStateParam is the repeated query parameter of a release in which the
// child names each OpenTofu state it holds of a further cloud:
// r<n>:<serial>:<lineage> for the state of the directory <id>~r<n>, and
// r<n>/tofu-state/<unit>:<serial>:<lineage> for one of its bootstrap units. It
// is in the query for the reason MailServiceParam is.
const HeldStateParam = "heldState"

type heldState struct {
	serial  int64
	lineage string
}

var heldStateForm = regexp.MustCompile(`^(r[0-9]+(?:/tofu-state/[a-z0-9-]+)?):([0-9]+):([^:]+)$`)

// decodeHeldStates reads the values of HeldStateParam by the name of the state.
func decodeHeldStates(values []string) (map[string]heldState, error) {
	out := map[string]heldState{}
	for _, v := range values {
		m := heldStateForm.FindStringSubmatch(v)
		if m == nil {
			return nil, fmt.Errorf("%s must be r<n>[/tofu-state/<unit>]:<serial>:<lineage>", HeldStateParam)
		}
		serial, err := strconv.ParseInt(m[2], 10, 64)
		if _, twice := out[m[1]]; err != nil || twice {
			return nil, fmt.Errorf("%s: the serial of %s cannot be read, or the state is named twice", HeldStateParam, m[1])
		}
		out[m[1]] = heldState{serial, m[3]}
	}
	return out, nil
}

// furtherStateRefusal compares every state the parent holds of a further cloud
// of the child with the ones the child says it holds, as stateRefusal does for
// the first cloud. The purge takes them all, and a state only the parent held
// is the one way to its cloud's objects. It returns the reason of a refusal,
// or "".
func furtherStateRefusal(tofu, id string, held map[string]heldState) string {
	dirs, err := workdirs(tofu, id)
	if errors.Is(err, errNotConfigured) {
		return ""
	}
	if err != nil {
		return "the parent's working directories cannot be listed, so the parent cannot tell that the child holds every state: " + err.Error()
	}
	for _, dir := range dirs {
		group := strings.TrimPrefix(filepath.Base(dir), id)
		if group == "" {
			continue
		}
		names := []string{""}
		units, err := os.ReadDir(filepath.Join(dir, "tofu-state"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "the bootstrap units' states of " + filepath.Base(dir) + " cannot be listed: " + err.Error()
		}
		for _, u := range units {
			names = append(names, "/tofu-state/"+u.Name())
		}
		for _, n := range names {
			raw, err := fs.ReadFile(os.DirFS(dir), strings.TrimPrefix(n+"/terraform.tfstate", "/"))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			h, named := held[strings.TrimPrefix(group, "~")+n]
			if !named {
				return "the child does not say that it holds the state " + filepath.Base(dir) + n + " of a further cloud, and the parent's copy may be the only one"
			}
			if why := notHeld(raw, err, h.serial, h.lineage); why != "" {
				return filepath.Base(dir) + n + ": " + why
			}
		}
	}
	return ""
}
