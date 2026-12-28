package provisioner

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// ProviderGroup is the set of regions of a request that one provider builds:
// Provider is its lower-case name and RegionIdx the positions in
// Request.Regions of its regions, in their order. A request without regions
// has one group whose RegionIdx is empty.
type ProviderGroup struct {
	Provider  string
	RegionIdx []int
}

// providerName is the canonical form of a provider name: trimmed, lower case.
func providerName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// mixedProviders reports whether two entries of regions name different
// providers. An entry that names none counts for no provider.
func mixedProviders(regions []RegionSpec) bool {
	name := ""
	for _, rs := range regions {
		p := providerName(rs.Provider)
		if p == "" {
			continue
		}
		if name != "" && p != name {
			return true
		}
		name = p
	}
	return false
}

// firstRegionsProvider is the first provider an entry of regions names, in
// canonical form, or "" when none names one.
func firstRegionsProvider(regions []RegionSpec) string {
	for _, rs := range regions {
		if p := providerName(rs.Provider); p != "" {
			return p
		}
	}
	return ""
}

// ProviderGroups derives the provider groups of r from its regions. A request
// whose regions name at most one provider has exactly one group, the provider
// ResolveProvider returns, holding every region: the meaning such a request
// has always had. A request whose regions name more than one provider has one
// group per provider, in the order the providers first appear: group 0 holds
// Regions[0], and a group's regions need not be next to each other. An entry
// that names no provider joins group 0.
func ProviderGroups(r *Request) []ProviderGroup {
	if !mixedProviders(r.Regions) {
		g := ProviderGroup{Provider: ResolveProvider(r)}
		for i := range r.Regions {
			g.RegionIdx = append(g.RegionIdx, i)
		}
		return []ProviderGroup{g}
	}
	first := firstRegionsProvider(r.Regions)
	var groups []ProviderGroup
	for i, rs := range r.Regions {
		p := providerName(rs.Provider)
		if p == "" {
			p = first
		}
		k := slices.IndexFunc(groups, func(g ProviderGroup) bool { return g.Provider == p })
		if k < 0 {
			groups = append(groups, ProviderGroup{Provider: p})
			k = len(groups) - 1
		}
		groups[k].RegionIdx = append(groups[k].RegionIdx, i)
	}
	return groups
}

// homeProvider is the provider of group 0, the group that holds Regions[0]:
// the provider Request.Provider names after Validate, and the one Credentials
// and Installation belong to.
func homeProvider(r *Request) string {
	return ProviderGroups(r)[0].Provider
}

// GroupWorkdirKey is the key of the working directory of group g: group 0,
// which holds Regions[0], keeps the key of the whole request (workdirKey), so
// a one-provider deployment keeps the directory it has today; any other group
// takes the sibling key "<key>~r<i>", i being the position in Regions of the
// group's first region.
func (r Request) GroupWorkdirKey(g ProviderGroup) string {
	if len(g.RegionIdx) == 0 || g.RegionIdx[0] == 0 {
		return r.workdirKey()
	}
	return r.workdirKey() + "~r" + strconv.Itoa(g.RegionIdx[0])
}

// credentialsByProviderEntry returns the entry of CredentialsByProvider whose
// key is provider p in canonical form, and whether there is one.
func (r *Request) credentialsByProviderEntry(p string) (map[string]string, bool) {
	for name, creds := range r.CredentialsByProvider {
		if providerName(name) == p {
			return creds, true
		}
	}
	return nil, false
}

// CredentialsFor returns a copy of the credentials of provider p. For the home
// provider (homeProvider) that is Credentials, overlaid with the entry of
// CredentialsByProvider for it when there is one: the server stamps the
// operator's own keys into Credentials, so the home provider always sees them.
// For any other provider it is its entry of CredentialsByProvider; a provider
// with no entry is refused by name.
func (r *Request) CredentialsFor(p string) (map[string]string, error) {
	p = providerName(p)
	entry, named := r.credentialsByProviderEntry(p)
	if p != "" && p == homeProvider(r) {
		creds := maps.Clone(r.Credentials)
		if named && creds == nil {
			creds = map[string]string{}
		}
		maps.Copy(creds, entry)
		return creds, nil
	}
	if !named {
		return nil, &providers.FieldError{Field: "credentialsByProvider." + p, Message: "required: the regions of provider " + strconv.Quote(p) + " need its credentials"}
	}
	return maps.Clone(entry), nil
}

