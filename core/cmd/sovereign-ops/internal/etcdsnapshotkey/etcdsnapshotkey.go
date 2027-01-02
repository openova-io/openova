// Package etcdsnapshotkey is the subcommand etcd-snapshot-key (ADR-0060,
// decision 3): it puts the key pair in use into the k3s file with which a
// control-plane node uploads its etcd snapshots. ADR-0036 B3 holds: the pair
// stays in that file, readable by root alone, and is never a Secret object. No
// step starts, stops or restarts k3s.
//
// The Plan etcd-snapshot-key of system-upgrade-controller runs it on one
// control-plane node after the other. It is a saga of one node: the mark on the
// Node is the intent, the old file is the compensation.
//
//  1. the node's API server and its etcd are healthy, or nothing is changed;
//  2. the pair is read from the region's secrets store, with a token the Job
//     requests for its own service account and over TLS alone, and must be the pair that the
//     Plan's version names;
//  3. the new file is written beside the old one, read back and compared, and
//     the bucket is listed with it: a key the storage refuses changes nothing;
//  4. the Node is marked `changing`, then the file is put in place by one
//     rename;
//  5. a snapshot is taken with it, seen in the bucket by its own name, and the
//     health is proven again; only then the mark is the pair's fingerprint.
//
// When 5 fails the same process puts the old file back and leaves the mark.
// A process that dies in between leaves the mark too, and the Job's next Pod
// goes on.
//
// `k3s etcd-snapshot` reads the files at every call and sends the pair with its
// request, so a changed file is in use at the next call. The schedule of the
// running server keeps the pair it read at its start; the timer (timer.go)
// covers the uploads until k3s starts again.
//
// The same timer cleans up after servers that are gone (cleanup.go).
package etcdsnapshotkey

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	usage = "usage: sovereign-ops etcd-snapshot-key --host <mounted root of the node> --node <name> --store <https address of OpenBao> --namespace <namespace> --account <ServiceAccount and store role>\n" +
		"       sovereign-ops etcd-snapshot-key --timer --host / --node <name>"

	// Changing is the value of bringup.SnapshotMark while the key of the node's
	// file is not known. Once a replacement has begun, a Node with this value or
	// without the mark never counts as one that holds the first key.
	Changing = "changing"

	// LoadedMark is the annotation of a control-plane Node with the fingerprint
	// of the pair that the running k3s has read at its start. It is written only
	// once k3s was started after the file changed.
	LoadedMark = "catalyst.openova.io/etcd-snapshot-key-loaded"

	// ReaderPath is the entry of handoverReaders of bp-openbao that holds the
	// pair, under the names bringup.StorageAccessKey and StorageSecretKey.
	ReaderPath = "kube-system/etcd-snapshot-key"

	// The version of the pair, which the inventory controller serves as the
	// channel of the Plan: the key VersionKey of this ConfigMap in every region.
	VersionNamespace, VersionName, VersionKey = "catalyst-infra", "etcd-snapshot-key", "version"

	// caVariable holds the authority of the store's listener, versionVariable
	// the version the upgrade controller started the Job for.
	caVariable, versionVariable = "OPENBAO_CA", "SYSTEM_UPGRADE_PLAN_LATEST_VERSION"

	// fingerprintLength is how much of the fingerprint a version carries.
	fingerprintLength = 16
)

// Replaced by the tests.
var (
	pause = 5 * time.Second
	// A run ends by itself, long before the deadline of its Job, so that a slow
	// upload ends with the old file in place.
	runLimit     = 12 * time.Minute
	healthWait   = time.Minute
	arrivalWait  = 2 * time.Minute
	putBackLimit = 20 * time.Second
	now          = time.Now
)

var (
	requestID = regexp.MustCompile(`^[0-9a-z]{8}`)
	nodeName  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	version   = regexp.MustCompile(`^([0-9a-f]{16})-[0-9a-z]{8}-(to|back)$`)
)

