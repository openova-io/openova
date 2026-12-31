// Package nodepackages installs the security updates of the operating system on
// one standing node. It is the program of the Plan node-packages of
// bp-system-upgrade-controller (ADR-0046): a node never changes its own
// packages, so the Plan is the one writer of them after the first boot.
//
// The controller takes one node at a time and runs two containers of this
// program around its own drain:
//
//   - `node-packages --check` BEFORE the drain. It lets the drain begin only
//     inside the window of the Plan and only when every other node is Ready and
//     not cordoned: a cordoned node is one that something else is about to
//     drain or restart. Until then nothing is drained and nothing is changed.
//   - `node-packages --host /host` AFTER the drain, as root in the node's file
//     system. It installs the security packages, restarts the node when the
//     system asks for one, and ends only when the node is Ready, as the machine
//     that runs now, with its network agent Ready.
//
// The window holds for every node, not only for the first one of a roll. A node
// that was begun inside it (it is cordoned) may be finished for `--finish` after
// its end, which is the time one Job has; a restart begins only while there is
// time left for it to end. Outside that a Pod waits until its Job ends, and the
// next Job, which has its whole time, looks again.
//
// The controller gives the node back to the scheduler when the Job is Complete.
// A Job that fails leaves the node cordoned and takes no other node: a node that
// does not come back stops the roll.
//
// A restart ends this Pod. The Job makes a new one on the same node and every
// step runs again; each one finds its work done. The marker of a needed restart
// lies on a memory file system, so the second pass does not restart again.
package nodepackages

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	usage = "usage: node-packages --check | --host <directory>, both with " +
		"--days <day,...> --from <HH:MM> --to <HH:MM> --zone <time zone> --finish <duration>"

	// marker is the file by which the operating system asks for a restart.
	marker = "run/reboot-required"

	// maxAnswer bounds one answer of the API server.
	maxAnswer = 64 << 20
)

// The replaceable parts, for the tests.
var (
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	bootIDFile     = "/proc/sys/kernel/random/boot_id"

	// pause lies between two looks at the cluster, and the node counts as back
	// after `steady` good looks in a row: an agent that has just started can be
	// Ready for one look and restart after it.
	pause  = 10 * time.Second
	steady = 4

	// peersLimit is the wait for the other nodes, backLimit the wait for this
	// one. Both lie well inside the deadline of the Job.
	peersLimit = 10 * time.Minute
	backLimit  = 15 * time.Minute

	run = inNode
	now = time.Now
)

// inNode runs a program of the node in the node's own root. An end of the Pod
// reaches the program as SIGTERM, which unattended-upgrade answers by finishing
// the package in hand; KILL follows only later.
func inNode(ctx context.Context, root string, output io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- the three fixed commands of this package
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
	cmd.Dir = "/"
	cmd.Env = []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C",
		"DEBIAN_FRONTEND=noninteractive",
		// The node is drained: a service that uses a replaced library restarts now.
		"NEEDRESTART_MODE=a",
		// systemctl would ignore every order given from a changed root.
		"SYSTEMD_IGNORE_CHROOT=1",
	}
	cmd.Stdout, cmd.Stderr = output, output
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 25 * time.Second
	return cmd.Run()
}

type config struct {
	check  bool
	host   string
	window window
	finish time.Duration // how long after the window a begun node may be finished
}

func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	var days, from, to, zone string
	set := flag.NewFlagSet("node-packages", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.BoolVar(&c.check, "check", false, "wait until this node may be drained and change nothing")
	set.StringVar(&c.host, "host", "", "the directory under which the node's root file system is mounted")
	set.StringVar(&days, "days", "", "the days of the window")
	set.StringVar(&from, "from", "", "the start of the window")
	set.StringVar(&to, "to", "", "the end of the window")
	set.StringVar(&zone, "zone", "", "the time zone of the window")
	set.DurationVar(&c.finish, "finish", 0, "how long after the window a node that was begun in it may be finished")
	if err := set.Parse(args); err != nil || set.NArg() != 0 || c.check == (c.host != "") ||
		(c.host != "" && !filepath.IsAbs(c.host)) || c.finish <= 0 {
		return c, errors.New(usage)
	}
	var err error
	if c.window, err = newWindow(days, from, to, zone); err != nil {
		return c, fmt.Errorf("the window: %w; %s", err, usage)
	}
	return c, nil
}

