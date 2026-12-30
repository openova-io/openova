// Package releaseowners says who holds back the release of an Organization that
// still names the origin's registry when the wait of the step
// egress-block-test for it has ended.
//
// The Application controller and the Organization controller write such a
// release, in the region it runs in; the objects they write it from live in
// the first region. An owner that fails before its release is rendered (a
// missing Blueprint, a value the schema refuses, a step that is held) leaves
// the release as it was, and says why in its Ready condition. The subcommand
// prints that condition for each release it is given. It judges nothing: an
// owner that is not known or cannot be read is said to be so.
package releaseowners

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// The labels of a release: render.LabelApp and controller.LabelAppUID of the
// Application controller, OrganizationLabel of the Organization controller,
// which the namespace of an Organization carries too.
const (
	appLabel    = "catalyst.openova.io/app"
	appUIDLabel = "catalyst.openova.io/app-uid"
	orgLabel    = "openova.io/organization"

	applications  = "applications.apps.openova.io"
	organizations = "organizations.orgs.openova.io"
	releases      = "helmreleases.helm.toolkit.fluxcd.io"
)

type object struct {
	Metadata struct {
		Namespace, Name, UID string
		Labels               map[string]string
	}
	Status struct {
		Conditions []struct{ Type, Status, Reason, Message string }
	}
}

// ready is the owner's own Ready condition, in one line.
func (o object) ready() string {
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			return strings.Join(strings.Fields(fmt.Sprintf("Ready=%s (%s): %s", c.Status, c.Reason, c.Message)), " ")
		}
	}
	return "it reports no Ready condition"
}

const usage = "usage: release-owners --region <name> --releases \"<namespace>/<name> ...\" [--secondary-kubeconfigs <dir>]"

// Main is the subcommand release-owners.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return run(ctx, args, stderr, proof.ExecKubectl)
}

func run(ctx context.Context, args []string, stderr io.Writer, kubectl proof.Kubectl) ([]string, error) {
	var region, names, dir string
	fs := flag.NewFlagSet("release-owners", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&region, "region", "", "")
	fs.StringVar(&names, "releases", "", "")
	fs.StringVar(&dir, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || region == "" || strings.TrimSpace(names) == "" {
		return nil, errors.New(usage)
	}
	known := proof.Regions(dir)
	i := slices.IndexFunc(known, func(r proof.Region) bool { return r.Name == region })
	if i < 0 {
		return nil, fmt.Errorf("region %s: no kubeconfig names it", region)
	}
	o := owners{ctx: ctx, kubectl: kubectl}
	var evidence []string
	for _, id := range strings.Fields(names) {
		evidence = append(evidence, fmt.Sprintf("region %s: release %s: %s", region, id, o.of(known[i], id)))
	}
	return evidence, nil
}

type owners struct {
	ctx     context.Context
	kubectl proof.Kubectl
	// apps are the Applications of the first region, read once.
	apps    []object
	appsErr error
	read    bool
}

func (o *owners) get(kubeconfig string, into any, args ...string) error {
	raw, err := o.kubectl(o.ctx, kubeconfig, nil, append(append([]string{"get"}, args...), "-o", "json")...)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// of names the owner of release id (<namespace>/<name>) of region r with its
// Ready condition.
func (o *owners) of(r proof.Region, id string) string {
	ns, name, _ := strings.Cut(id, "/")
	var hr, space object
	if err := o.get(r.Kubeconfig, &hr, releases, name, "-n", ns); err != nil {
		return fmt.Sprintf("it cannot be read: %v", err)
	}
	if app := hr.Metadata.Labels[appLabel]; app != "" {
		return o.application(app, hr.Metadata.Labels[appUIDLabel])
	}
	slug := hr.Metadata.Labels[orgLabel]
	if slug == "" {
		if err := o.get(r.Kubeconfig, &space, "namespace", ns); err != nil {
			return fmt.Sprintf("it names no owner, and its namespace cannot be read: %v", err)
		}
		slug = space.Metadata.Labels[orgLabel]
	}
	if slug == "" {
		return "neither it nor its namespace names an owner"
	}
	var org object
	if err := o.get("", &org, organizations, slug); err != nil {
		return fmt.Sprintf("its owner Organization %s cannot be read: %v", slug, err)
	}
	return fmt.Sprintf("its owner Organization %s: %s", slug, org.ready())
}

func (o *owners) application(name, uid string) string {
	if !o.read {
		var list struct{ Items []object }
		o.appsErr = o.get("", &list, applications, "-A")
		o.apps, o.read = list.Items, true
	}
	if o.appsErr != nil {
		return fmt.Sprintf("its owner Application %s cannot be read: %v", name, o.appsErr)
	}
	for _, a := range o.apps {
		if a.Metadata.Name == name && (uid == "" || a.Metadata.UID == uid) {
			return fmt.Sprintf("its owner Application %s/%s: %s", a.Metadata.Namespace, name, a.ready())
		}
	}
	return fmt.Sprintf("its owner Application %s does not exist any more", name)
}
