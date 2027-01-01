package release

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// The two questions the release asks of every cloud of a Sovereign on more than
// one: is what the creation opened for the parent closed, and does the cloud
// accept the Sovereign's key. The answer comes from the cloud, never from what
// the step did, and an answer that is not known holds the release as an answer
// "no" does. Each error names the cloud. A Sovereign on one cloud is asked
// neither here: credential-revoke judges its key and its own Workspace closes
// its access.

// cloudOf is one cloud of the Sovereign.
type cloudOf struct {
	provider string
	group    *pivot.CloudGroup // nil for the first cloud
}

func (c cloudOf) String() string {
	if c.group == nil {
		return "the first cloud (" + c.provider + ")"
	}
	return c.group.String()
}

func (c cloudOf) folder(id string) string {
	if c.group == nil {
		return ""
	}
	return c.group.Folder(id)
}

// severalClouds are the first cloud and each further one, and nil for a
// Sovereign on one cloud.
func (r *releaser) severalClouds() ([]cloudOf, error) {
	groups, err := pivot.CloudGroups(r.kit.regions, r.kit.providers, r.kit.self, r.kit.provider)
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	out := []cloudOf{{provider: r.kit.provider}}
	for i := range groups {
		out = append(out, cloudOf{provider: groups[i].Provider, group: &groups[i]})
	}
	return out, nil
}

// bundleFiles are the files of the custody bundle, read once.
func (r *releaser) bundleFiles(ctx context.Context) (map[string][]byte, error) {
	if r.files != nil {
		return r.files, nil
	}
	rec, err := r.bao.get(ctx, custodyPath)
	if err != nil {
		return nil, err
	}
	if id, _ := rec["deploymentId"].(string); id != r.kit.deploymentID {
		return nil, fmt.Errorf("the custody bundle %s belongs to deployment %q, not %s", custodyPath, id, r.kit.deploymentID)
	}
	enc, err := custodybundle.Files(ctx, rec, r.bao.get)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for name, v := range enc {
		if files[name], err = base64.StdEncoding.DecodeString(v); err != nil {
			return nil, fmt.Errorf("the custody bundle's file %s is not base64", name)
		}
	}
	r.files = files
	return files, nil
}

// keyOf is the key at the Sovereign's own path of the cloud c.
func (r *releaser) keyOf(ctx context.Context, c cloudOf) (map[string]string, error) {
	own, err := r.ownKey(ctx, c.provider)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c, err)
	}
	return own, nil
}

// keysAccepted asks the clouds of a Sovereign on more than one whether each
// accepts the key the Sovereign holds for it, the first one too when all is
// set. A key that is refused opens the route for another one of that cloud, a
// key no plan has passed with has the pivot run again, and a cloud that gives
// no answer is asked again by the next run.
func (r *releaser) keysAccepted(ctx context.Context, all bool) (string, error) {
	clouds, err := r.severalClouds()
	if err != nil {
		return "", err
	}
	files := map[string][]byte{}
	if len(clouds) > 0 {
		if files, err = r.bundleFiles(ctx); err != nil {
			return "", err
		}
	}
	const held = "the parent is not asked to erase its copy"
	var said []string
	for _, c := range clouds {
		if c.group == nil && !all {
			continue
		}
		own, err := r.keyOf(ctx, c)
		if err != nil {
			return "", &ownerwait.PivotOwed{Err: fmt.Errorf("%w: %s", err, held)}
		}
		path := pivot.OwnKeyPath(c.provider)
		// A pivot of an older release recorded no key of the first cloud's plan.
		if on := pivot.PlannedKey(r.status, c.group); on != cloudkey.Fingerprint(c.provider, own) && (c.group != nil || on != "") {
			return "", &ownerwait.PivotOwed{Err: fmt.Errorf("%s: secret/%s holds another key than the one the plan of ownership-pivot passed with: %s", c, path, held)}
		}
		base, _, err := pivot.RunVariables(files, c.folder(r.kit.deploymentID))
		if err != nil {
			return "", fmt.Errorf("%s: %w: %s", c, err, held)
		}
		dead, err := r.keyDead(ctx, c.provider, base, own)
		if err != nil {
			return "", fmt.Errorf("%s does not say whether it accepts the Sovereign's key: %w: %s", c, err, held)
		}
		if dead {
			return "", &ownerwait.KeyRefused{Provider: c.provider, Fields: slices.Sorted(maps.Keys(own)),
				Err: fmt.Errorf("%s refuses the Sovereign's own key at secret/%s: %s", c, path, held)}
		}
		said = append(said, c.String()+" accepts the Sovereign's own key")
	}
	return strings.Join(said, "; "), nil
}

// parentOpening is what the creation opened for the parent on one cloud.
type parentOpening struct {
	cloudOf
	input  []byte   // of the two verbs; nil when nothing was opened
	inputs []string // of a further cloud: the runs whose variables the Sovereign keeps
}

