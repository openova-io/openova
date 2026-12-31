package etcdsnapshotkey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	k3s       = "/usr/local/bin/k3s"
	systemctl = "/usr/bin/systemctl"

	// config is what k3s reads at every call, with the files of config+".d".
	config = "/etc/rancher/k3s/config.yaml"

	// scheduled is the name k3s gives the snapshots of its schedule. A snapshot
	// under it counts for the retention of ADR-0036 B1.
	scheduled = "etcd-snapshot"

	// The two settings of the pair, by name.
	accessSetting = "etcd-s3-access-key"
	secretSetting = "etcd-s3-secret-key" // #nosec G101 -- the name of a setting, not a value

	// stateFile holds, for the pair in the file, the k3s process that ran when
	// it was put there. It holds no key.
	stateFile = "/var/lib/sovereign-ops/etcd-snapshot-key.json"
)

// settings maps the two parts of the pair to their settings.
var settings = map[string]string{bringup.StorageAccessKey: accessSetting, bringup.StorageSecretKey: secretSetting}

// Replaced by the tests.
var (
	proc = "/proc"

	// run runs one program of the node in the node's root and returns its two
	// outputs. systemctl reaches the node's systemd from a chroot only with
	// SYSTEMD_IGNORE_CHROOT; the root, and so the socket, is the node's. The
	// environment is fixed: k3s would take a key or a file from it.
	run = func(ctx context.Context, root, program string, args ...string) (stdout, stderr []byte, err error) {
		cmd := exec.CommandContext(ctx, program, args...) // #nosec G204 -- two fixed programs with arguments of this package
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
		cmd.Dir = "/"
		cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LC_ALL=C", "SYSTEMD_IGNORE_CHROOT=1"}
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err = cmd.Run()
		return o.Bytes(), e.Bytes(), err
	}
)

// host is one control-plane node.
type host struct{ root, node string }

func (h *host) path(p string) string { return filepath.Join(h.root, p) }

// snapshotFile is bringup.SnapshotFile as read.
type snapshotFile struct {
	body []byte
	pair map[string]string
	rest map[string]any // every setting but the two of the pair
}

func parseFile(body []byte) (*snapshotFile, error) {
	f := &snapshotFile{body: body, pair: map[string]string{}, rest: map[string]any{}}
	if err := yaml.Unmarshal(body, &f.rest); err != nil {
		// The parser's text may quote a line of the file.
		return nil, fmt.Errorf("%s is no YAML", bringup.SnapshotFile)
	}
	for part, setting := range settings {
		v, _ := f.rest[setting].(string)
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("%s holds no %s", bringup.SnapshotFile, setting)
		}
		f.pair[part] = v
		delete(f.rest, setting)
	}
	return f, nil
}

// read reads the file and makes sure that it alone decides which pair k3s uses,
// and that the timer knows the schedule.
func (h *host) read() (*snapshotFile, error) {
	body, err := os.ReadFile(h.path(bringup.SnapshotFile)) // #nosec G304 -- a fixed path in the node's root
	if err != nil {
		return nil, fmt.Errorf("the node's file of the etcd snapshots: %w", err)
	}
	f, err := parseFile(body)
	if err != nil {
		return nil, err
	}
	if c, ok := f.rest["etcd-snapshot-schedule-cron"]; ok && c != cron {
		return nil, fmt.Errorf("the node's snapshot schedule is %q, and the timer covers %q only", c, cron)
	}
	files := []string{config}
	entries, err := os.ReadDir(h.path(config + ".d"))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if p := config + ".d/" + e.Name(); !e.IsDir() && p != bringup.SnapshotFile && (strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml")) {
			files = append(files, p)
		}
	}
	for _, p := range files {
		b, err := os.ReadFile(h.path(p)) // #nosec G304 -- a k3s configuration file in the node's root
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		other := map[string]any{}
		if err := yaml.Unmarshal(b, &other); err != nil {
			return nil, fmt.Errorf("%s is no YAML", p)
		}
		for name := range other {
			switch s := strings.TrimPrefix(strings.TrimSuffix(name, "+"), "etcd-"); s {
			case "s3-access-key", "s3-secret-key", "s3-session-token", "s3-config-secret":
				return nil, fmt.Errorf("%s sets %s too, so %s does not decide which key k3s uses", p, name, bringup.SnapshotFile)
			}
		}
	}
	return f, nil
}

