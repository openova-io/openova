// Command bus-accounts writes the message bus's list of accounts and rights (SEC-664).
//
// Input:
//
//	docs/contracts/C3-event-subjects.yaml   the register: who publishes and who reads each subject
//	docs/contracts/C3-bus-accounts.yaml     the accounts: which workload signs in for which component
//	the source files that the accounts name  the names of the durable consumers
//	platform/**/templates, products/**/templates   the charts that mount an account's password
//
// Output, two Helm named templates:
//
//	platform/nats-jetstream/chart/templates/_bus-rights.tpl    per account what it may publish and read
//	platform/secrets-lib/chart/templates/_bus-accounts.tpl     per account its workload and its epoch
//
// The rights come from the register alone: a component publishes the subjects that name it a
// producer, and reads the ones that name it a consumer, through its own durable consumers and its
// own inbox. No right holds a wildcard over subjects of the register.
//
//	cd tools/guards && go run ./cmd/bus-accounts           write both files
//	cd tools/guards && go run ./cmd/bus-accounts -check    write nothing; exit 1 when a committed file differs
//	                                                       or a client of the bus has no account (clients.go)
//
// It refuses (exit 2): a producer or a consumer of the register without an account; an account or a
// reader without a subject of the register; a subject with two publishers that sharedPublishers does
// not name, or that names others than the register; a subject that no component publishes or reads;
// a subject that is a wildcard; two accounts of one component that publish; two accounts of one
// workload; a durable name that its source file does not hold; and an account that no chart uses.
//
// Exit codes: 0 written or in sync; 1 -check found a committed file stale or absent, or a client of the
// bus without an account; 2 an input is missing, cannot be read, or breaks a rule above. It reads YAML
// with yq (v4).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	registerPath = "docs/contracts/C3-event-subjects.yaml"
	accountsPath = "docs/contracts/C3-bus-accounts.yaml"
	rightsPath   = "platform/nats-jetstream/chart/templates/_bus-rights.tpl"
	workloadPath = "platform/secrets-lib/chart/templates/_bus-accounts.tpl"
	command      = "cd tools/guards && go run ./cmd/bus-accounts"
)

type subject struct {
	Subject   string   `json:"subject"`
	Producers []string `json:"producers"`
	Consumers []string `json:"consumers"`
}

type register struct {
	Stream   string    `json:"stream"`
	Subjects []subject `json:"subjects"`
}

type reader struct {
	Group    string   `json:"group"`
	Durable  string   `json:"durable"`
	Ordered  bool     `json:"ordered"`
	Core     bool     `json:"core"`
	In       string   `json:"in"`
	Subjects []string `json:"subjects"`
	Patterns []string `json:"patterns"`
}

type account struct {
	Name           string   `json:"name"`
	Component      string   `json:"component"`
	Namespace      string   `json:"namespace"`
	ServiceAccount string   `json:"serviceAccount"`
	Epoch          int      `json:"epoch"`
	Publishes      *bool    `json:"publishes"`
	Connects       *bool    `json:"connects"`
	Reason         string   `json:"reason"`
	Reads          []reader `json:"reads"`
	Publish        []string `json:"publish"`
	Inbox          string   `json:"inbox"`
}

type shared struct {
	Subject   string   `json:"subject"`
	Producers []string `json:"producers"`
	Reason    string   `json:"reason"`
}

type accounts struct {
	Stream           string    `json:"stream"`
	Server           account   `json:"server"`
	SharedPublishers []shared  `json:"sharedPublishers"`
	Accounts         []account `json:"accounts"`
	PlatformAccounts []account `json:"platformAccounts"`
}

// right is what one account may do, in the words of the server's configuration.
type right struct {
	name                 string
	publish, deny, reads []string
}

var (
	plainSubject = regexp.MustCompile(`^catalyst(\.[a-z0-9_-]+)+$`)
	plainName    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	accountUse   = regexp.MustCompile(`"openova\.bus\.[A-Za-z]+"[^}]*"account" "([^"]*)"`)
)

func readYAML(path string, into any) error {
	c := exec.Command("yq", "-o=json", "-I=0", ".", path) // #nosec G204 -- yq on a file of the tree
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s: yq cannot read it: %v: %s", path, err, strings.TrimSpace(errb.String()))
	}
	d := json.NewDecoder(&out)
	if err := d.Decode(into); err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	return nil
}

