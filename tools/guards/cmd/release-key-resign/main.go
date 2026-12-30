// Command release-key-resign holds every rule of .github/workflows/release-key-resign.yaml,
// which, started by hand on main, signs with the release key every chart and image under
// ghcr.io/openova-io that a release of main lists (docs/RUNBOOKS.md 2.16). The workflow only
// calls it: a refusal in a workflow's shell is tested by nothing. A refusal exits 1; a usage
// error, or a file that cannot be read or written, exits 2.
//
// on-main -ref <ref> refuses every ref but refs/heads/main, the one where the action signs.
//
// list -release <release.yaml> reads the JSON of the release builder (scripts/release-tool),
// keeps a chart openova-io/<n> (ghcr.io/openova-io/<n>), an image openova-io/openova/<n>
// and an image proxy-ghcr/openova-io/<n> (ghcr.io/openova-io/<n>), counts the others and
// prints {"include":[{"kind","name","digest","version"}]}: one row per address <name>@<digest>
// in the order of release.yaml, the chart's if one of its artifacts is a chart (two legs
// would update one signature list at once), version the lowest tag in the order of semantic
// versions (1.9.0 before 1.10.0). It refuses another schemaVersion, a digest that is not
// sha256: and 64 hex characters, a chart without a semantic version tag, no row, 257 rows.
//
// chart -name -version -digest -dest [-helm] runs helm pull oci://<name>, copies its output
// to standard error and prints sbom-source=file:<the packaged chart>. It refuses a failed
// pull, output without exactly one Digest line of sha256: and 64 hex characters (a digest
// it cannot read is never a pass), another digest, and not one packaged chart, not empty.
//
// unsigned -matrix <file> -key <public key> [-cosign] [-all] reads the matrix of list
// and prints the rows to sign: it leaves out a row only when the check of verify below, which
// is the check of the release train, passes for it. Cosign's exit codes 10 (no signature) and
// 12 (no signature of this key) keep the row. Any other answer (a registry that refuses or
// does not answer) says nothing about the row: once every row was asked, the rows without an
// answer are asked again, three times in all, and then refused without a matrix. It names every row, left out or kept, on standard error. When
// nothing is to sign it prints {"include":[]}. With -all it keeps every row and asks nothing.
//
// verify -matrix <file> -key <public key> [-cosign] runs cosign verify --key <key>
// --insecure-ignore-tlog=true for every row, names each that fails, prints "verified N of
// M", and refuses unless N is M, and an empty matrix or a malformed row.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	schemaVersion = "release.catalyst.openova.io/v1"
	maxRows       = 256
	ghcr          = "ghcr.io/"

	// The exit codes of cosign v2 for an artifact it read and that does not verify
	// (cmd/cosign/errors/exit_codes.go of cosign); every other failure exits 1.
	noSignature         = 10
	noMatchingSignature = 12
	// tries is how often unsigned asks about one row before it refuses.
	tries = 3
)

var (
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	semverRe = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)
)

// row is one leg of the matrix.
type row struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Digest  string `json:"digest"`
	Version string `json:"version,omitempty"`
}

type matrix struct {
	Include []row `json:"include"`
}

// refusal is a finding of a subcommand (exit 1), not a usage error.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const usage = "usage: release-key-resign on-main -ref <ref> | list -release <release.yaml> | chart -name <name> -version <tag> -digest <digest> -dest <dir> [-helm <program>] | unsigned -matrix <file> -key <public key> [-cosign <program>] [-all] | verify -matrix <file> -key <public key> [-cosign <program>]"

func run(args []string, out, errw io.Writer) int {
	err := errors.New(usage)
	if len(args) > 0 {
		if cmd := map[string]func([]string, io.Writer, io.Writer) error{"on-main": onMain, "list": list, "chart": chart, "unsigned": unsigned, "verify": verify}[args[0]]; cmd != nil {
			err = cmd(args[1:], out, errw)
		}
	}
	var r refusal
	switch {
	case err == nil:
		return 0
	case errors.As(err, &r):
		say(errw, "::error::release-key-resign: %s\n", r.msg)
		return 1
	}
	say(errw, "release-key-resign: %v\n", err)
	return 2
}