// Main runs one of the two steps and returns the lines of evidence.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	node := os.Getenv("SYSTEM_UPGRADE_NODE_NAME")
	if node == "" {
		return nil, errors.New("SYSTEM_UPGRADE_NODE_NAME is empty: node-packages runs in a Job of a Plan")
	}
	api, err := inCluster()
	if err != nil {
		return nil, err
	}
	// Whether this node was begun is not known yet; after the longer time
	// nothing goes on in either case.
	if !c.window.open(now(), c.finish) {
		return nil, hold(ctx, stderr)
	}
	begun, err := api.peersReady(ctx, node)
	if err != nil {
		return nil, err
	}
	// The wait for the others can outlast the window. After the drain the node
	// is begun, whatever a person has done to its cordon since.
	late := time.Duration(0)
	if begun || !c.check {
		late = c.finish
	}
	if !c.window.open(now(), late) {
		return nil, hold(ctx, stderr)
	}
	if c.check {
		return []string{"the window is open for " + node + ", every other node is Ready and none is cordoned"}, nil
	}
	if err := install(ctx, c.host, stderr); err != nil {
		return nil, err
	}
	switch _, err := os.Stat(filepath.Join(c.host, marker)); {
	case err == nil:
		return nil, restart(ctx, api, c, node, stderr)
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read the restart marker: %w", err)
	}
	if err := api.back(ctx, node); err != nil {
		return nil, err
	}
	return []string{
		"the security packages of " + node + " are installed and no restart is due",
		node + " is Ready and so is its network agent",
	}, nil
}

// hold keeps this Pod until its Job ends and so keeps the node as it is. It does
// not go on when the window opens: what is left of this Job's time may be too
// short for a node, and a Job that ends in the middle leaves the node cordoned.
func hold(ctx context.Context, output io.Writer) error {
	const closed = "the window of the Plan is closed: a later Job goes on inside it"
	_, _ = fmt.Fprintln(output, closed)
	<-ctx.Done()
	return ops.Transient(errors.New(closed))
}

// install brings the package lists up to date and installs the security
// packages. Which origins count as security is the node's own configuration
// (written at its first boot and held by bp-kured); a list that cannot be read
// is a failure, never "nothing to install".
func install(ctx context.Context, host string, output io.Writer) error {
	if err := run(ctx, host, output, "/usr/bin/apt-get", "update",
		"-o", "APT::Update::Error-Mode=any", "-o", "DPkg::Lock::Timeout=300"); err != nil {
		return ops.Transient(fmt.Errorf("read the package lists: %w", err))
	}
	if err := run(ctx, host, output, "/usr/bin/unattended-upgrade", "-v"); err != nil {
		return ops.Transient(fmt.Errorf("install the security packages: %w", err))
	}
	return nil
}

// restart restarts the node and never reports success: the Pod that runs after
// the restart does. The other nodes and the window are looked at once more,
// because the packages took minutes, and a restart that would not end in the
// node's time does not begin.
func restart(ctx context.Context, api *apiServer, c config, node string, output io.Writer) error {
	if _, err := api.peersReady(ctx, node); err != nil {
		return err
	}
	if !c.window.open(now(), c.finish-backLimit) {
		return hold(ctx, output)
	}
	if err := run(ctx, c.host, output, "/usr/bin/systemctl", "reboot"); err != nil {
		return ops.Transient(fmt.Errorf("restart the node: %w", err))
	}
	select {
	case <-ctx.Done():
	case <-time.After(backLimit):
	}
	return ops.Transient(errors.New(node + " restarts: the next Pod of this Job goes on"))
}

