package etcdsnapshotkey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	// cron is the schedule of ADR-0036 B1, which first boot writes, and the
	// default of k3s. calendar is 30 minutes after each of its times, in the
	// time zone of the node as k3s reads it.
	cron     = "0 */12 * * *"
	calendar = "*-*-* 00,12:30:00"

	// fresh is how young the scheduled snapshot must be for the timer to stay
	// silent.
	fresh = time.Hour

	timerUnit   = "/etc/systemd/system/etcd-snapshot-key.timer"
	serviceUnit = "/etc/systemd/system/etcd-snapshot-key.service"
	program     = "/usr/local/lib/sovereign-ops/sovereign-ops"

	timerText = "[Unit]\n" +
		"Description=Look for the scheduled etcd snapshot of this server in the bucket\n" +
		"\n[Timer]\n" +
		"OnCalendar=" + calendar + "\n" +
		"AccuracySec=1min\n" +
		"\n[Install]\n" +
		"WantedBy=timers.target\n"

	// PrivateDevices keeps the termination log, which a Pod has and a node has
	// not, out of the node's /dev.
	serviceText = "[Unit]\n" +
		"Description=Upload the scheduled etcd snapshot of this server when the upload of k3s has failed\n" +
		"\n[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=%s etcd-snapshot-key --timer --host / --node %s\n" +
		"TimeoutStartSec=15min\n" +
		"PrivateDevices=yes\n"
)

// executable is replaced by the tests.
var executable = os.Executable

// Units are the two units of the timer, by path, for the server node with this
// program at program. First boot places them where the machine image carries
// the program.
func Units(program, node string) map[string]string {
	return map[string]string{timerUnit: timerText, serviceUnit: fmt.Sprintf(serviceText, program, node)}
}

// TimerUnit and ServiceUnit are the names systemd knows the two units by.
var TimerUnit, ServiceUnit = filepath.Base(timerUnit), filepath.Base(serviceUnit)

// Placed is every file that first boot or the Job lays on a node for the timer.
// The removal of a given machine takes them away.
var Placed = []string{timerUnit, serviceUnit, program}

// installTimer places this program and the two units on the node and starts the
// timer. A second run changes nothing. It never names k3s to systemd.
func (h *host) installTimer(ctx context.Context) error {
	self, err := executable()
	if err != nil {
		return err
	}
	placed, err := h.place(self)
	if err != nil {
		return err
	}
	for to, text := range Units(program, h.node) {
		if have, err := os.ReadFile(h.path(to)); err == nil && string(have) == text { // #nosec G304 -- a fixed path in the node's root
			continue
		}
		if err := write(h.path(to), bytes.NewReader([]byte(text)), 0o644); err != nil {
			return err
		}
		placed = true
	}
	calls := [][]string{{"enable", "--now", filepath.Base(timerUnit)}}
	if placed {
		calls = [][]string{{"daemon-reload"}, {"enable", filepath.Base(timerUnit)}, {"restart", filepath.Base(timerUnit)}}
	}
	for _, args := range calls {
		if _, stderr, err := run(ctx, h.root, systemctl, args...); err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", args[0], err, tail(stderr))
		}
	}
	return nil
}

// place copies this program onto the node when another one or none is there.
func (h *host) place(self string) (bool, error) {
	want, err := sum(self)
	if err != nil {
		return false, err
	}
	if have, err := sum(h.path(program)); err == nil && have == want {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(h.path(program)), 0o750); err != nil {
		return false, err
	}
	f, err := os.Open(self) // #nosec G304 -- this program
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	return true, write(h.path(program), f, 0o755)
}

func sum(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- this program, or its copy on the node
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	s := sha256.New()
	_, err = io.Copy(s, f)
	return string(s.Sum(nil)), err
}

// upload is the run of the timer. It says which pair k3s has loaded, looks for
// the scheduled snapshot of this server in the bucket, and takes one only when
// none is young enough: there is one upload for each scheduled time.
func (h *host) upload(ctx context.Context) ([]string, error) {
	f, err := h.read()
	if err != nil {
		return nil, err
	}
	var evidence []string
	ev, markErr := h.loaded(ctx, h.annotate)
	if markErr != nil {
		markErr = fmt.Errorf("the pair k3s has loaded is not said on the node: %w", h.scrub(markErr, f.pair))
	} else if ev != "" {
		evidence = append(evidence, ev)
	}
	l, err := h.list(ctx)
	if err != nil {
		return evidence, errors.Join(markErr, h.scrub(err, f.pair))
	}
	if name := h.newest(l); name != "" {
		return append(evidence, "snapshot "+name+" is in the bucket: nothing to do"), markErr
	}
	name, err := h.save(ctx)
	if err == nil {
		evidence = append(evidence, "k3s uploaded no scheduled snapshot; "+name+" reached the bucket")
		err = h.prune(ctx)
	}
	if err != nil {
		err = h.scrub(err, f.pair)
	}
	return evidence, errors.Join(markErr, err)
}

// newest is a snapshot of this server's schedule in the bucket that is younger
// than fresh, or "". k3s writes the time into the name. The name of another
// server may start with the name of this one.
func (h *host) newest(l []snapshot) string {
	own := regexp.MustCompile(`^` + regexp.QuoteMeta(scheduled+"-"+h.node) + `-([0-9]+)(\.zip)?$`)
	for _, s := range l {
		m := own.FindStringSubmatch(s.Spec.Name)
		if m == nil || !s.inBucket() {
			continue
		}
		if t, err := strconv.ParseInt(m[1], 10, 64); err == nil && now().Sub(time.Unix(t, 0)) < fresh {
			return s.Spec.Name
		}
	}
	return ""
}

// annotate writes LoadedMark.
func (h *host) annotate(ctx context.Context, fingerprint string) error {
	_, err := h.kubectl(ctx, "annotate", "node", h.node, "--overwrite", LoadedMark+"="+fingerprint)
	return err
}

// kubectl is the node's own kubectl: the timer has no ServiceAccount.
func (h *host) kubectl(ctx context.Context, args ...string) ([]byte, error) {
	out, stderr, err := run(ctx, h.root, k3s, append([]string{"kubectl"}, args...)...)
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("k3s kubectl %s %s: %w: %s", args[0], args[1], err, tail(stderr)))
	}
	return out, nil
}