func onMain(args []string, _, errw io.Writer) error {
	fs := flag.NewFlagSet("on-main", flag.ContinueOnError)
	fs.SetOutput(errw)
	ref := fs.String("ref", "", "the ref of the run, $GITHUB_REF")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New(usage)
	}
	if *ref != "refs/heads/main" {
		return refuse("this run is on %q; it signs with the release key, which is used on refs/heads/main only. Start it on main.", *ref)
	}
	return nil
}

// lessNum orders two numbers written without leading zeros.
func lessNum(a, b string) bool { return len(a) < len(b) || len(a) == len(b) && a < b }

// lessVersion orders two semantic versions: by their numbers, a pre-release before its
// release, two pre-releases by their identifiers (a number before a word).
func lessVersion(a, b string) bool {
	x, y := semverRe.FindStringSubmatch(a), semverRe.FindStringSubmatch(b)
	for i := 1; i <= 3; i++ {
		if x[i] != y[i] {
			return lessNum(x[i], y[i])
		}
	}
	if x[4] == "" || y[4] == "" {
		return x[4] != "" && y[4] == ""
	}
	p, q := strings.Split(x[4], "."), strings.Split(y[4], ".")
	for i := 0; i < len(p) && i < len(q); i++ {
		np, nq := strings.Trim(p[i], "0123456789") == "", strings.Trim(q[i], "0123456789") == ""
		switch {
		case p[i] == q[i]:
		case np && nq:
			return lessNum(p[i], q[i])
		case np != nq:
			return np
		default:
			return p[i] < q[i]
		}
	}
	return len(p) < len(q)
}