type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("node-packages runs in a Pod: no Kubernetes service address or service account")
	}
	return &apiServer{
		base:  "https://" + net.JoinHostPort(host, port),
		token: strings.TrimSpace(string(token)),
		client: &http.Client{
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
			Timeout:   30 * time.Second,
		},
	}, nil
}

// object holds what this program reads of a node and of a Pod.
type object struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Unschedulable bool `json:"unschedulable"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		NodeInfo struct {
			BootID string `json:"bootID"`
		} `json:"nodeInfo"`
	} `json:"status"`
}

func (o object) ready() bool {
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

func (a *apiServer) list(ctx context.Context, path string) ([]object, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	var answer struct {
		Items []object `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return answer.Items, nil
}

// peersReady waits until every node but this one is Ready and not cordoned, so
// that this roll never adds a second node to one that is away or about to be:
// an upgrade of k3s and kured cordon a node while it is still Ready. It tells
// whether this node is cordoned itself.
func (a *apiServer) peersReady(ctx context.Context, node string) (cordoned bool, err error) {
	err = until(ctx, peersLimit, 1, func(ctx context.Context) error {
		nodes, err := a.list(ctx, "/api/v1/nodes")
		if err != nil {
			return err
		}
		var self bool
		var away []string
		for _, n := range nodes {
			switch {
			case n.Metadata.Name == node:
				self, cordoned = true, n.Spec.Unschedulable
			case !n.ready():
				away = append(away, n.Metadata.Name+" (not Ready)")
			case n.Spec.Unschedulable:
				away = append(away, n.Metadata.Name+" (cordoned)")
			}
		}
		if !self {
			return fmt.Errorf("the API server lists no node %s", node)
		}
		if len(away) > 0 {
			return fmt.Errorf("away: %s", strings.Join(away, ", "))
		}
		return nil
	})
	if err != nil {
		return false, ops.Transient(fmt.Errorf("the other nodes: %w", err))
	}
	return cordoned, nil
}

// back waits until this node is Ready as the machine that runs now (the boot
// identity tells it from the state its agent wrote before a restart) and its
// network agent is Ready.
func (a *apiServer) back(ctx context.Context, node string) error {
	raw, err := os.ReadFile(bootIDFile)
	if err != nil {
		return fmt.Errorf("read the boot identity: %w", err)
	}
	boot := strings.TrimSpace(string(raw))
	agents := "/api/v1/namespaces/kube-system/pods?" + url.Values{
		"labelSelector": {"k8s-app=cilium"},
		"fieldSelector": {"spec.nodeName=" + node},
	}.Encode()
	err = until(ctx, backLimit, steady, func(ctx context.Context) error {
		nodes, err := a.list(ctx, "/api/v1/nodes?"+url.Values{"fieldSelector": {"metadata.name=" + node}}.Encode())
		if err != nil {
			return err
		}
		if len(nodes) != 1 || !nodes[0].ready() || nodes[0].Status.NodeInfo.BootID != boot {
			return errors.New("the node is not Ready since its last start")
		}
		pods, err := a.list(ctx, agents)
		if err != nil {
			return err
		}
		if len(pods) == 0 {
			return errors.New("no network agent on the node")
		}
		for _, p := range pods {
			if !p.ready() {
				return fmt.Errorf("the network agent %s is not Ready", p.Metadata.Name)
			}
		}
		return nil
	})
	if err != nil {
		return ops.Transient(fmt.Errorf("%s did not come back: %w", node, err))
	}
	return nil
}

// until looks every `pause` until f holds `times` times in a row, at most for
// limit. The last reason is in the error.
func until(ctx context.Context, limit time.Duration, times int, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var reason error
	for good := 0; ; {
		err := f(ctx)
		if err == nil {
			if good++; good >= times {
				return nil
			}
		} else {
			good = 0
			if ctx.Err() == nil || reason == nil {
				reason = err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), reason)
		case <-time.After(pause):
		}
	}
}
