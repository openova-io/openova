package firstboot

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// stagingDir is the one folder the new form's user data hands its files in:
// the values file and every file the steps read. Its name holds no product
// or company word, so no path of user data does. The program places each
// file at the path today's first boot uses, with today's mode, before the
// first step, and removes the staged copy (shredded where today's shell
// shreds). A node whose user data stages no values file runs as before.
//
// The program runs as root, so it takes only what root put there, and it
// reaches the folder only through stageDir (stagedir.go): the folder and each
// parent a real directory owned by root that others cannot write, checked on
// the open handles, and each entry, opened relative to the folder's handle
// without following a link, a regular file with exactly one link (a second
// name may be a file elsewhere that the shred would destroy), owned by root,
// that neither group nor others can write. Anything else is refused by name
// before anything is changed.
const stagingDir = "/var/lib/node-firstboot"

// stagedValues is the values file in the staging folder.
const stagedValues = stagingDir + "/values.json"

// placedMark records that every staged file is at its final path; a run
// that stopped after it only finishes removing the staged copies. It also
// tells a later run that the node boots from the new form.
const placedMark = doneDir + "/staged"

// stagedFile is one file user data hands the program.
type stagedFile struct {
	name   string            // its name in the staging folder
	final  string            // the path today's first boot uses
	mode   os.FileMode       // the mode it has today
	secret bool              // shredded, as today's shell shreds it
	when   func(Values) bool // nil: always handed
	// render, when set, makes the file the program's own: user data may
	// leave it out, and the program then writes it from the values.
	render func(Values) []byte
}

// renderJoin is today's join file of the template for the token: the join
// Secret of the node pools and its namespace, applied and shredded by the
// seed step. The names and the key are constants of the program; only the
// token comes from the values, and it is never logged.
func renderJoin(token string) []byte {
	return []byte("{apiVersion: v1, kind: Namespace, metadata: {name: catalyst-infra}}\n" +
		"---\n" +
		"{apiVersion: v1, kind: Secret, metadata: {name: k3s-join, namespace: catalyst-infra}, data: {token: " +
		base64.StdEncoding.EncodeToString([]byte(token)) + "}}\n")
}

// stagedFiles are the files of the new form's user data, with today's paths
// and modes (cloudinit-control-plane.tftpl writes them as root). The values
// file is placed last and removed last, so a run that stopped part way still
// finds its values.
var stagedFiles = []stagedFile{
	{name: seedName, final: catalystDir + "/" + seedName, mode: 0o600, secret: true},
	{name: "cloud-credentials-secret.yaml", final: catalystDir + "/cloud-credentials-secret.yaml", mode: 0o600, secret: true},
	{name: "k3s-join.yaml", final: catalystDir + "/k3s-join.yaml", mode: 0o600, secret: true,
		render: func(v Values) []byte { return renderJoin(v.Str("k3s_agent_token")) }},
	{name: "sovereign-seal-profile.yaml", final: catalystDir + "/sovereign-seal-profile.yaml", mode: 0o644},
	{name: "oci_fetch", final: catalystDir + "/oci_fetch", mode: 0o700},
	{name: "crossplane-provider.yaml", final: catalystDir + "/crossplane-provider.yaml", mode: 0o644,
		when: func(v Values) bool { return v.Str("crossplane_provider_yaml") != "" }},
	{name: "values.json", final: defaultValues, mode: 0o600, secret: true},
}

// dest is the path a staged file is placed at: the values file goes where
// the run reads its values.
func (b *boot) dest(f stagedFile) string {
	if f.final == defaultValues {
		return b.values
	}
	return b.path(f.final)
}

// handed returns the staged files the values call for.
func handed(v Values) []stagedFile {
	var out []stagedFile
	for _, f := range stagedFiles {
		if f.when == nil || f.when(v) {
			out = append(out, f)
		}
	}
	return out
}

// loadStaged reads the values through the staging folder's handle, then
// fills them from the parent's constants of the image as loadWithDefaults
// does for a values file on disk.
func (b *boot) loadStaged(d *stageDir) (Values, []string, error) {
	data, err := d.read("values.json")
	if err != nil {
		return nil, nil, err
	}
	v, err := parseValues(d.name+"/values.json", data)
	if err != nil {
		return nil, nil, err
	}
	defs, err := loadDefaults(b.root)
	if err != nil || defs == nil {
		return v, nil, err
	}
	return v, withDefaults(v, defs), nil
}

// checkStaged refuses an entry of the staging folder that is not a regular
// file root alone can write, and a staging folder that lacks a file the
// values call for, naming every one. Once placed, nothing can be missing.
func (b *boot) checkStaged(d *stageDir) error {
	names := make([]string, 0, len(stagedFiles))
	for _, f := range stagedFiles {
		names = append(names, f.name)
	}
	if err := d.refuse(names, nil); err != nil {
		return err
	}
	if _, err := os.Stat(b.path(placedMark)); err != nil {
		var missing []string
		for _, f := range handed(b.v) {
			if !d.has(f.name) && f.render == nil {
				missing = append(missing, f.name)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("staging folder %s: missing files: %s", d.name, strings.Join(missing, ", "))
		}
	}
	return b.checkSeal(true)
}

// place copies every staged file to its final path with today's mode and
// owner (root), writing the program's own file where user data left it out
// and the release registry's login where the seed lacks it (withLogin),
// marks the placement, then removes the staged copies, all through the
// folder's handle. It runs only after checkStaged took every entry, reads
// every file before it writes one, so a seed it cannot complete is refused
// before any change, and writes nothing once a name of the folder's path no
// longer holds the folder that was checked.
func (b *boot) place(d *stageDir) error {
	files := handed(b.v)
	var rendered []string
	composed := false
	if _, err := os.Stat(b.path(placedMark)); err != nil {
		contents := make([][]byte, len(files))
		for i, f := range files {
			data, err := d.read(f.name)
			if errors.Is(err, fs.ErrNotExist) && f.render != nil {
				data, err = f.render(b.v), nil
				rendered = append(rendered, f.name)
			}
			if err == nil && f.name == seedName {
				data, composed, err = withLogin(data, b.v)
			}
			if err != nil {
				return err
			}
			contents[i] = data
		}
		for i, f := range files {
			data := contents[i]
			if err := d.still(); err != nil {
				return err
			}
			p := b.dest(f)
			if err := writeFile(p, data, f.mode); err != nil {
				return err
			}
			if os.Geteuid() == 0 {
				if err := os.Chown(p, 0, 0); err != nil {
					return err
				}
			}
		}
		if err := touch(b.path(placedMark)); err != nil {
			return err
		}
	}
	for _, f := range stagedFiles {
		var err error
		if f.secret {
			err = d.shred(f.name)
		} else {
			err = d.remove(f.name)
		}
		if err != nil {
			return err
		}
	}
	msg := fmt.Sprintf("placed %d staged files", len(files)-len(rendered))
	if len(rendered) > 0 {
		msg += " and rendered " + strings.Join(rendered, ", ")
	}
	if composed {
		msg += " and composed the release registry's login"
	}
	b.logf("%s", msg)
	return nil
}
