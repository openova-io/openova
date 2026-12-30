// Command site-tunnel keeps the WireGuard link of a region's gateway node in
// the state the site tunnel's configuration asks for: the link, its address,
// its peers and the routes to the peers' node and pod ranges. It generates the
// node's private key once, keeps it in a file on the node and publishes only
// the public key and the tunnel's readiness, in a ConfigMap. On every other
// node it does nothing. It runs no shell: every call on the node goes through
// netlink, the WireGuard control interface or a file.
//
// Without a subcommand it is the agent, which reconciles at start, on events
// and, after a reconcile that failed, again until one succeeds. `site-tunnel
// probe` is one measurement of the tunnel, run by the kubelet as the pod's
// readiness probe; its exit codes are in ProbeOnce.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		os.Exit(probe(os.Args[2:]))
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(os.Args[1:], log); err != nil {
		log.Error("site-tunnel stopped", "error", err.Error())
		os.Exit(1)
	}
}

// newAgent reads the flags the agent and the probe share and builds the agent
// on the real node and cluster.
func newAgent(name string, args []string, log *slog.Logger) (*Agent, error) {
	fl := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := fl.String("config", "/etc/site-tunnel/config.yaml", "the tunnel configuration file")
	keyPath := fl.String("key-file", "/var/lib/site-tunnel/private.key", "the private key file on the node")
	nodeIP := fl.String("node-ip", os.Getenv("NODE_IP"), "the address of this node (default: the NODE_IP variable)")
	linkName := fl.String("link", "wg-site", "the name of the tunnel link")
	statusNamespace := fl.String("status-namespace", "kube-system", "the namespace of the status ConfigMap")
	statusName := fl.String("status-name", "site-tunnel-status", "the name of the status ConfigMap")
	probeTimeout := fl.Duration("probe-timeout", 5*time.Second, "how long a dial to a peer may take")
	probePort := fl.Int("probe-port", 6443, "the TCP port dialled on each peer's gateway address through the tunnel")
	if err := fl.Parse(args); err != nil {
		return nil, err
	}
	if !validPort(*probePort) {
		return nil, fmt.Errorf("the probe port %d (flag -probe-port) is not a port", *probePort)
	}
	ip, err := netip.ParseAddr(*nodeIP)
	if err != nil {
		return nil, fmt.Errorf("the node address %q (flag -node-ip or the NODE_IP variable): %w", *nodeIP, err)
	}
	if *probeTimeout <= 0 {
		return nil, errors.New("the probe timeout must be above zero")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("the cluster configuration: %w", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("the cluster client: %w", err)
	}
	return &Agent{
		Host:       netHost{},
		Status:     configMapStatus{Client: client, Namespace: *statusNamespace, Name: *statusName},
		Probe:      dialProbe(*probeTimeout),
		Log:        log,
		Now:        time.Now,
		LinkName:   *linkName,
		ConfigPath: *configPath,
		KeyPath:    *keyPath,
		NodeIP:     ip,
		ProbePort:  *probePort,
	}, nil
}

func run(args []string, log *slog.Logger) error {
	agent, err := newAgent("site-tunnel", args, log)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("site-tunnel started", "node", agent.NodeIP.String(), "link", agent.LinkName, "config", agent.ConfigPath)
	if err := agent.Run(ctx); err != nil {
		return err
	}
	log.Info("site-tunnel stopped; the link stays as it is")
	return nil
}

// probe is `site-tunnel probe`: one measurement, the exit code of ProbeOnce.
// The reason of a tunnel that does not answer goes to stdout and an error to
// stderr; the kubelet shows both in the probe's event.
func probe(args []string) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	agent, err := newAgent("site-tunnel probe", args, log)
	if err != nil {
		fmt.Fprintln(os.Stderr, "site-tunnel probe:", err)
		return probeFailed
	}
	code, reason, err := agent.ProbeOnce(context.Background())
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "site-tunnel probe:", err)
	case reason != "":
		_, _ = fmt.Fprintln(os.Stdout, reason)
	}
	return code
}
