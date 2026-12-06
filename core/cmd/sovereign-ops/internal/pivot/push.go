package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// noClear ends the sentence of a failed read or push of the bucket's state.
const noClear = "nothing is pushed in clear: OpenTofu writes no state it cannot encrypt with the transit key " + transitKey + " of this Sovereign's OpenBao"

// custodyPath is the bootstrap run's folder, stored at the hand-over; read only.
const custodyPath = "catalyst/tofu-phase0-archive"

// custodyFile returns one file of the custody bundle.
func (p *pivot) custodyFile(ctx context.Context, name string) ([]byte, error) {
	if p.custody == nil {
		rec, err := p.kv.get(ctx, custodyPath)
		if err != nil {
			return nil, fmt.Errorf("read the custody bundle %s/%s: %w", kvMount, custodyPath, err)
		}
		if rec == nil {
			return nil, fmt.Errorf("the custody bundle %s/%s holds no value: the parent stores it at the hand-over, before this step", kvMount, custodyPath)
		}
		if id, _ := rec["deploymentId"].(string); id != p.kit.deploymentID {
			return nil, fmt.Errorf("the custody bundle is of deployment %q and this Sovereign of deployment %q", id, p.kit.deploymentID)
		}
		files, _ := rec["files"].(string)
		var enc map[string]string
		if err := json.Unmarshal([]byte(files), &enc); err != nil {
			return nil, fmt.Errorf("the field files of the custody bundle is not a JSON object of files: %w", err)
		}
		p.custody = map[string][]byte{}
		for rel, v := range enc {
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("the file %s of the custody bundle is not base64: %w", rel, err)
			}
			p.custody[rel] = b
		}
	}
	b, ok := p.custody[name]
	if !ok || len(bytes.TrimSpace(b)) == 0 {
		return nil, fmt.Errorf("the custody bundle holds no file %s", name)
	}
	return b, nil
}

// tfstate is what a run reads of a state.
type tfstate struct {
	Serial    uint64            `json:"serial"`
	Lineage   string            `json:"lineage"`
	Resources []json.RawMessage `json:"resources"`
}

// parseState reads a state; an empty input is no state, nil.
func parseState(b []byte) (*tfstate, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var s tfstate
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("not a state: %w", err)
	}
	if s.Lineage == "" {
		return nil, errors.New("a state without a lineage")
	}
	return &s, nil
}

// pull reads the state of the bucket, decrypted by OpenTofu; nil when the
// bucket holds none.
func (p *pivot) pull(ctx context.Context) (*tfstate, error) {
	dir, err := p.stateDir(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the state of %s: %w; %s", stateKey, err, noClear)
	}
	out, _, err := p.tofuRun(ctx, dir, []int{0}, "state", "pull")
	if err != nil {
		return nil, fmt.Errorf("read the state of %s: %w; %s", stateKey, err, noClear)
	}
	s, err := parseState(out)
	if err != nil {
		return nil, fmt.Errorf("the state of %s: %w", stateKey, err)
	}
	return s, nil
}

func (p *pivot) pushHolds(ctx context.Context) (bool, string, error) {
	remote, err := p.pull(ctx)
	if err != nil {
		return false, "", err
	}
	if remote == nil {
		return false, stateKey + " holds no state", nil
	}
	serial, err := strconv.ParseUint(p.status[keyStateSerial], 10, 64)
	if err != nil {
		return false, "the status holds no serial " + keyStateSerial, nil
	}
	if remote.Lineage != p.status[keyStateLineage] {
		return false, fmt.Sprintf("%s holds lineage %s, not the pushed %s", stateKey, remote.Lineage, p.status[keyStateLineage]), nil
	}
	if remote.Serial < serial {
		return false, fmt.Sprintf("%s holds serial %d, lower than the pushed %d", stateKey, remote.Serial, serial), nil
	}
	return true, fmt.Sprintf("%s holds lineage %s at serial %d", stateKey, remote.Lineage, remote.Serial), nil
}

// pushState moves the bootstrap state of the custody bundle, whole, to the
// bucket over no state, a lower serial of its lineage, or another lineage
// without a resource; another lineage with resources stops the step.
func (p *pivot) pushState(ctx context.Context) (string, map[string]string, error) {
	raw, err := p.custodyFile(ctx, "terraform.tfstate")
	if err != nil {
		return "", nil, err
	}
	local, err := parseState(raw)
	if err != nil {
		return "", nil, fmt.Errorf("the terraform.tfstate of the custody bundle: %w", err)
	}
	remote, err := p.pull(ctx)
	if err != nil {
		return "", nil, err
	}
	var ev string
	push, force := true, false
	switch {
	case remote == nil:
		ev = "pushed to the empty " + stateKey
	case remote.Lineage == local.Lineage && remote.Serial >= local.Serial:
		ev, push = fmt.Sprintf("%s holds lineage %s at serial %d, not lower than the bootstrap state's %d; nothing pushed", stateKey, remote.Lineage, remote.Serial, local.Serial), false
	case remote.Lineage == local.Lineage:
		ev = fmt.Sprintf("pushed over serial %d of the same lineage", remote.Serial)
	case len(remote.Resources) > 0:
		return "", nil, fmt.Errorf("%s holds lineage %s with %d resources, and the bootstrap state is lineage %s: another state is there; nothing is pushed over it",
			stateKey, remote.Lineage, len(remote.Resources), local.Lineage)
	default:
		ev, force = fmt.Sprintf("pushed over lineage %s, which holds no resource", remote.Lineage), true
	}
	if push {
		dir, err := p.stateDir(ctx)
		if err != nil {
			return "", nil, err
		}
		file := filepath.Join(dir, "bootstrap.tfstate")
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			return "", nil, fmt.Errorf("write the bootstrap state: %w", err)
		}
		args := []string{"state", "push", "-lock=false"}
		if force {
			args = append(args, "-force")
		}
		if _, _, err := p.tofuRun(ctx, dir, []int{0}, append(args, file)...); err != nil {
			return "", nil, fmt.Errorf("push the bootstrap state to %s: %w; %s", stateKey, err, noClear)
		}
		if err := os.Remove(file); err != nil {
			return "", nil, fmt.Errorf("remove the bootstrap state from the work folder: %w", err)
		}
		if remote, err = p.pull(ctx); err != nil {
			return "", nil, err
		}
	}
	if remote == nil || remote.Lineage != local.Lineage || remote.Serial < local.Serial {
		return "", nil, fmt.Errorf("after the push %s does not hold lineage %s at serial %d or higher", stateKey, local.Lineage, local.Serial)
	}
	return fmt.Sprintf("%s; %s holds lineage %s at serial %d with %d resources", ev, stateKey, remote.Lineage, remote.Serial, len(remote.Resources)),
		map[string]string{keyStateSerial: strconv.FormatUint(remote.Serial, 10), keyStateLineage: remote.Lineage, keyStateResources: strconv.Itoa(len(remote.Resources))}, nil
}