// prepare writes the file with the new pair beside the old one, where k3s does
// not read it, reads it back and compares every other setting. It returns the
// path in the node's root.
func (h *host) prepare(old *snapshotFile, pair map[string]string) (string, error) {
	body := old.body
	for part, setting := range settings {
		line := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(setting) + `[ \t]*:.*$`)
		if n := len(line.FindAllIndex(body, -1)); n != 1 {
			return "", fmt.Errorf("%s holds %d lines %s, not one", bringup.SnapshotFile, n, setting)
		}
		value, err := json.Marshal(pair[part]) // a JSON string is a YAML string
		if err != nil {
			return "", err
		}
		body = line.ReplaceAllLiteral(body, append([]byte(setting+": "), value...))
	}
	next := filepath.Join(filepath.Dir(bringup.SnapshotFile), "."+filepath.Base(bringup.SnapshotFile)+".next")
	if err := write(h.path(next), bytes.NewReader(body), 0o600); err != nil {
		return "", err
	}
	got, err := os.ReadFile(h.path(next)) // #nosec G304 -- the file written above
	if err == nil {
		var f *snapshotFile
		if f, err = parseFile(got); err == nil && (!reflect.DeepEqual(f.pair, pair) || !reflect.DeepEqual(f.rest, old.rest)) {
			err = errors.New("the new file differs from the old one in more than the two key values")
		}
	}
	if err != nil {
		return "", errors.Join(err, os.Remove(h.path(next)))
	}
	return next, nil
}

// putBack restores the old file and what is recorded with it, then removes what
// the failed attempts of this node leave above the retention on its disk.
func (h *host) putBack(ctx context.Context, old *snapshotFile, fingerprint string) error {
	if err := h.forget(); err != nil {
		return err
	}
	if err := write(h.path(bringup.SnapshotFile), bytes.NewReader(old.body), 0o600); err != nil {
		return err
	}
	if err := h.record(ctx, fingerprint); err != nil {
		return err
	}
	_ = h.prune(ctx)
	return nil
}

type snapshot struct {
	Spec struct {
		Name     string `json:"snapshotName"`
		Location string `json:"location"`
	} `json:"spec"`
	Status struct {
		Size any `json:"size"`
	} `json:"status"`
}

// inBucket tells a whole object of the bucket from a local file and from a
// record of a failed upload, which has no location.
func (s snapshot) inBucket() bool {
	size := fmt.Sprint(s.Status.Size)
	return strings.HasPrefix(s.Spec.Location, "s3://") && s.Status.Size != nil && size != "0" && size != ""
}

// list lists the snapshots; k3s fails the call when the bucket refuses the pair.
func (h *host) list(ctx context.Context, more ...string) ([]snapshot, error) {
	out, err := h.snapshotCommand(ctx, append([]string{"ls", "-o", "json"}, more...)...)
	if err != nil {
		return nil, err
	}
	var l struct {
		Items []snapshot `json:"items"`
	}
	if err := json.Unmarshal(out.stdout, &l); err != nil {
		return nil, errors.New("k3s etcd-snapshot ls did not answer with a list")
	}
	return l.Items, nil
}

type output struct{ stdout, stderr []byte }

// snapshotCommand runs k3s etcd-snapshot. A failure may pass: another snapshot
// is being taken, or the storage does not answer.
func (h *host) snapshotCommand(ctx context.Context, args ...string) (output, error) {
	o, e, err := run(ctx, h.root, k3s, append([]string{"etcd-snapshot"}, args...)...)
	if err != nil {
		return output{}, ops.Transient(fmt.Errorf("k3s etcd-snapshot %s: %w: %s", args[0], err, tail(e)))
	}
	return output{o, e}, nil
}

func tail(b []byte) string {
	t := strings.TrimSpace(string(b))
	if len(t) > 600 {
		t = "..." + t[len(t)-600:]
	}
	return t
}

var saved = regexp.MustCompile(`Snapshot (\S+) saved\.`)