// siteTunnelKey is the key of the contract's regions[].siteTunnel in an object
// of a pack's module.
const siteTunnelKey = "siteTunnel"

// maxProviderGroups is the largest number of providers one deployment may use.
const maxProviderGroups = 2

// mintedServesOneProvider is the refusal of a minted identity for a request of
// more than one provider: the engine mints one identity, in the home
// provider's account, so every other group would build with no credentials.
func mintedServesOneProvider() error {
	return &providers.FieldError{Field: "cloudCredentialMode", Message: "a minted identity serves one provider; a deployment of more than one takes the credentials it is given"}
}

// refuseIncompleteGroups accepts a request whose regions use more than one
// provider only when every piece of the connection is there, and refuses it
// by name otherwise: the regions use two providers, not more, the credentials
// are given (not minted), each provider's pack declares the contract's
// regions[].siteTunnel in the entry of its registry (an entry the check cannot
// read is refused naming where it is built), and each provider has its
// credentials. Overlapping
// node or pod ranges of the regions are module outputs, so the merge of the
// groups' outputs refuses them, by name, before the peer rules open
// (checkMergedRegistry). A request of one provider passes.
func refuseIncompleteGroups(r *Request) error {
	groups := ProviderGroups(r)
	if len(groups) < 2 {
		return nil
	}
	if len(groups) > maxProviderGroups {
		names := make([]string, len(groups))
		for i, g := range groups {
			names[i] = strconv.Quote(g.Provider)
		}
		return &providers.FieldError{Field: "regions", Message: fmt.Sprintf("the regions use %d providers (%s); a deployment of more than two providers is refused: three clouds in one deployment were never rehearsed, and the order (the first provider, the second, the first again) and the site tunnel are designed for two", len(groups), strings.Join(names, ", "))}
	}
	if r.CloudCredentialMode == CredentialModeMinted {
		return mintedServesOneProvider()
	}
	for _, g := range groups {
		declared, err := packDeclaresSiteTunnel(g.Provider)
		var unreadable *unreadableEntry
		if errors.As(err, &unreadable) {
			return &providers.FieldError{Field: "regions", Message: unreadable.Error()}
		}
		if err != nil {
			return &providers.FieldError{Field: "regions", Message: "the pack of " + strconv.Quote(g.Provider) + " could not be read: " + err.Error()}
		}
		if !declared {
			return &providers.FieldError{Field: "regions", Message: "provider " + strconv.Quote(g.Provider) + ": its pack declares no regions[].siteTunnel of the contract; a deployment of more than one provider is connected through the site tunnel"}
		}
		if _, err := r.CredentialsFor(g.Provider); err != nil {
			return err
		}
	}
	return nil
}

// packDir is the directory the engine runs the provisioning tool in for the
// provider: the resolver Provision uses (resolveModulePath), over the module
// path New configures. When CATALYST_TOFU_MODULE_PATH is set, both start from
// it; when it is not, the resolver falls back to the layout the image ships,
// the same default New holds, so the check never names a pack directory of
// its own.
func packDir(provider string) string {
	return (&Provisioner{ModulePath: os.Getenv("CATALYST_TOFU_MODULE_PATH")}).resolveModulePath(provider)
}

// registryOutput is the output of a pack that carries the registry of its
// regions for the peers (infra/providers/_contract/contract.json,
// infra/providers/PROVIDER-INTERFACE.md section 2).
const registryOutput = "network_registry"

// unreadableEntry is the refusal of a pack whose registry entry is built in a
// form the site-tunnel check cannot follow: it names the expression, never
// guesses what it holds.
type unreadableEntry struct {
	provider string
	at       hcl.Range
}

func (e *unreadableEntry) Error() string {
	return "the registry entry of " + strconv.Quote(e.provider) + " is built in a way this check cannot read: " + e.at.Filename + ":" + strconv.Itoa(e.at.Start.Line)
}