// Version is the version of pair for one request: the start of its fingerprint,
// the start of the request id and the direction. The upgrade controller passes
// over a node whose last Job had the same version, so a way back to a pair that
// was in use before must be a version of its own. The pair must be in the store
// of a region before its version is in the ConfigMap of that region.
func Version(pair map[string]string, request string, back bool) (string, error) {
	id := requestID.FindString(request)
	if id == "" {
		return "", fmt.Errorf("the request id %q does not start with 8 lower-case letters or digits", request)
	}
	direction := "to"
	if back {
		direction = "back"
	}
	return bringup.Fingerprint(pair)[:fingerprintLength] + "-" + id + "-" + direction, nil
}

type options struct {
	host, node, store, namespace, account string
	timer                                 bool
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	set := flag.NewFlagSet("etcd-snapshot-key", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&o.host, "host", "", "mounted root of the node")
	set.StringVar(&o.node, "node", "", "name of the Node")
	set.StringVar(&o.store, "store", "", "address of OpenBao")
	set.StringVar(&o.namespace, "namespace", "", "namespace of the ServiceAccount")
	set.StringVar(&o.account, "account", "", "ServiceAccount of the Job, and role of the store")
	set.BoolVar(&o.timer, "timer", false, "run as the node's own timer")
	if err := set.Parse(args); err != nil {
		return o, errors.New(usage)
	}
	if set.NArg() != 0 || !filepath.IsAbs(o.host) || !nodeName.MatchString(o.node) {
		return o, errors.New(usage)
	}
	if o.timer {
		if o.store != "" || o.namespace != "" || o.account != "" {
			return o, errors.New(usage)
		}
		return o, nil
	}
	u, err := url.Parse(o.store)
	if err != nil || u.Scheme != "https" || u.Host == "" || o.namespace == "" || o.account == "" {
		return o, errors.New(usage)
	}
	return o, nil
}

// Main runs the subcommand.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	o, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, runLimit)
	defer cancel()
	h := &host{root: o.host, node: o.node}
	if o.timer {
		if f, err := h.read(); err == nil && f.rest["etcd-s3"] == false {
			return []string{"k3s keeps the snapshots of this server on its own disk: nothing to upload and nothing to remove"}, nil
		}
		// The two parts are independent: a clean-up that finds a reason to keep
		// everything never holds an upload back, and it has its own look at
		// whether the uploads arrive.
		evidence, err := h.upload(ctx)
		cleaned, cerr := h.cleanup(ctx)
		return append(evidence, cleaned...), errors.Join(err, cerr)
	}
	k, err := inCluster()
	if err != nil {
		return nil, err
	}
	s, err := storeClient(o.store, os.Getenv(caVariable))
	if err != nil {
		return nil, err
	}
	return converge(ctx, k, s, h, o, os.Getenv(versionVariable))
}

