package pivot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
)

// What the creation opened for the parent lies in the variables of each
// bootstrap run: the input provisioner_cidrs lists the address ranges the
// parent reaches the port of the Kubernetes API from. On the first cloud the
// own Workspaces keep the variables. A further cloud has no Workspace yet, so
// parent-release closes the access there with a call of the cloud
// (provider-identity parent-access-close), and what the Sovereign keeps of that
// cloud must say the same from then on: a plan with the old list would open the
// port again.
const (
	parentRanges = "provisioner_cidrs"
	adminRanges  = "admin_cidrs"
)

// keyAccessClosed is the status key that says the first cloud was read as
// closed for the parent. It is written for a Sovereign on several clouds only:
// on one cloud no call closes the access.
const keyAccessClosed = "pivot.accessClosed"

// AccessClosedKey is the status key under which parent-release records "true"
// once the cloud of group, the first one when nil, is read as closed for the
// parent.
func AccessClosedKey(group *CloudGroup) string {
	if group == nil {
		return keyAccessClosed
	}
	return group.status("accessClosed")
}

// PlannedKey is the fingerprint of the key the plan of the group's cloud, the
// first one when nil, passed with.
func PlannedKey(status map[string]string, group *CloudGroup) string {
	if group == nil {
		return status[KeyPlanKey]
	}
	return status[group.keyPlanKey()]
}

// RunVariables are the variables of the bootstrap runs of one cloud: those of
// its base run and of each of its units. files is the custody bundle and folder
// the cloud's folder in it: "" for the first cloud, CloudGroup.Folder for a
// further one. A unit with a state and no variables is an error, for nobody
// could say what it opened.
func RunVariables(files map[string][]byte, folder string) (base []byte, units map[string][]byte, err error) {
	read := func(dir string) ([]byte, error) {
		if len(files[dir+varsName]) == 0 {
			return nil, fmt.Errorf("the custody bundle holds no file %s", dir+varsName)
		}
		return files[dir+varsName], nil
	}
	if base, err = read(folder); err != nil {
		return nil, nil, err
	}
	units = map[string][]byte{}
	for _, name := range sortedNames(files) {
		rest, ok := strings.CutPrefix(name, folder+"tofu-state/")
		unit, _, below := strings.Cut(rest, "/")
		if !ok || !below || units[unit] != nil {
			continue
		}
		if units[unit], err = read(folder + "tofu-state/" + unit + "/"); err != nil {
			return nil, nil, err
		}
	}
	return base, units, nil
}

// ParentRanges are the address ranges the runs of one cloud opened for the
// parent, sorted. A range the sovereign-admin opened as well is the owner's
// and is not among them.
func ParentRanges(runs ...[]byte) ([]string, error) {
	parent, admin := map[string]bool{}, map[string]bool{}
	for _, raw := range runs {
		var vars map[string]json.RawMessage
		if json.Unmarshal(raw, &vars) != nil {
			return nil, errors.New("the variables of a bootstrap run are not a JSON object")
		}
		for name, into := range map[string]map[string]bool{parentRanges: parent, adminRanges: admin} {
			if vars[name] == nil {
				continue
			}
			var list []string
			if json.Unmarshal(vars[name], &list) != nil {
				return nil, fmt.Errorf("the input %s of a bootstrap run is not a list of address ranges", name)
			}
			for _, s := range list {
				if _, err := netip.ParsePrefix(s); err != nil {
					return nil, fmt.Errorf("the input %s of a bootstrap run holds a value that is no address range", name)
				}
				into[s] = true
			}
		}
	}
	maps.DeleteFunc(parent, func(s string, _ bool) bool { return admin[s] })
	return slices.Sorted(maps.Keys(parent)), nil
}

// ParentAccessInput is the standard input of provider-identity
// parent-access-close and parent-access-read. vars are the variables of the
// base run of the cloud, which name its regions, and creds the key at the
// Sovereign's own path of it.
func ParentAccessInput(vars []byte, creds map[string]string, deploymentID, fqdn string, ranges []string) ([]byte, error) {
	in, err := callCredentials(vars, creds)
	if err != nil {
		return nil, err
	}
	var run struct {
		Regions []struct {
			Code        string `json:"code"`
			CloudRegion string `json:"cloud_region"`
		} `json:"regions"`
	}
	if json.Unmarshal(vars, &run) != nil || len(run.Regions) == 0 {
		return nil, errors.New("the variables of the bootstrap run name no regions")
	}
	regions := make([]map[string]string, 0, len(run.Regions))
	for _, r := range run.Regions {
		regions = append(regions, map[string]string{"code": r.Code, "cloudRegion": r.CloudRegion})
	}
	return json.Marshal(map[string]interface{}{"credentials": in, "deploymentId": deploymentID, "sovereignFqdn": fqdn,
		"regions": regions, "sources": ranges})
}

// ClosedInputs are the variables vars of a bootstrap run with nothing opened
// for the parent, every other input as it was.
func ClosedInputs(vars []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(vars))
	dec.UseNumber()
	var doc map[string]interface{}
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, errors.New("the variables of the bootstrap run are not a JSON object")
	}
	if list, ok := doc[parentRanges].([]interface{}); doc[parentRanges] == nil || ok && len(list) == 0 {
		return vars, nil
	}
	doc[parentRanges] = []string{}
	return json.Marshal(doc)
}

// asClosed is vars as a plan takes them: with nothing opened for the parent
// once the cloud of group is read as closed.
func (p *pivot) asClosed(group *CloudGroup, vars []byte) ([]byte, error) {
	if p.status[AccessClosedKey(group)] != "true" {
		return vars, nil
	}
	return ClosedInputs(vars)
}