// packDeclaresSiteTunnel reports whether the provider's pack, in the directory
// the engine runs the provisioning tool in (packDir), declares the contract's
// regions[].siteTunnel: whether the entry of a region in the registry the pack
// outputs for the peers (output network_registry) has the key siteTunnel. The
// *.tf files of its module are parsed as HCL the way the engine reads a pack's
// variables (unitVariables), and the entry is read from the parsed structure
// (registryEntryDeclares), never from the text: the key anywhere else (in a
// variable, in tags, as a module argument, in another local) declares nothing,
// and a pack with no output network_registry declares nothing. A pack that
// cannot be read is an error, never a pack that declares nothing: a directory
// that cannot be listed, a directory with no *.tf file, a file that cannot be
// read and a file that does not parse each return the file and its error, and
// an entry built in a form the check cannot follow is an *unreadableEntry.
func packDeclaresSiteTunnel(provider string) (bool, error) {
	dir := packDir(provider)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("%s: %w", dir, unwrapPath(err))
	}
	files := 0
	locals := map[string]hclsyntax.Expression{}
	var registry *hclsyntax.Block
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".tf" {
			continue
		}
		files++
		f := filepath.Join(dir, e.Name())
		src, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			return false, fmt.Errorf("%s: %w", f, unwrapPath(err))
		}
		body, err := parseBody(src, f)
		if err != nil {
			return false, fmt.Errorf("%s: %w", f, err)
		}
		for _, b := range body.Blocks {
			switch {
			case b.Type == "locals":
				for name, a := range b.Body.Attributes {
					locals[name] = a.Expr
				}
			case b.Type == "output" && len(b.Labels) == 1 && b.Labels[0] == registryOutput:
				registry = b
			}
		}
	}
	if files == 0 {
		return false, fmt.Errorf("%s: holds no *.tf file", dir)
	}
	if registry == nil {
		return false, nil
	}
	value, ok := registry.Body.Attributes["value"]
	if !ok {
		return false, &unreadableEntry{provider: provider, at: registry.DefRange()}
	}
	return registryEntryDeclares(provider, value.Expr, locals)
}

// registryEntryDeclares reports whether the entry of a region in the registry
// that value (the value of output network_registry) builds has the key
// siteTunnel. It follows exactly the forms the packs use (outputs.tf and
// main.tf of infra/providers/<provider>): the value is jsonencode of the
// registry object, written in place or as one reference to a local; the
// registry's regions is a for expression over the regions whose result is the
// entry; the entry is an object, or merge of objects and of for expressions
// that keep or drop the keys of an object ({ for k, v in { ... } : k => v if
// ... }). The keys of those objects are the entry's keys. A registry with no
// regions declares nothing; any other form, and a key whose name is computed,
// is an *unreadableEntry naming the expression.
func registryEntryDeclares(provider string, value hclsyntax.Expression, locals map[string]hclsyntax.Expression) (bool, error) {
	cannot := func(e hclsyntax.Expression) error { return &unreadableEntry{provider: provider, at: e.Range()} }
	call, ok := value.(*hclsyntax.FunctionCallExpr)
	if !ok || call.Name != "jsonencode" || len(call.Args) != 1 || call.ExpandFinal {
		return false, cannot(value)
	}
	arg := call.Args[0]
	if name, isLocal := localName(arg); isLocal {
		if expr, found := locals[name]; found {
			arg = expr
		}
	}
	registry, ok := arg.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return false, cannot(arg)
	}
	items, computed := literalItems(registry)
	if computed != nil {
		return false, cannot(computed)
	}
	regions, ok := items["regions"]
	if !ok {
		return false, nil
	}
	loop, ok := regions.(*hclsyntax.ForExpr)
	if !ok || loop.KeyExpr != nil {
		return false, cannot(regions)
	}
	parts := []hclsyntax.Expression{loop.ValExpr}
	if merge, isMerge := loop.ValExpr.(*hclsyntax.FunctionCallExpr); isMerge && merge.Name == "merge" && !merge.ExpandFinal {
		parts = merge.Args
	}
	declared := false
	for _, part := range parts {
		object, ok := part.(*hclsyntax.ObjectConsExpr)
		if keep, isFor := part.(*hclsyntax.ForExpr); isFor && keepsOrDrops(keep) {
			object, ok = keep.CollExpr.(*hclsyntax.ObjectConsExpr)
		}
		if !ok {
			return false, cannot(part)
		}
		keys, computed := literalItems(object)
		if computed != nil {
			return false, cannot(computed)
		}
		_, has := keys[siteTunnelKey]
		declared = declared || has
	}
	return declared, nil
}

