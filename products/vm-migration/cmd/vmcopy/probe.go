package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// portFlag is a repeatable --port flag. Its values are read when the probe
// starts, so a port that cannot be used ends the probe BadArguments.
type portFlag []string

func (f *portFlag) String() string { return strings.Join(*f, ",") }

func (f *portFlag) Set(s string) error {
	*f = append(*f, s)
	return nil
}

// probeOptions are the flags of a probe. With --vm or --provider-url the probe
// is tied to the source machine: an answer counts only when the provider reads
// the machine powered on with the address on one of its cards.
type probeOptions struct {
	source  sourceOptions
	machine machineOptions
	address string
	ports   portFlag
	wait    time.Duration
}

func (o probeOptions) tied() bool {
	return o.machine.vm != "" || o.source.providerURL != ""
}

// check reads the address and the ports, and the source and the machine when
// the probe is tied to them.
func (o probeOptions) check() ([]int, error) {
	ports, err := probe.Check(o.address, o.ports)
	switch {
	case err != nil:
		return nil, err
	case o.wait <= 0:
		return nil, fmt.Errorf("--wait %s is not above zero", o.wait)
	case !o.tied():
		return ports, nil
	case net.ParseIP(o.address) == nil:
		return nil, fmt.Errorf("--address %q: a probe tied to the source needs an IP address to find on its cards", o.address)
	}
	if err := o.source.check(); err != nil {
		return nil, err
	}
	return ports, o.machine.check()
}

func (a *app) probeFlags(fs *flag.FlagSet) func() (command, error) {
	o := probeOptions{}
	declareSource(fs, &o.source)
	declareMachine(fs, &o.machine)
	fs.StringVar(&o.address, "address", "", "the IP address or host name probed (required)")
	fs.Var(&o.ports, "port", "a TCP port probed on --address (repeatable, at least one)")
	fs.DurationVar(&o.wait, "wait", probe.DefaultWait, "how long the probe keeps trying before no answer is its end")
	return func() (command, error) {
		return func(ctx context.Context, log io.Writer) result.Result {
			o.machine.logSent(log, "probe")
			return a.probe(ctx, log, o)
		}, nil
	}
}

// probe tries the ports of the address. Tied to the source, an answer counts
// only when the provider reads the source powered on and holding the address;
// no answer carries what the provider reads of the source's power.
func (a *app) probe(ctx context.Context, log io.Writer, o probeOptions) result.Result {
	ports, err := o.check()
	if err != nil {
		return probeResult(o, probe.Outcome{Reason: probe.BadArguments, Message: err.Error()}, nil)
	}
	newProber := a.prober
	if newProber == nil {
		newProber = probe.New
	}
	out := newProber(o.wait).Probe(ctx, o.address, ports)
	if !probe.Verdict(out.Reason) || !o.tied() {
		return probeResult(o, out, nil)
	}
	f, found, err := readSource(ctx, log, o)
	answered := out.Reason == probe.Answered
	unlike := func(format string, args ...any) result.Result {
		return probeResult(o, probe.Outcome{Reason: probe.NotTheSource, Port: out.Port, Message: out.Message + "; " + fmt.Sprintf(format, args...)}, nil)
	}
	switch {
	case err != nil && answered:
		return probeResult(o, probe.Outcome{Reason: probe.SourceUnread, Port: out.Port, Message: out.Message + "; the provider could not be read: " + err.Error()}, nil)
	case err != nil:
		say(log, "vmcopy probe: whether the source is powered on is not known: %v\n", err)
		return probeResult(o, out, nil)
	case !found && answered:
		return unlike("the provider does not hold the machine %s", o.machine.vm)
	case !found:
		say(log, "vmcopy probe: the provider does not hold the machine %s: whether it is powered on is not known\n", o.machine.vm)
		return probeResult(o, out, nil)
	case answered && !f.PoweredOn:
		return unlike("the provider reads the machine %s powered off", o.machine.vm)
	case answered && !holds(f, o.address):
		return unlike("no card of the machine %s holds %s", o.machine.vm, o.address)
	}
	on := f.PoweredOn
	return probeResult(o, out, &on)
}

// readSource reads the facts of the source machine from the provider; found
// is false when the provider does not hold it.
func readSource(ctx context.Context, log io.Writer, o probeOptions) (f source.Facts, found bool, err error) {
	c, fail := o.source.signIn(ctx)
	if fail != nil {
		return f, false, fmt.Errorf("%s: %s", fail.Reason, fail.Message)
	}
	defer signOut(ctx, log, c)
	facts, err := c.Describe(ctx, []string{o.machine.vm})
	if err != nil {
		return f, false, err
	}
	f, found = facts[o.machine.vm]
	return f, found, nil
}

// holds says a card of the machine has the address: the first IPv4 address
// the guest reports on the card, which is all the provider's facts keep.
func holds(f source.Facts, address string) bool {
	ip := net.ParseIP(address)
	for _, nic := range f.NICs {
		if ip.Equal(net.ParseIP(nic.IP)) {
			return true
		}
	}
	return false
}

// probeResult is the result of a probe's end: ok when the address answered,
// else the error of its reason. Its data names the port and, when read, the
// source's power.
func probeResult(o probeOptions, out probe.Outcome, poweredOn *bool) result.Result {
	res := result.Result{VM: o.machine.vm, OK: out.Reason == probe.Answered}
	res.Data, _ = json.Marshal(probe.Data{Port: out.Port, PoweredOn: poweredOn})
	if !res.OK {
		res.Error = result.Fail(out.Reason, out.Message)
	}
	return res
}