// converge brings one node to the pair of the store.
func converge(ctx context.Context, k *kube, s *store, h *host, o options, planVersion string) (evidence []string, err error) {
	if err := k.healthy(ctx); err != nil {
		return nil, fmt.Errorf("nothing is changed on this node: %w", err)
	}
	named := version.FindStringSubmatch(planVersion)
	if named == nil {
		return nil, fmt.Errorf("%s is %q, not a version of the pair", versionVariable, planVersion)
	}
	jwt, err := k.token(ctx, o.namespace, o.account)
	if err != nil {
		return nil, err
	}
	pair, err := s.pair(ctx, o.account, jwt, cloudvalues.ReaderPath(ReaderPath))
	if err != nil {
		return nil, err
	}
	want := bringup.Fingerprint(pair)
	if want[:fingerprintLength] != named[1] {
		return nil, ops.Transient(fmt.Errorf("the store holds the pair %s and the Plan runs for %s: one of the two is not written yet", want[:fingerprintLength], named[1]))
	}

	old, err := h.read()
	if err != nil {
		return nil, err
	}
	marks, err := k.annotations(ctx, o.node)
	if err != nil {
		return nil, err
	}
	// The timer first: it covers the schedule from the moment the file changes,
	// and with the old file it stays silent.
	if err := h.installTimer(ctx); err != nil {
		return nil, fmt.Errorf("nothing is changed on this node: %w", err)
	}
	// What k3s has loaded is read before the file changes: a k3s that was
	// started since the last change runs with the pair that is replaced now.
	if ev, err := h.loaded(ctx, func(ctx context.Context, fingerprint string) error {
		return k.annotate(ctx, o.node, LoadedMark, fingerprint)
	}); err != nil {
		return nil, fmt.Errorf("nothing is changed on this node: %w", err)
	} else if ev != "" {
		evidence = append(evidence, ev)
	}
	held := bringup.Fingerprint(old.pair)
	if held == want && marks[bringup.SnapshotMark] == want {
		return append(evidence, "the node holds the pair "+want[:fingerprintLength]+" and is marked with it"), h.record(ctx, want)
	}

	next := ""
	if held != want {
		if next, err = h.prepare(old, pair); err != nil {
			return evidence, fmt.Errorf("nothing is changed on this node: %w", err)
		}
		defer func() { _ = os.Remove(h.path(next)) }()
		if _, err := h.list(ctx, "--config", next); err != nil {
			return evidence, fmt.Errorf("nothing is changed on this node: the bucket cannot be listed with the new pair: %w", h.scrub(err, old.pair, pair))
		}
	}
	// Before the rename, so that a process that dies after it never leaves a
	// mark that names the pair the file no longer holds.
	if err := k.annotate(ctx, o.node, bringup.SnapshotMark, Changing); err != nil {
		return evidence, fmt.Errorf("nothing is changed on this node: %w", err)
	}
	if next != "" {
		if err := h.forget(); err != nil {
			return evidence, fmt.Errorf("nothing is changed on this node: %w", err)
		}
		if err := os.Rename(h.path(next), h.path(bringup.SnapshotFile)); err != nil {
			return evidence, fmt.Errorf("nothing is changed on this node: %w", err)
		}
	}
	name, err := h.prove(ctx, k, want)
	if err == nil {
		err = k.annotate(ctx, o.node, bringup.SnapshotMark, want)
	}
	if err == nil {
		return append(evidence, "snapshot "+name+" reached the bucket with the pair "+want[:fingerprintLength]+", and the node is marked with it"), nil
	}
	err = h.scrub(err, old.pair, pair)
	if next == "" {
		return evidence, fmt.Errorf("the pair in %s is not proven and the mark stays %s: %w", bringup.SnapshotFile, Changing, err)
	}
	// The way back runs also when the Job is being ended.
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), putBackLimit)
	defer cancel()
	if perr := h.putBack(back, old, held); perr != nil {
		return evidence, errors.Join(err, fmt.Errorf("the old %s is not put back, the mark stays %s: %w", bringup.SnapshotFile, Changing, perr))
	}
	return evidence, fmt.Errorf("the old %s is back and the mark stays %s: %w", bringup.SnapshotFile, Changing, err)
}

// prove takes one snapshot with the file in place and sees it in the bucket,
// then proves the health of the node again.
func (h *host) prove(ctx context.Context, k *kube, fingerprint string) (string, error) {
	if err := h.record(ctx, fingerprint); err != nil {
		return "", err
	}
	name, err := h.save(ctx)
	if err != nil {
		return "", err
	}
	if err := k.healthy(ctx); err != nil {
		return "", err
	}
	return name, nil
}

// until calls f every pause until it is true, for at most limit. The last error
// of f is reported at the end.
func until(ctx context.Context, limit time.Duration, f func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		ok, err := f()
		if ok && err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(pause):
		}
	}
}