// keepsOrDrops reports whether the for expression is { for k, v in <object> :
// k => v } with or without a condition: its result is the object, or a part
// of its keys, unchanged.
func keepsOrDrops(f *hclsyntax.ForExpr) bool {
	return f.KeyExpr != nil && f.KeyVar != "" && !f.Group && isVariable(f.KeyExpr, f.KeyVar) && isVariable(f.ValExpr, f.ValVar)
}

// isVariable reports whether the expression is the bare variable name.
func isVariable(e hclsyntax.Expression, name string) bool {
	t, ok := e.(*hclsyntax.ScopeTraversalExpr)
	return ok && len(t.Traversal) == 1 && t.Traversal.RootName() == name
}

// localName is the name of the local the expression refers to when it is
// local.<name>.
func localName(e hclsyntax.Expression) (string, bool) {
	t, ok := e.(*hclsyntax.ScopeTraversalExpr)
	if !ok || len(t.Traversal) != 2 || t.Traversal.RootName() != "local" {
		return "", false
	}
	attr, ok := t.Traversal[1].(hcl.TraverseAttr)
	return attr.Name, ok
}

// literalItems is the items of the object by key name, or the first key whose
// name is computed, which the check cannot read.
func literalItems(o *hclsyntax.ObjectConsExpr) (map[string]hclsyntax.Expression, hclsyntax.Expression) {
	items := make(map[string]hclsyntax.Expression, len(o.Items))
	for _, item := range o.Items {
		name := objectKeyName(item.KeyExpr)
		if name == "" {
			return nil, item.KeyExpr
		}
		items[name] = item.ValueExpr
	}
	return items, nil
}

// unwrapPath is the error of a failed file operation without the path, which
// the caller names once.
func unwrapPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// parseBody is the body of the HCL source. Source that does not parse is an
// error.
func parseBody(src []byte, filename string) (*hclsyntax.Body, error) {
	file, diags := hclsyntax.ParseConfig(src, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, parseError(diags)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, errors.New("the parsed file has no body of HCL syntax")
	}
	return body, nil
}

// parseError is the first error of a parse, by line, without the file name,
// which the caller names once.
func parseError(diags hcl.Diagnostics) error {
	for _, d := range diags {
		if d.Severity != hcl.DiagError {
			continue
		}
		msg := d.Summary
		if d.Detail != "" {
			msg += ": " + d.Detail
		}
		if d.Subject != nil {
			msg = "line " + strconv.Itoa(d.Subject.Start.Line) + ": " + msg
		}
		return errors.New(msg)
	}
	return errors.New(diags.Error())
}

// objectKeyName is the name of an object item's key when it is a bare
// keyword or a quoted literal, and "" when it is computed.
func objectKeyName(expr hclsyntax.Expression) string {
	if name := hcl.ExprAsKeyword(expr); name != "" {
		return name
	}
	wrapped := expr
	if k, ok := expr.(*hclsyntax.ObjectConsKeyExpr); ok {
		wrapped = k.Wrapped
	}
	if t, ok := wrapped.(*hclsyntax.TemplateExpr); ok && t.IsStringLiteral() {
		if v, diags := t.Value(nil); !diags.HasErrors() {
			return v.AsString()
		}
	}
	return ""
}

