package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// RecordFiles is what the removal of a record alone (DELETE
// /deployments/{id}) did with the files that belong to the record: the access
// files of every region and the OpenTofu work folder of every provider group.
type RecordFiles struct {
	// LocalCleaned is true only when both places were read again after the
	// removal and held nothing of the deployment.
	LocalCleaned bool `json:"localCleaned"`
	// Remains names each file or folder that stays, and why.
	Remains []RemainingFile `json:"remains,omitempty"`
	// Machines are the machines the OpenTofu states named when the record was
	// removed. The removal destroys none of them.
	Machines []StandingMachine `json:"machines,omitempty"`
}

// RemainingFile is one file or folder of the deployment that stays, or a
// place that could not be read ("the access files", "the work folders").
type RemainingFile struct {
	What string `json:"what"`
	Why  string `json:"why"`
}

// StandingMachine is one machine of an OpenTofu state.
type StandingMachine struct {
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	Type string `json:"type"` // the resource type, which names the cloud
}

// workFolders returns the names of the deployment's work folders under root,
// one for each provider group. They are found by name, not from the record,
// so a folder of a group the record no longer names is found as well.
func workFolders(root, id string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if providergroup.DeploymentIDOfWorkdir(e.Name()) == id {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// standingIn reads the OpenTofu state of one work folder: its machines and the
// number of its other managed cloud resources. A folder without a state has
// none.
func standingIn(dir string) (machines []StandingMachine, others int, err error) {
	raw, err := provisioner.ReadWorkFile(filepath.Join(dir, "terraform.tfstate"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var state struct {
		Resources []struct {
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				Attributes struct {
					ID   any `json:"id"`
					Name any `json:"name"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, 0, err
	}
	machineTypes := providers.MachineTypes()
	for _, r := range state.Resources {
		switch {
		case r.Mode != "managed":
		case !slices.Contains(machineTypes, r.Type):
			others += len(r.Instances)
		default:
			for _, in := range r.Instances {
				m := StandingMachine{Name: r.Name, Type: r.Type}
				if s, ok := in.Attributes.Name.(string); ok && s != "" {
					m.Name = s
				}
				m.ID, _ = in.Attributes.ID.(string)
				machines = append(machines, m)
			}
		}
	}
	return machines, others, nil
}

// reason is the sentence of a failed file operation without the server's path.
func reason(err error) string {
	var p *fs.PathError
	if errors.As(err, &p) {
		return p.Err.Error()
	}
	return err.Error()
}

// accessFiles returns the names of the deployment's access files in dir. The
// first-boot logs in the same directory are none (RemoveKubeconfigs).
func accessFiles(dir, id string) ([]string, error) {
	names, err := childNames(dir, id)
	return slices.DeleteFunc(names, func(n string) bool { return !isKubeconfigFile(n) }), err
}

// RemoveRecordFiles removes the access files, the record and the work folders
// of deployment id, in this order, and reads both places of files again. It
// returns what it found, one note for the person who removes the record and
// the fault that kept the record itself on disk. wiped says that the record
// ended wiped: only then does a missing state mean that no machine stands.
//
// The access files go before the record: a process that ends in between leaves
// no access file without a record, which a parent would count as its own.
// removeRecord is called then, with the access files that stay.
//
// The work folders go after the record, and only when it went: a record that
// stays is there for a wipe, and its wipe destroys from these
// folders. Without them it would find nothing to destroy, so they are kept and
// named.
//
// The states are read before the folders go: they alone name the machines. A
// folder is not kept because machines stand, since the janitor removes every
// folder that has no record at its next pass.
func RemoveRecordFiles(p Places, id string, wiped bool, removeRecord func(left []RemainingFile) error) (RecordFiles, string, error) {
	var (
		out       RecordFiles
		notes     []string
		others    int
		read      bool
		recordErr error
	)
	why := map[string]string{}
	stays := func(what, reason string) {
		r := RemainingFile{What: what, Why: reason}
		if !slices.Contains(out.Remains, r) {
			out.Remains = append(out.Remains, r)
		}
	}
	// sweep removes what list finds in dir, then lists dir again.
	sweep := func(dir, place string, list func(dir, id string) ([]string, error), remove func(path string) error) {
		names, err := list(dir, id)
		for _, n := range names {
			if recordErr != nil {
				why[n] = "kept, because the record itself could not be removed"
			} else if err := remove(filepath.Join(dir, n)); err != nil {
				why[n] = reason(err)
			}
		}
		left, again := list(dir, id)
		if err = errors.Join(err, again); err != nil {
			stays(place, "the place cannot be read: "+reason(err))
		}
		for _, n := range left {
			if why[n] == "" {
				why[n] = "it was written again during the removal"
			}
			stays(n, why[n])
		}
	}

	for _, dir := range kubeconfigDirs(p) {
		sweep(dir, "the access files", accessFiles, os.Remove)
	}
	if recordErr = removeRecord(slices.Clone(out.Remains)); recordErr != nil {
		notes = append(notes, "The record itself could not be removed ("+reason(recordErr)+"): it stays in the list, its work folders were kept for it, and the removal goes on by itself.")
	}
	if strings.TrimSpace(p.Tofu) != "" {
		folders, _ := workFolders(p.Tofu, id) // the sweep names the fault
		for _, name := range folders {
			machines, n, err := standingIn(filepath.Join(p.Tofu, name))
			if err != nil {
				notes = append(notes, "The state in "+name+" could not be read ("+reason(err)+"): whether its machines still exist is not known.")
			}
			out.Machines = append(out.Machines, machines...)
			others += n
			read = read || err != nil || len(machines) > 0 || n > 0
		}
		sweep(p.Tofu, "the work folders", workFolders, provisioner.RemoveWorkdir)
	}

	if len(out.Machines) > 0 || others > 0 {
		notes = append(notes, fmt.Sprintf("The state named %d machine(s) and %d other cloud resource(s) when the record was removed. None of them was destroyed.", len(out.Machines), others))
	}
	if !read && !wiped {
		notes = append(notes, "No state of this installation was found here: whether its machines still exist is not known.")
	}
	out.LocalCleaned = len(out.Remains) == 0
	return out, strings.Join(notes, " "), recordErr
}