// save takes a snapshot under the scheduled name and sees that very snapshot in
// the bucket. k3s ends well also when the upload failed, and the server's own
// schedule may upload another one, with the old pair, at the same time.
func (h *host) save(ctx context.Context) (string, error) {
	out, err := h.snapshotCommand(ctx, "save", "--name", scheduled)
	if err != nil {
		return "", err
	}
	m := saved.FindSubmatch(append(append(out.stderr, '\n'), out.stdout...))
	if m == nil {
		return "", ops.Transient(errors.New("k3s etcd-snapshot save names no snapshot"))
	}
	name := string(m[1])
	err = until(ctx, arrivalWait, func() (bool, error) {
		l, err := h.list(ctx)
		if err != nil {
			return false, err
		}
		for _, s := range l {
			if s.Spec.Name == name && s.inBucket() {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return "", ops.Transient(fmt.Errorf("snapshot %s did not reach the bucket: %w", name, err))
	}
	return name, nil
}

// prune keeps the newest snapshots of this server, as many as the file says.
func (h *host) prune(ctx context.Context) error {
	_, err := h.snapshotCommand(ctx, "prune", "--name", scheduled+"-"+h.node+"-")
	return err
}

type state struct {
	Fingerprint string `json:"fingerprint"`
	K3s         string `json:"k3s"`
}

// process names the running k3s: the boot, the process and its start. It needs
// no clock, which may jump.
func (h *host) process(ctx context.Context) (string, error) {
	out, stderr, err := run(ctx, h.root, systemctl, "show", "k3s", "--property=MainPID", "--value")
	if err != nil {
		return "", ops.Transient(fmt.Errorf("systemctl show k3s: %w: %s", err, tail(stderr)))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return "", ops.Transient(errors.New("k3s does not run"))
	}
	stat, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat")) // #nosec G304 -- the process k3s
	if err != nil {
		return "", ops.Transient(err)
	}
	// The name in parentheses may hold blanks; the start is field 22.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 20 {
		return "", fmt.Errorf("%s/%d/stat has %d fields after the name", proc, pid, len(fields))
	}
	boot, err := os.ReadFile(filepath.Join(proc, "sys/kernel/random/boot_id")) // #nosec G304 -- a fixed path
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%d/%s", strings.TrimSpace(string(boot)), pid, fields[19]), nil
}

func (h *host) state() (state, error) {
	var s state
	b, err := os.ReadFile(h.path(stateFile)) // #nosec G304 -- a fixed path in the node's root
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if json.Unmarshal(b, &s) != nil {
		return state{}, nil // unreadable is unknown: nothing is claimed from it
	}
	return s, nil
}

// record notes, once the file holds the pair, which k3s runs. It is called
// after the rename: a k3s that starts between the two is taken for one that has
// not read the pair, never the other way round. A record for the same pair
// stays, or a k3s started since would be forgotten; forget has removed the
// record of every change before this one.
func (h *host) record(ctx context.Context, fingerprint string) error {
	s, err := h.state()
	if err != nil || s.Fingerprint == fingerprint {
		return err
	}
	p, err := h.process(ctx)
	if err != nil {
		return err
	}
	b, err := json.Marshal(state{Fingerprint: fingerprint, K3s: p})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(h.path(stateFile)), 0o700); err != nil {
		return err
	}
	return write(h.path(stateFile), bytes.NewReader(b), 0o600)
}

// forget takes the record away before the file changes. A record that outlived
// the change could name the pair of a later attempt while k3s was started with
// the file in between; without one nothing is said of what k3s has loaded. The
// folder is synced, so that the removal is on disk before the file's rename.
func (h *host) forget() error {
	if err := os.Remove(h.path(stateFile)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(h.path(stateFile)))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// loaded marks the Node with the pair k3s has read at its start, once another
// k3s runs than the one that ran when the file got its pair.
func (h *host) loaded(ctx context.Context, mark func(context.Context, string) error) (string, error) {
	s, err := h.state()
	if err != nil || s.Fingerprint == "" {
		return "", err
	}
	f, err := h.read()
	if err != nil {
		return "", err
	}
	if bringup.Fingerprint(f.pair) != s.Fingerprint {
		return "", nil // the file changed and nobody noted which k3s ran
	}
	p, err := h.process(ctx)
	if err != nil || p == s.K3s {
		return "", err
	}
	if err := mark(ctx, s.Fingerprint); err != nil {
		return "", err
	}
	return "k3s was started with the pair " + s.Fingerprint[:min(fingerprintLength, len(s.Fingerprint))], nil
}

// scrub takes both values of every pair out of the text of err.
func (h *host) scrub(err error, pairs ...map[string]string) error {
	t := err.Error()
	for _, p := range pairs {
		for _, v := range p {
			if v = strings.TrimSpace(v); v != "" {
				t = strings.ReplaceAll(t, v, "<key>")
			}
		}
	}
	if t == err.Error() {
		return err
	}
	if errors.Is(err, ops.ErrTransient) {
		return ops.Transient(errors.New(t))
	}
	return errors.New(t)
}

// write puts body at to with mode through a hidden temporary file in the same
// directory, renamed over to once its bytes are on disk. k3s reads only names
// that end in .yaml or .yml, never the temporary one.
func write(to string, body io.Reader, mode fs.FileMode) error {
	dir, base := filepath.Split(to)
	tmp, err := os.CreateTemp(dir, "."+base+".")
	if err != nil {
		return err
	}
	_, werr := io.Copy(tmp, body)
	if werr == nil {
		werr = tmp.Chmod(mode)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), to)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}
