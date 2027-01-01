// Command agent-model-trial measures open models as the model of the agent
// workspace (AIP-620). It is in the workspace's image, and the chart
// products/agenity runs it as a Job when modelTrial.enabled is true, as two
// containers of one Pod:
//
//	relay  holds the trial's key, the only container that does. It listens on the
//	       Pod's own loopback address, sends chat completions to the model gateway
//	       and nowhere else, and adds up the tokens and the cost of each run.
//	run    holds no key. It first proves that the trial is closed: a made-up key is
//	       refused by the gateway, the trial's key is accepted, and no other
//	       address answers. Then it gives every task to the workspace's coding
//	       agent with every model, judges the result with checks the agent does
//	       not see, prints the table, and at last waits until the key is withdrawn
//	       and proves that a call with it is refused.
//
// The report goes to standard output: a Markdown table and one JSON line. The
// command ends with 0 only when every run was measured and every proof was given.
//
// A task is one file tasks/NNN-<slug>.json, described at type task.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(command(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// repeated is a flag that may be given more than once.
type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, " ") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

func command(ctx context.Context, args []string, out, errs io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(errs, "usage: agent-model-trial relay|run [flags]")
		return 2
	}
	flags := flag.NewFlagSet("agent-model-trial "+args[0], flag.ContinueOnError)
	flags.SetOutput(errs)
	gateway := flags.String("gateway", "", "address of the model gateway with /v1")
	var err error
	switch args[0] {
	case "relay":
		keyFile := flags.String("key-file", "", "file that holds the trial's key")
		listen := flags.String("listen", "127.0.0.1:8085", "loopback address to listen on")
		if flags.Parse(args[1:]) != nil {
			return 2
		}
		err = serveRelay(ctx, *listen, newRelay(*gateway, *keyFile))
	case "run":
		t := trial{out: out, log: errs, now: time.Now}
		var models, closed repeated
		flags.Var(&models, "model", "a model of the gateway, as <name> or <name>=<version>; once for each model")
		flags.Var(&closed, "closed", "an address <host>:<port> that must not answer; once for each address")
		flags.StringVar(&t.relay, "relay", "http://127.0.0.1:8085", "address of the relay")
		flags.StringVar(&t.agent, "agent", "opencode", "program of the coding agent")
		flags.StringVar(&t.dir, "dir", os.TempDir(), "folder for the runs")
		flags.IntVar(&t.repeats, "repeats", 3, "runs of each task with each model")
		flags.DurationVar(&t.taskTimeout, "task-timeout", 10*time.Minute, "longest time of one run")
		flags.DurationVar(&t.withdrawalWait, "withdrawal-wait", 30*time.Minute, "how long to wait for the key to be withdrawn")
		if flags.Parse(args[1:]) != nil {
			return 2
		}
		t.gateway, t.closed = *gateway, closed
		if t.models, err = parseModels(models); err == nil {
			err = t.run(ctx)
		}
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		_, _ = fmt.Fprintln(errs, "agent-model-trial:", err)
		return 1
	}
	return 0
}

// directClient calls the address it is given and nothing between: no proxy of the
// environment and no redirect to another address.
func directClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