func (r *releaser) openings(ctx context.Context) ([]parentOpening, error) {
	clouds, err := r.severalClouds()
	if err != nil || len(clouds) == 0 {
		return nil, err
	}
	files, err := r.bundleFiles(ctx)
	if err != nil {
		return nil, err
	}
	var out []parentOpening
	for _, c := range clouds {
		o := parentOpening{cloudOf: c}
		base, units, err := pivot.RunVariables(files, c.folder(r.kit.deploymentID))
		if err != nil {
			return nil, fmt.Errorf("%s: what was opened for the parent is not known: %w", c, err)
		}
		if c.group != nil {
			o.inputs = append(o.inputs, c.group.BaseName())
			for _, u := range slices.Sorted(maps.Keys(units)) {
				o.inputs = append(o.inputs, c.group.UnitName(u))
			}
		}
		ranges, err := pivot.ParentRanges(append(slices.Collect(maps.Values(units)), base)...)
		if err != nil {
			return nil, fmt.Errorf("%s: what was opened for the parent is not known: %w", c, err)
		}
		if len(ranges) > 0 {
			own, err := r.keyOf(ctx, c)
			if err != nil {
				return nil, err
			}
			if o.input, err = pivot.ParentAccessInput(base, own, r.kit.deploymentID, r.kit.fqdn, ranges); err != nil {
				return nil, fmt.Errorf("%s: what was opened for the parent is not known: %w", c, err)
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// accessCall runs one parent-access verb and returns its standard output.
func (r *releaser) accessCall(ctx context.Context, o parentOpening, verb string) ([]byte, error) {
	out, errOut, code, err := r.d.identity.run(ctx, r.cfg.workdir, nil, o.input, verb, "--provider", o.provider)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %s: %w", o, verb, err)
	case code == 4:
		return nil, fmt.Errorf("%s: whether the parent's access is closed is not known: its pack has no call for it: %s", o, firstLine(errOut))
	case code != 0:
		return nil, ops.Transient(fmt.Errorf("%s: whether the parent's access is closed is not known: provider-identity %s exited %d: %s", o, verb, code, firstLine(errOut)))
	}
	return out, nil
}

// stillOpen is what the cloud says is open for the parent.
func (r *releaser) stillOpen(ctx context.Context, o parentOpening) ([]string, error) {
	if o.input == nil {
		return nil, nil
	}
	out, err := r.accessCall(ctx, o, "parent-access-read")
	if err != nil {
		return nil, err
	}
	var v struct {
		Open *[]string `json:"open"`
	}
	if json.Unmarshal(out, &v) != nil || v.Open == nil {
		return nil, ops.Transient(fmt.Errorf("%s: whether the parent's access is closed is not known: provider-identity parent-access-read answered without a list", o))
	}
	return *v.Open, nil
}

// cloudAccessLeft names what each cloud of a Sovereign on more than one still
// has open for the parent; said is the evidence when nothing is.
func (r *releaser) cloudAccessLeft(ctx context.Context) (left []string, said string, err error) {
	openings, err := r.openings(ctx)
	if err != nil || len(openings) == 0 {
		return nil, "", err
	}
	var read []string
	for _, o := range openings {
		open, err := r.stillOpen(ctx, o)
		if err != nil {
			return nil, "", err
		}
		for _, line := range open {
			left = append(left, o.String()+" is still open for the parent: "+line)
		}
		if o.input == nil {
			read = append(read, o.String()+" had nothing open")
		} else {
			read = append(read, o.String()+" is read as closed")
		}
	}
	return left, "for the parent " + strings.Join(read, " and "), nil
}

// The reads after a close, and the pause between two: a cloud may take a while
// to show its own change.
const (
	accessReads = 5
	accessPause = 3 * time.Second
)

// closeCloudAccess closes what the creation opened for the parent on every
// cloud of a Sovereign on more than one, and reads each back. A cloud read as
// closed is recorded at once with the variables the Sovereign keeps of it, so
// that a later plan of it does not open the port again.
func (r *releaser) closeCloudAccess(ctx context.Context) (string, error) {
	openings, err := r.openings(ctx)
	if err != nil {
		return "", err
	}
	for _, o := range openings {
		if o.input == nil {
			continue
		}
		if _, err := r.accessCall(ctx, o, "parent-access-close"); err != nil {
			return "", err
		}
		for i := 1; ; i++ {
			open, err := r.stillOpen(ctx, o)
			if err != nil {
				return "", err
			}
			if len(open) == 0 {
				break
			}
			if i == accessReads {
				return "", fmt.Errorf("%s is still open for the parent after its rules were removed: %s", o, strings.Join(open, "; "))
			}
			if err := r.d.sleep(ctx, accessPause); err != nil {
				return "", err
			}
		}
		if err := r.recordClosed(ctx, o); err != nil {
			return "", fmt.Errorf("%s: %w", o, err)
		}
	}
	left, said, err := r.cloudAccessLeft(ctx)
	if err == nil && len(left) > 0 {
		err = errors.New(strings.Join(left, "; "))
	}
	return said, err
}

// recordClosed empties the parent's address list in the variables the Sovereign
// keeps of a further cloud, and records the cloud as closed.
func (r *releaser) recordClosed(ctx context.Context, o parentOpening) error {
	for _, name := range o.inputs {
		path := pivot.GroupInputsPath(name)
		rec, err := r.bao.get(ctx, path)
		if err != nil {
			return err
		}
		held, _ := rec["variables"].(string)
		if held == "" {
			return &ownerwait.PivotOwed{Err: fmt.Errorf("secret/%s holds no variables: ownership-pivot keeps them", path)}
		}
		closed, err := pivot.ClosedInputs([]byte(held))
		if err != nil {
			return fmt.Errorf("secret/%s: %w", path, err)
		}
		if string(closed) == held {
			continue
		}
		next := maps.Clone(rec)
		next["variables"] = string(closed)
		if err := r.bao.put(ctx, path, next); err != nil {
			return fmt.Errorf("write its variables to secret/%s: %w", path, err)
		}
	}
	key := pivot.AccessClosedKey(o.group)
	if r.status[key] == "true" {
		return nil
	}
	if err := r.d.cluster.patchConfigMap(ctx, r.cfg.statusNS, r.cfg.statusName, map[string]string{key: "true"}); err != nil {
		return err
	}
	r.status[key] = "true"
	return nil
}