// foldCredentialsByProvider checks CredentialsByProvider against the groups of
// r and folds the entry of the home provider into Credentials, so the rest of
// the engine reads one map for it, as it always has. An entry whose provider
// no region uses, and a provider named twice, are refused by name. An empty
// CredentialsByProvider changes nothing.
func foldCredentialsByProvider(r *Request) error {
	if len(r.CredentialsByProvider) == 0 {
		return nil
	}
	used := map[string]bool{}
	for _, g := range ProviderGroups(r) {
		used[g.Provider] = true
	}
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(r.CredentialsByProvider)) {
		p := providerName(name)
		if seen[p] {
			return &providers.FieldError{Field: "credentialsByProvider." + p, Message: "names the provider twice"}
		}
		seen[p] = true
		if !used[p] {
			return &providers.FieldError{Field: "credentialsByProvider." + p, Message: "no region uses provider " + strconv.Quote(p)}
		}
	}
	home := homeProvider(r)
	if _, named := r.credentialsByProviderEntry(home); !named {
		return nil
	}
	creds, err := r.CredentialsFor(home)
	if err != nil {
		return err
	}
	r.Credentials = creds
	rest := map[string]map[string]string{}
	for name, entry := range r.CredentialsByProvider {
		if providerName(name) != home {
			rest[name] = entry
		}
	}
	r.CredentialsByProvider = nil
	if len(rest) > 0 {
		r.CredentialsByProvider = rest
	}
	return nil
}

// CredentialsPerGroup splits the credentials of a request about the existing
// deployment r, in the form of a create (credentials for the home provider,
// credentialsByProvider for each provider), into one map per provider group,
// in the order of ProviderGroups. It refuses what a create refuses: a provider
// named twice, and one no region uses. A group the request names nothing for
// gets nil. The credentials r itself holds play no part.
func (r Request) CredentialsPerGroup(creds map[string]string, byProvider map[string]map[string]string) ([]map[string]string, error) {
	r.Credentials, r.CredentialsByProvider = creds, byProvider
	if err := foldCredentialsByProvider(&r); err != nil {
		return nil, err
	}
	groups := ProviderGroups(&r)
	out := make([]map[string]string, len(groups))
	out[0] = r.Credentials
	for k := 1; k < len(groups); k++ {
		out[k], _ = r.credentialsByProviderEntry(groups[k].Provider)
	}
	return out, nil
}

// groupRequest is the request group g of r builds: a copy of r with the
// regions of g, the provider of g and the credentials of g (CredentialsFor).
// The installation applies to the home provider only; any other group reads
// its provider's own profile. An explicit storage class applies only when the
// request has one group; otherwise each group takes its provider's default.
// The copy shares no region and no credential map with r.
func (r *Request) groupRequest(g ProviderGroup, groups int) (Request, error) {
	sub := *r
	creds, err := r.CredentialsFor(g.Provider)
	if err != nil {
		return Request{}, err
	}
	sub.Credentials = creds
	sub.CredentialsByProvider = nil
	sub.Provider = g.Provider
	sub.Regions = nil
	for _, i := range g.RegionIdx {
		sub.Regions = append(sub.Regions, r.Regions[i])
	}
	if g.Provider != homeProvider(r) {
		sub.Installation = ""
	}
	if groups > 1 {
		sub.StorageClass = ""
	}
	return sub, nil
}

// normalizeGroups runs normalizeOne on the request of every group of r, each
// with its own provider's adapter, and copies the sizes and worker counts it
// sets back into the regions of r. r.Provider becomes the provider of group 0
// and the legacy singular fields mirror Regions[0].
func (r *Request) normalizeGroups(groups []ProviderGroup) error {
	for _, g := range groups {
		sub, err := r.groupRequest(g, len(groups))
		if err != nil {
			return err
		}
		if err := sub.normalizeOne(); err != nil {
			return fmt.Errorf("provider %q: %w", g.Provider, err)
		}
		for j, i := range g.RegionIdx {
			r.Regions[i].ControlPlaneSize = sub.Regions[j].ControlPlaneSize
			r.Regions[i].WorkerSize = sub.Regions[j].WorkerSize
			r.Regions[i].WorkerCount = sub.Regions[j].WorkerCount
		}
	}
	r.Provider = groups[0].Provider
	r.ControlPlaneSize = r.Regions[0].ControlPlaneSize
	r.WorkerSize = r.Regions[0].WorkerSize
	r.WorkerCount = r.Regions[0].WorkerCount
	return nil
}