func list(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(errw)
	file := fs.String("release", "", "the release.yaml the release builder wrote")
	if err := fs.Parse(args); err != nil || *file == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	raw, err := os.ReadFile(*file) // #nosec G304 -- the release.yaml the workflow names
	if err != nil {
		return err
	}
	var rel struct {
		SchemaVersion string `json:"schemaVersion"`
		Artifacts     []struct {
			Path, Digest, Kind string
			Tags               []string
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	if rel.SchemaVersion != schemaVersion {
		return refuse("%s: schemaVersion is %q, want %s", *file, rel.SchemaVersion, schemaVersion)
	}
	var rows []row
	at, merged, left := map[string]int{}, 0, map[string]int{}
	for i, a := range rel.Artifacts {
		if !digestRe.MatchString(a.Digest) {
			return refuse("%s: artifacts[%d] %s has the digest %q, want sha256: and 64 hex characters", *file, i, a.Path, a.Digest)
		}
		r := row{Kind: a.Kind, Digest: a.Digest}
		switch {
		case a.Kind == "chart" && strings.HasPrefix(a.Path, "openova-io/"):
			for _, t := range a.Tags {
				if semverRe.MatchString(t) && (r.Version == "" || lessVersion(t, r.Version)) {
					r.Version = t
				}
			}
			if r.Version == "" {
				return refuse("%s: the chart %s@%s has no tag that is a semantic version, so its leg cannot pull it", *file, a.Path, a.Digest)
			}
			r.Name = ghcr + a.Path
		case a.Kind == "image" && strings.HasPrefix(a.Path, "openova-io/openova/"):
			r.Name = ghcr + a.Path
		case a.Kind == "image" && strings.HasPrefix(a.Path, "proxy-ghcr/openova-io/"):
			r.Name = ghcr + strings.TrimPrefix(a.Path, "proxy-ghcr/")
		default:
			left[a.Kind]++
			continue
		}
		if i, ok := at[r.Name+"@"+r.Digest]; ok {
			merged++
			if rows[i].Kind != "chart" && r.Kind == "chart" {
				rows[i] = r // the chart's leg pulls it for the bill of materials of its attestation
			}
			continue
		}
		at[r.Name+"@"+r.Digest] = len(rows)
		rows = append(rows, r)
	}
	switch {
	case len(rows) == 0:
		return refuse("%s lists no chart and no image under ghcr.io/openova-io", *file)
	case len(rows) > maxRows:
		return refuse("%s lists %d charts and images under ghcr.io/openova-io, more than the %d legs a matrix holds", *file, len(rows), maxRows)
	}
	b, err := json.Marshal(matrix{Include: rows})
	if err != nil {
		return err
	}
	charts, kinds := 0, []string{}
	for _, r := range rows {
		if r.Kind == "chart" {
			charts++
		}
	}
	for k, n := range left {
		kinds = append(kinds, fmt.Sprintf("%s %d", k, n))
	}
	sort.Strings(kinds)
	say(errw, "release-key-resign: %d rows (%d charts, %d images) of %d artifacts; %d of one address with a row merged into it; left out, not a chart or image under ghcr.io/openova-io: [%s]\n",
		len(rows), charts, len(rows)-charts, len(rel.Artifacts), merged, strings.Join(kinds, ", "))
	_, err = fmt.Fprintf(out, "%s\n", b)
	return err
}

func chart(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("chart", flag.ContinueOnError)
	fs.SetOutput(errw)
	name, version := fs.String("name", "", "the chart"), fs.String("version", "", "its version tag")
	want, dest := fs.String("digest", "", "the listed digest"), fs.String("dest", "", "the folder to pull into")
	helm := fs.String("helm", "helm", "the helm program")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *name == "" || *version == "" || *want == "" || *dest == "" {
		return errors.New(usage)
	}
	ref := *name + ":" + *version
	if err := os.MkdirAll(*dest, 0o750); err != nil {
		return err
	}
	b, err := exec.Command(*helm, "pull", "oci://"+*name, "--version", *version, "--destination", *dest).CombinedOutput() // #nosec G204 -- helm with a row of the matrix
	_, _ = errw.Write(b)
	if err != nil {
		return refuse("helm pull of %s failed: %v", ref, err)
	}
	var got []string
	for _, l := range strings.Split(string(b), "\n") {
		if d, ok := strings.CutPrefix(strings.TrimSpace(l), "Digest: "); ok {
			got = append(got, strings.TrimSpace(d))
		}
	}
	switch {
	case len(got) != 1 || !digestRe.MatchString(got[0]):
		return refuse("helm pull of %s printed %q as its Digest lines, not one sha256: and 64 hex characters, so the digest it pulled is not known; the release lists %s", ref, got, *want)
	case got[0] != *want:
		return refuse("%s has the digest %s, and the release lists %s", ref, got[0], *want)
	}
	tgz, _ := filepath.Glob(filepath.Join(*dest, "*.tgz"))
	if len(tgz) != 1 {
		return refuse("helm pull of %s wrote %d packaged charts into %s, want one", ref, len(tgz), *dest)
	}
	if fi, err := os.Stat(tgz[0]); err != nil || fi.Size() == 0 {
		return refuse("helm pull of %s wrote an empty packaged chart %s", ref, tgz[0])
	}
	_, err = fmt.Fprintf(out, "sbom-source=file:%s\n", tgz[0])
	return err
}

// readMatrix reads the matrix that list printed and refuses one without a row or with a row
// that names no digest.
func readMatrix(file string) ([]row, error) {
	raw, err := os.ReadFile(file) // #nosec G304 -- the matrix the workflow names
	if err != nil {
		return nil, err
	}
	var m matrix
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(m.Include) == 0 {
		return nil, refuse("%s holds no row, so nothing was verified", file)
	}
	for i, r := range m.Include {
		if r.Name == "" || !digestRe.MatchString(r.Digest) {
			return nil, refuse("%s: row %d is %q@%q, want a name and sha256: and 64 hex characters", file, i, r.Name, r.Digest)
		}
	}
	return m.Include, nil
}

// cosignVerify is the one check of a row, of verify (which the release train runs too) and of
// unsigned: nil when the digest carries a signature of the key; else the error of the program
// and the end of what it said.
func cosignVerify(cosign, key string, r row) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(cosign, "verify", "--key", key, "--insecure-ignore-tlog=true", r.Name+"@"+r.Digest) // #nosec G204 -- cosign with a row of the matrix
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	err := cmd.Run()
	msg := strings.TrimSpace(stderr.String())
	return msg[max(0, len(msg)-300):], err
}

func unsigned(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("unsigned", flag.ContinueOnError)
	fs.SetOutput(errw)
	file := fs.String("matrix", "", "the matrix that list printed")
	key := fs.String("key", "", "the public half of the release key, keys/release-cosign.pub")
	cosign := fs.String("cosign", "cosign", "the cosign program")
	all := fs.Bool("all", false, "keep every row, also one that verifies")
	if err := fs.Parse(args); err != nil || *file == "" || *key == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	rows, err := readMatrix(*file)
	if err != nil {
		return err
	}
	var why []string
	if !*all {
		if why, err = whyUnsigned(*cosign, *key, rows, errw); err != nil {
			return err
		}
	}
	sign := []row{} // never null: the workflow compares the empty matrix by its text
	for i, r := range rows {
		switch {
		case *all:
			say(errw, "to sign, as every row: %s %s@%s\n", r.Kind, r.Name, r.Digest)
		case why[i] == "":
			say(errw, "verifies already: %s %s@%s\n", r.Kind, r.Name, r.Digest)
			continue
		default:
			say(errw, "to sign, %s: %s %s@%s\n", why[i], r.Kind, r.Name, r.Digest)
		}
		sign = append(sign, r)
	}
	b, err := json.Marshal(matrix{Include: sign})
	if err != nil {
		return err
	}
	if *all {
		say(errw, "release-key-resign: %d of %d rows to sign; whether they verify already was not asked\n", len(sign), len(rows))
	} else {
		say(errw, "release-key-resign: %d of %d rows verify already with the release key, %d to sign\n", len(rows)-len(sign), len(rows), len(sign))
	}
	_, err = fmt.Fprintf(out, "%s\n", b)
	return err
}

// whyUnsigned holds one entry per row: empty when the row verifies, else why it does not, when
// cosign read the row and found no signature of the key. The rows with an answer that says
// neither are asked again after all others, and refused when the last pass leaves one.
func whyUnsigned(cosign, key string, rows []row, errw io.Writer) ([]string, error) {
	why := make([]string, len(rows))
	open := make([]int, len(rows))
	for i := range rows {
		open[i] = i
	}
	var unknown []string
	for try := 1; try <= tries && len(open) > 0; try++ {
		var again []int
		unknown = nil
		for _, i := range open {
			r := rows[i]
			msg, err := cosignVerify(cosign, key, r)
			var exit *exec.ExitError
			switch {
			case err == nil:
			case !errors.As(err, &exit):
				return nil, err // cosign did not start
			case exit.ExitCode() == noSignature:
				why[i] = "no signature"
			case exit.ExitCode() == noMatchingSignature:
				why[i] = "no signature of the release key"
			default:
				say(errw, "try %d of %d for %s@%s: %v %s\n", try, tries, r.Name, r.Digest, err, msg)
				again = append(again, i)
				unknown = append(unknown, fmt.Sprintf("whether %s %s@%s verifies is not known after %d tries: %v %s", r.Kind, r.Name, r.Digest, tries, err, msg))
			}
		}
		open = again
	}
	if len(open) > 0 {
		return nil, refuse("%s", strings.Join(unknown, "; "))
	}
	return why, nil
}

func verify(args []string, out, errw io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(errw)
	file := fs.String("matrix", "", "the matrix that list printed")
	key := fs.String("key", "", "the public half of the release key, keys/release-cosign.pub")
	cosign := fs.String("cosign", "cosign", "the cosign program")
	if err := fs.Parse(args); err != nil || *file == "" || *key == "" || fs.NArg() != 0 {
		return errors.New(usage)
	}
	rows, err := readMatrix(*file)
	if err != nil {
		return err
	}
	ok := 0
	for _, r := range rows {
		ref := r.Name + "@" + r.Digest
		if msg, err := cosignVerify(*cosign, *key, r); err != nil {
			say(out, "::error::not verified with the release key: %s %s: %v %s\n", r.Kind, ref, err, msg)
			continue
		}
		ok++
		say(out, "ok %s %s\n", r.Kind, ref)
	}
	say(out, "verified %d of %d\n", ok, len(rows))
	if ok != len(rows) {
		return refuse("%d of %d listed digests carry no signature of the release key", len(rows)-ok, len(rows))
	}
	return nil
}
