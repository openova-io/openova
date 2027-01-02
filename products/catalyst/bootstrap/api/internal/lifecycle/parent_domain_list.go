// The installation's list of parent domains, held in Git (SVC-677).
//
// The kit key PARENT_DOMAINS_YAML of ConfigMap flux-system/sovereign-variables
// is the one list from which every chart of the kit reads the parent domains:
// the zones, the listeners, the certificates, and the domains the notification
// service lets no product send from. First boot writes it once. A domain that
// a sovereign-admin adds in the console later goes into the same list, in the
// variables document of every region (kitkeys.go); Flux then renders the
// charts again, so no service has to ask for a changed list.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	// The list, and the filter that first boot derives from it.
	keyParentDomains       = "PARENT_DOMAINS_YAML"
	keyParentDomainsFilter = "PARENT_DOMAINS_FILTER"

	// parentDomainTimeout bounds one Apply, parentDomainTries its attempts
	// when another writer changes a document between the read and the commit.
	parentDomainTimeout = time.Minute
	parentDomainTries   = 5
)

// parentDomainForm is a lower-case domain name of two labels or more, in the
// form the charts of the kit accept.
var parentDomainForm = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ParentDomainName returns the one spelling under which a parent domain is
// kept and compared: lower case, without the trailing dot. A name outside
// ASCII is refused, so that two spellings of one domain never differ: an
// internationalised domain is given in its xn-- form.
func ParentDomainName(name string) (string, error) {
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if len(n) > 253 || !parentDomainForm.MatchString(n) {
		return "", fmt.Errorf("%q is no domain name such as example.org (an internationalised name is given in its xn-- form)", name)
	}
	return n, nil
}

// ParentDomainList adds a parent domain to the list of its installation. It is
// a step of provisioner.ProvisionParentDomain; Around puts it among the others.
type ParentDomainList struct {
	Git  gitwrite.Writer // nil: the commit library is not configured
	FQDN string          // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Log  *slog.Logger
}

var _ provisioner.ParentDomainStep = (*ParentDomainList)(nil)

// Around returns steps, the steps that change something outside the installation
// (the registrar, DNS), between a check of the list and the commit to it: a
// domain that cannot be listed is refused while nothing outside is changed, and
// one whose steps fail is not listed. Without a list (nil) steps stay alone.
func (l *ParentDomainList) Around(steps ...provisioner.ParentDomainStep) []provisioner.ParentDomainStep {
	if l == nil {
		return steps
	}
	return append(append([]provisioner.ParentDomainStep{parentDomainCheck{l}}, steps...), l)
}

// parentDomainCheck is everything ParentDomainList does before its commit.
type parentDomainCheck struct{ list *ParentDomainList }

func (c parentDomainCheck) Name() string { return "installation-domain-list-check" }

func (c parentDomainCheck) Apply(ctx context.Context, pd provisioner.ParentDomain, _ string) error {
	ctx, cancel := context.WithTimeout(ctx, parentDomainTimeout)
	defer cancel()
	if _, err := c.list.change(ctx, pd); err != nil {
		return fmt.Errorf("%w (nothing was changed, at the registrar or elsewhere)", err)
	}
	return nil
}

// Name implements provisioner.ParentDomainStep.
func (l *ParentDomainList) Name() string { return "installation-domain-list" }

// Apply lists the domain in every region, in one commit, or returns an error
// and lists it in none. A domain that every region lists already makes no commit.
// When it fails, the steps before it are done and stay: each of them accepts what
// it finds done, so adding the domain again completes the add.
func (l *ParentDomainList) Apply(ctx context.Context, pd provisioner.ParentDomain, _ string) error {
	ctx, cancel := context.WithTimeout(ctx, parentDomainTimeout)
	defer cancel()
	for try := 1; ; try++ {
		err := l.add(ctx, pd)
		if err == nil {
			return nil
		}
		if !gitwrite.IsConflict(err) || try == parentDomainTries {
			return fmt.Errorf("%w (the domain is not added; its name servers and its zone may be set already and stay: add it again to complete it)", err)
		}
	}
}