func has(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// matches says whether a pattern of the bus, with * for one token, takes the subject.
func matches(pattern, subject string) bool {
	p, s := strings.Split(pattern, "."), strings.Split(subject, ".")
	if len(p) != len(s) {
		return false
	}
	for i := range p {
		if p[i] != "*" && p[i] != s[i] {
			return false
		}
	}
	return true
}

func sorted(list []string) []string {
	out := append([]string(nil), list...)
	sort.Strings(out)
	return out
}

func same(a, b []string) bool {
	return strings.Join(sorted(a), " ") == strings.Join(sorted(b), " ")
}

// durables are the names of the durable consumers one entry of reads makes, with the subject of each.
func (r reader) durables() map[string]string {
	out := map[string]string{}
	for _, s := range r.Subjects {
		switch {
		case r.Group != "":
			out[r.Group+"-"+strings.ReplaceAll(s, ".", "-")] = s
		case r.Durable != "":
			out[r.Durable] = s
		}
	}
	return out
}

// judge checks the two files against each other and returns the rights of every account. source
// reads a file of the tree; used holds the accounts that a chart names.
func judge(reg register, acc accounts, source func(string) (string, error), used map[string]bool) ([]right, []string) {
	var wrong []string
	bad := func(format string, a ...any) { wrong = append(wrong, fmt.Sprintf(format, a...)) }

	if reg.Stream == "" || reg.Stream != acc.Stream {
		bad("the register's stream is %q and the accounts' stream is %q", reg.Stream, acc.Stream)
	}
	if acc.Server.Namespace == "" || acc.Server.ServiceAccount == "" {
		bad("server names no namespace or no serviceAccount")
	}
	byComponent := map[string][]int{}
	names, workloads := map[string]bool{}, map[string]string{}
	inboxOf := ""
	for i, a := range append(append([]account(nil), acc.Accounts...), acc.PlatformAccounts...) {
		if !plainName.MatchString(a.Name) || a.Name == "unsigned" {
			bad("account %q: a name is lower-case letters, digits and single dashes, and not \"unsigned\"", a.Name)
		}
		if names[a.Name] {
			bad("account %s is there twice", a.Name)
		}
		names[a.Name] = true
		if a.Namespace == "" || a.ServiceAccount == "" || a.Epoch < 1 {
			bad("account %s needs a namespace, a serviceAccount and an epoch of 1 or more", a.Name)
		}
		w := a.Namespace + "/" + a.ServiceAccount
		if other := workloads[w]; other != "" {
			bad("accounts %s and %s have the same workload %s", other, a.Name, w)
		}
		workloads[w] = a.Name
		silent := (a.Publishes != nil && !*a.Publishes) || (a.Connects != nil && !*a.Connects)
		if i < len(acc.Accounts) {
			byComponent[a.Component] = append(byComponent[a.Component], i)
			if silent && a.Reason == "" {
				bad("account %s: publishes: false and connects: false need a reason", a.Name)
			}
			if a.Inbox != "" {
				bad("account %s: inbox is only for platformAccounts; a service sets the prefix _INBOX_%s", a.Name, a.Name)
			}
			if len(a.Publish) > 0 {
				bad("account %s: its rights come from the register; publish is only for platformAccounts", a.Name)
			}
			connects := a.Connects == nil || *a.Connects
			if connects && !used[a.Name] {
				bad("account %s: no chart mounts its password (openova.bus.* with \"account\" %q)", a.Name, a.Name)
			}
			if !connects && used[a.Name] {
				bad("account %s: a chart mounts its password, so connects: false does not hold", a.Name)
			}
			continue
		}
		if a.Reason == "" || len(a.Publish) == 0 || len(a.Reads) > 0 || a.Component != "" {
			bad("platform account %s needs a reason and publish, and takes no component and no reads", a.Name)
		}
		if a.Inbox != "" {
			if a.Inbox != clientInbox {
				bad("platform account %s: inbox is %s, the prefix of a client that sets none, and not %q", a.Name, clientInbox, a.Inbox)
			}
			if inboxOf != "" {
				bad("platform accounts %s and %s have the same inbox %s", inboxOf, a.Name, clientInbox)
			}
			inboxOf = a.Name
		}
		for _, p := range a.Publish {
			if strings.HasPrefix(p, "catalyst.") || strings.ContainsAny(p, "*>") {
				bad("platform account %s: right %q reaches subjects of the register or holds a wildcard", a.Name, p)
			}
		}
	}

	registered, sharedLeft := map[string]subject{}, map[string]shared{}
	for _, s := range acc.SharedPublishers {
		if s.Reason == "" {
			bad("sharedPublishers: %s has no reason", s.Subject)
		}
		sharedLeft[s.Subject] = s
	}
	for _, s := range reg.Subjects {
		if !plainSubject.MatchString(s.Subject) {
			bad("subject %q is no single subject below catalyst.", s.Subject)
		}
		if _, twice := registered[s.Subject]; twice {
			bad("subject %s is in the register twice", s.Subject)
		}
		registered[s.Subject] = s
		if len(s.Producers) == 0 && len(s.Consumers) == 0 {
			bad("subject %s has no publisher and no reader in the register", s.Subject)
		}
		if len(s.Producers) > 1 {
			if sh, ok := sharedLeft[s.Subject]; !ok {
				bad("subject %s has %d publishers (%s) and sharedPublishers does not name it", s.Subject, len(s.Producers), strings.Join(s.Producers, ", "))
			} else if !same(sh.Producers, s.Producers) {
				bad("subject %s: the register names the publishers %v, sharedPublishers %v", s.Subject, sorted(s.Producers), sorted(sh.Producers))
			} else {
				delete(sharedLeft, s.Subject)
			}
		}
		for _, p := range s.Producers {
			n := 0
			for _, i := range byComponent[p] {
				if a := acc.Accounts[i]; a.Publishes == nil || *a.Publishes {
					n++
				}
			}
			if n != 1 {
				bad("subject %s: its publisher %s has %d accounts that publish, not 1", s.Subject, p, n)
			}
		}
		for _, c := range s.Consumers {
			if len(byComponent[c]) == 0 {
				bad("subject %s: its reader %s has no account", s.Subject, c)
			}
		}
	}
	for s := range sharedLeft {
		bad("sharedPublishers names %s, which has one publisher or is not in the register", s)
	}

	// Which entry of reads takes which subject of the component.
	durable := map[string]string{}
	rest := map[string]string{}
	taken := map[string]map[string]bool{}
	for _, a := range acc.Accounts {
		for _, r := range a.Reads {
			if len(r.Subjects) == 0 {
				if other := rest[a.Component]; other != "" {
					bad("component %s: accounts %s and %s both leave out the subjects of a reader", a.Component, other, a.Name)
				}
				rest[a.Component] = a.Name
			}
			for _, s := range r.Subjects {
				if !has(registered[s].Consumers, a.Component) {
					bad("account %s reads %s, and the register does not name %s as its reader", a.Name, s, a.Component)
				}
				if taken[a.Component] == nil {
					taken[a.Component] = map[string]bool{}
				}
				taken[a.Component][s] = true
			}
		}
	}
	for c := range byComponent {
		for _, s := range reg.Subjects {
			if has(s.Consumers, c) && !taken[c][s.Subject] && rest[c] == "" {
				bad("subject %s: no account of its reader %s says how it reads it", s.Subject, c)
			}
		}
	}

	type resolved struct {
		account
		subjects []string
	}
	var all []resolved
	for _, a := range acc.Accounts {
		reads := append([]reader(nil), a.Reads...)
		for i, r := range reads {
			kinds := 0
			for _, k := range []bool{r.Group != "", r.Durable != "", r.Ordered, r.Core} {
				if k {
					kinds++
				}
			}
			if kinds != 1 {
				bad("account %s: a reader is one of group, durable, ordered and core", a.Name)
			}
			if len(r.Subjects) == 0 {
				for _, s := range reg.Subjects {
					if has(s.Consumers, a.Component) && !taken[a.Component][s.Subject] {
						r.Subjects = append(r.Subjects, s.Subject)
					}
				}
				if len(r.Subjects) == 0 {
					bad("account %s: a reader is left without a subject of the register", a.Name)
				}
				reads[i] = r
			}
			if r.Durable != "" && len(r.Subjects) != 1 {
				bad("account %s: durable %s reads %d subjects, not 1", a.Name, r.Durable, len(r.Subjects))
			}
			if len(r.Patterns) > 0 && !r.Core {
				bad("account %s: patterns are only for a core reader", a.Name)
			}
			for _, p := range r.Patterns {
				n := 0
				for _, s := range reg.Subjects {
					if !matches(p, s.Subject) {
						continue
					}
					n++
					if !has(r.Subjects, s.Subject) {
						bad("account %s: pattern %s takes %s, which the account does not read", a.Name, p, s.Subject)
					}
				}
				if n == 0 || strings.Contains(p, ">") {
					bad("account %s: pattern %s takes no subject of the register, or has no end", a.Name, p)
				}
			}
			if id := r.Group + r.Durable; id != "" {
				text, err := source(r.In)
				if err != nil {
					bad("account %s: %s: %v", a.Name, id, err)
				} else if !strings.Contains(text, `"`+id+`"`) && !strings.Contains(text, "'"+id+"'") {
					bad("account %s: %s does not hold the name %q", a.Name, r.In, id)
				}
			}
			for d := range r.durables() {
				if other := durable[d]; other != "" {
					bad("the durable consumer %s belongs to %s and to %s", d, other, a.Name)
				}
				durable[d] = a.Name
			}
		}
		a.Reads = reads
		var publishes []string
		if a.Publishes == nil || *a.Publishes {
			for _, s := range reg.Subjects {
				if has(s.Producers, a.Component) {
					publishes = append(publishes, s.Subject)
				}
			}
		}
		if len(publishes) == 0 && len(reads) == 0 {
			bad("account %s has no subject of the register", a.Name)
		}
		all = append(all, resolved{a, publishes})
	}
	if len(wrong) > 0 {
		sort.Strings(wrong)
		return nil, wrong
	}

	known := make([]string, 0, len(durable))
	for d := range durable {
		known = append(known, d)
	}
	sort.Strings(known)
	var out []right
	for _, a := range all {
		r := right{name: a.Name, publish: sorted(a.subjects), reads: []string{inbox(a.account)}}
		api := func(format string, v ...any) { r.publish = append(r.publish, fmt.Sprintf(format, v...)) }
		stream := reg.Stream
		ordered := false
		if len(a.Reads) > 0 {
			api("$JS.API.STREAM.INFO.%s", stream)
		}
		for _, rd := range a.Reads {
			ds := rd.durables()
			list := make([]string, 0, len(ds))
			for d := range ds {
				list = append(list, d)
			}
			sort.Strings(list)
			for _, d := range list {
				api("$JS.API.CONSUMER.CREATE.%s.%s.%s", stream, d, ds[d])
				api("$JS.API.CONSUMER.INFO.%s.%s", stream, d)
				api("$JS.API.CONSUMER.MSG.NEXT.%s.%s", stream, d)
				api("$JS.ACK.%s.%s.>", stream, d)
			}
			if rd.Core {
				r.reads = append(r.reads, sorted(rd.Patterns)...)
				for _, s := range sorted(rd.Subjects) {
					covered := false
					for _, p := range rd.Patterns {
						covered = covered || matches(p, s)
					}
					if !covered {
						r.reads = append(r.reads, s)
					}
				}
			}
			if rd.Ordered {
				ordered = true
				for _, s := range sorted(rd.Subjects) {
					api("$JS.API.CONSUMER.CREATE.%s.*.%s", stream, s)
				}
			}
		}
		if ordered {
			// The client names such a consumer by chance, so the right holds for any name that
			// is not the durable consumer of a service.
			for _, verb := range []string{"INFO", "MSG.NEXT", "DELETE"} {
				api("$JS.API.CONSUMER.%s.%s.*", verb, stream)
			}
			for _, d := range known {
				r.deny = append(r.deny, fmt.Sprintf("$JS.API.CONSUMER.DELETE.%s.%s", stream, d))
				if durable[d] == a.Name {
					continue
				}
				r.deny = append(r.deny,
					fmt.Sprintf("$JS.API.CONSUMER.CREATE.%s.%s.>", stream, d),
					fmt.Sprintf("$JS.API.CONSUMER.INFO.%s.%s", stream, d),
					fmt.Sprintf("$JS.API.CONSUMER.MSG.NEXT.%s.%s", stream, d))
			}
		}
		out = append(out, r)
	}
	for _, a := range acc.PlatformAccounts {
		out = append(out, right{name: a.Name, publish: a.Publish, reads: []string{inbox(a)}})
	}
	return out, nil
}

// clientInbox is the prefix of every client of the bus that sets none.
const clientInbox = "_INBOX"

// inbox is where the answers to an account arrive, and no other account's.
func inbox(a account) string {
	if a.Inbox != "" {
		return a.Inbox + ".>"
	}
	return clientInbox + "_" + a.Name + ".>"
}

// nextVerb is the part of a subject that the template writes through a variable: written out,
// its end and the names behind it have the form of a SendGrid key (SG. and 66 characters), and
// the scan of the tree (security-scan.yaml) reports each such line as a secret.
const nextVerb = ".MSG.NEXT."

const head = `{{- /*
Written by tools/guards/cmd/bus-accounts from docs/contracts/C3-event-subjects.yaml and
docs/contracts/C3-bus-accounts.yaml (SEC-664). Change those, then run
  ` + command + `
`

func rightsFile(rights []right) string {
	var b strings.Builder
	b.WriteString(head + `
openova.bus.rights: per account of the bus the subjects it may publish on and subscribe to.
$next is a part of a subject apart from it, so that no line looks like a key to the secret scan.
*/ -}}
{{- define "openova.bus.rights" -}}
{{- $next := printf ".%s.NEXT." "MSG" -}}
`)
	list := func(key string, subjects []string) {
		if len(subjects) == 0 {
			return
		}
		fmt.Fprintf(&b, "  %s:\n", key)
		for _, s := range subjects {
			b.WriteString(strings.ReplaceAll(fmt.Sprintf("    - %q\n", s), nextVerb, "{{ $next }}"))
		}
	}
	for _, r := range rights {
		fmt.Fprintf(&b, "%s:\n", r.name)
		list("publish", r.publish)
		list("denyPublish", r.deny)
		list("subscribe", r.reads)
	}
	b.WriteString("{{- end -}}\n")
	return b.String()
}

func workloadsFile(acc accounts) string {
	var b strings.Builder
	b.WriteString(head + `
openova.bus.accounts: the server and, per account of the bus, the workload that signs in with it.
*/ -}}
{{- define "openova.bus.accounts" -}}
`)
	fmt.Fprintf(&b, "server: {namespace: %s, serviceAccount: %s}\naccounts:\n", acc.Server.Namespace, acc.Server.ServiceAccount)
	for _, a := range append(append([]account(nil), acc.Accounts...), acc.PlatformAccounts...) {
		fmt.Fprintf(&b, "  %s: {namespace: %s, serviceAccount: %s, epoch: %d}\n", a.Name, a.Namespace, a.ServiceAccount, a.Epoch)
	}
	b.WriteString("{{- end -}}\n")
	return b.String()
}

// usedAccounts are the accounts that the charts' templates name.
func usedAccounts(root string) (map[string]bool, error) {
	used := map[string]bool{}
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "node_modules" || n == "charts" && strings.Contains(p, "platform/") {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(p)
			if !strings.Contains(p, "/templates/") || ext != ".yaml" && ext != ".tpl" {
				return nil
			}
			text, err := os.ReadFile(p) // #nosec G304 G122 -- a file of this repository's tree
			if err != nil {
				return err
			}
			for _, m := range accountUse.FindAllStringSubmatch(string(text), -1) {
				used[m[1]] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return used, nil
}

func run(root string, check bool, out, errOut io.Writer) int {
	var reg register
	var acc accounts
	for path, into := range map[string]any{registerPath: &reg, accountsPath: &acc} {
		if err := readYAML(filepath.Join(root, path), into); err != nil {
			_, _ = fmt.Fprintln(errOut, "bus-accounts:", err)
			return 2
		}
	}
	used, err := usedAccounts(root)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "bus-accounts:", err)
		return 2
	}
	source := func(p string) (string, error) {
		if p == "" {
			return "", errors.New("`in` names no source file")
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.Clean("/"+p))) // #nosec G304 -- a file of this repository's tree
		return string(b), err
	}
	rights, wrong := judge(reg, acc, source, used)
	if len(wrong) > 0 {
		for _, w := range wrong {
			_, _ = fmt.Fprintln(errOut, "bus-accounts:", w)
		}
		return 2
	}
	code := 0
	for _, f := range []struct{ path, text string }{{rightsPath, rightsFile(rights)}, {workloadPath, workloadsFile(acc)}} {
		p := filepath.Join(root, f.path)
		now, err := os.ReadFile(p) // #nosec G304 -- a fixed path below the tree
		switch {
		case err == nil && string(now) == f.text:
			_, _ = fmt.Fprintf(out, "%s is in sync\n", f.path)
		case check:
			_, _ = fmt.Fprintf(errOut, "bus-accounts: %s is not what the register and the accounts give. Run: %s\n", f.path, command)
			code = 1
		default:
			if err := os.WriteFile(p, []byte(f.text), 0o600); err != nil {
				_, _ = fmt.Fprintln(errOut, "bus-accounts:", err)
				return 2
			}
			_, _ = fmt.Fprintf(out, "%s written\n", f.path)
		}
	}
	if check {
		unsigned, _, err := clients(os.DirFS(root), noClients)
		if err != nil {
			_, _ = fmt.Fprintln(errOut, "bus-accounts:", err)
			return 2
		}
		for _, w := range unsigned {
			_, _ = fmt.Fprintln(errOut, "bus-accounts:", w)
			code = 1
		}
	}
	return code
}

func main() {
	root := flag.String("root", "../..", "the repository's root")
	check := flag.Bool("check", false, "write nothing; exit 1 when a committed file differs or a client of the bus has no account")
	flag.Parse()
	os.Exit(run(*root, *check, os.Stdout, os.Stderr))
}