func (l *ParentDomainList) add(ctx context.Context, pd provisioner.ParentDomain) error {
	change, err := l.change(ctx, pd)
	if err != nil {
		return err
	}
	res, err := l.Git.Commit(ctx, change)
	if err != nil {
		return fmt.Errorf("commit the list of parent domains: %w", err)
	}
	if l.Log != nil {
		l.Log.Info("parent domain listed by commit", "domain", pd.Name, "files", len(change.Files), "commit", res.Commit, "committed", res.Committed)
	}
	return nil
}

// change reads the document of every region and returns the commit that lists
// the domain in each of them. It writes nothing; every refusal of the list comes
// from here.
func (l *ParentDomainList) change(ctx context.Context, pd provisioner.ParentDomain) (gitwrite.Change, error) {
	none := gitwrite.Change{}
	name, err := ParentDomainName(pd.Name)
	if err != nil {
		return none, err
	}
	if l.Git == nil {
		return none, errors.New("the commit library is not configured on this API, so the domain cannot be listed for the services of the installation")
	}
	regions, err := gitwrite.Regions(ctx, l.Git, FleetRepo, l.FQDN)
	if err != nil {
		return none, fmt.Errorf("list the regions: %w", err)
	}
	if len(regions) == 0 {
		return none, fmt.Errorf("the repository holds no region of %s yet: add the domain again once the installation runs from its own repository", l.FQDN)
	}
	change := gitwrite.Change{
		Scope: gitwrite.RegionPlatform(l.FQDN, []string{"root"}, regions), Repo: FleetRepo,
		Summary: "parent-domains: list a new domain", ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI,
	}
	for _, region := range regions {
		path := "clusters/" + l.FQDN + "/regions/" + region + "/" + VariablesFile
		content, sha, err := l.Git.Read(ctx, change.Scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			return none, fmt.Errorf("region %s: %w: add the domain again once its %s exists", region, errRegionNotSeeded, VariablesFile)
		} else if err != nil {
			return none, fmt.Errorf("read %s: %w", path, err)
		}
		out, err := l.list(content, name, pd.Role, change.ChangeID)
		if err != nil {
			return none, fmt.Errorf("%s: %w", path, err)
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
	}
	return change, nil
}

// list returns the variables document with the domain in its list and in the
// filter that follows from the list. What the list holds already stays as it is;
// a list that cannot be read is an error, never replaced by a shorter one. The
// key TENANT_PARENT_DOMAIN, the domain under which new Organizations get their
// names, is not touched: reserving a domain does not choose it for them.
func (l *ParentDomainList) list(content []byte, name, role, changeID string) ([]byte, error) {
	var doc struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML: %w", err)
	}
	var domains []map[string]any
	if err := yaml.Unmarshal([]byte(doc.Data[keyParentDomains]), &domains); err != nil {
		return nil, fmt.Errorf("%s is not a list of domains: %w", keyParentDomains, err)
	}
	if len(domains) == 0 {
		// Every chart reads an empty list as the Sovereign's own domain alone.
		// With a second domain in the list it has to stand there itself.
		domains = []map[string]any{{"name": l.FQDN, "role": provisioner.ParentDomainRolePrimary}}
	}
	known, names, seen := false, []string{}, map[string]bool{}
	note := func(n string) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for i, d := range domains {
		n, _ := d["name"].(string)
		if strings.TrimSpace(n) == "" {
			return nil, fmt.Errorf("%s: entry %d has no name", keyParentDomains, i+1)
		}
		if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(n), "."), name) {
			known = true
		}
		note(n)
	}
	values := [][2]string{}
	if !known {
		domains = append(domains, map[string]any{"name": name, "role": role})
		note(name)
		value, err := json.Marshal(domains)
		if err != nil {
			return nil, err
		}
		values = append(values, [2]string{keyParentDomains, string(value)})
	}
	if len(names) > 1 {
		value, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		values = append(values, [2]string{keyParentDomainsFilter, string(value)})
	}
	var err error
	for _, kv := range values {
		if content, err = setKitKey(content, kv[0], kv[1], changeID); err != nil {
			return nil, err
		}
	}
	return content, nil
}
