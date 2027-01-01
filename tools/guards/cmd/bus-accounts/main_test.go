package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func flagged(b bool) *bool { return &b }

// base is a small register with its accounts: one publisher per subject, two kinds of readers.
func base() (register, accounts, map[string]bool) {
	reg := register{Stream: "S", Subjects: []subject{
		{Subject: "catalyst.order.placed", Producers: []string{"billing"}, Consumers: []string{"mail"}},
		{Subject: "catalyst.audit.recorded", Producers: []string{"api"}, Consumers: []string{"api"}},
	}}
	acc := accounts{Stream: "S", Server: account{Namespace: "bus", ServiceAccount: "server"}, Accounts: []account{
		{Name: "billing", Component: "billing", Namespace: "n", ServiceAccount: "billing", Epoch: 1},
		{Name: "mail", Component: "mail", Namespace: "n", ServiceAccount: "mail", Epoch: 1, Reads: []reader{{Group: "mail", In: "mail.go"}}},
		{Name: "api", Component: "api", Namespace: "n", ServiceAccount: "api", Epoch: 1, Reads: []reader{{Ordered: true}}},
	}}
	return reg, acc, map[string]bool{"billing": true, "mail": true, "api": true}
}

func source(string) (string, error) { return `Group: "mail", Group: "second"`, nil }

// A reader's name counts in single quotes too: a gate check is TypeScript.
func TestTheNameOfAReaderInEitherQuotes(t *testing.T) {
	reg, acc, used := base()
	for text, ok := range map[string]bool{`const READER = 'mail'`: true, `Group: "mail"`: true, `'mailer' "mails" mail`: false} {
		_, wrong := judge(reg, acc, func(string) (string, error) { return text, nil }, used)
		if (len(wrong) == 0) != ok {
			t.Errorf("source %q: %v, want accepted %t", text, wrong, ok)
		}
	}
}

func TestRightsComeFromTheRegister(t *testing.T) {
	reg, acc, used := base()
	rights, wrong := judge(reg, acc, source, used)
	if len(wrong) > 0 {
		t.Fatal(wrong)
	}
	got := map[string]right{}
	for _, r := range rights {
		got[r.name] = r
	}
	if p := got["billing"].publish; len(p) != 1 || p[0] != "catalyst.order.placed" {
		t.Errorf("billing may publish %v, want its own subject alone", p)
	}
	if !has(got["mail"].publish, "$JS.API.CONSUMER.CREATE.S.mail-catalyst-order-placed.catalyst.order.placed") {
		t.Errorf("mail cannot make its durable consumer: %v", got["mail"].publish)
	}
	if has(got["mail"].publish, "catalyst.order.placed") {
		t.Error("a reader may publish the subject it reads")
	}
	if !has(got["api"].deny, "$JS.API.CONSUMER.MSG.NEXT.S.mail-catalyst-order-placed") {
		t.Errorf("an ordered reader is not kept from another's durable consumer: %v", got["api"].deny)
	}

	// A new subject has its rights with its entry.
	reg.Subjects = append(reg.Subjects, subject{Subject: "catalyst.order.paid", Producers: []string{"billing"}, Consumers: []string{"mail"}})
	rights, wrong = judge(reg, acc, source, used)
	if len(wrong) > 0 {
		t.Fatal(wrong)
	}
	text := rightsFile(rights)
	if strings.Count(text, "catalyst.order.paid") != 2 || !strings.Contains(text, "mail-catalyst-order-paid") {
		t.Errorf("the new subject has no right to publish and to read:\n%s", text)
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*register, *accounts, map[string]bool)
		want   string
	}{
		"a publisher without an account": {func(r *register, _ *accounts, _ map[string]bool) {
			r.Subjects[0].Producers = []string{"ghost"}
		}, "its publisher ghost has 0 accounts"},
		"a reader without an account": {func(r *register, _ *accounts, _ map[string]bool) {
			r.Subjects[0].Consumers = []string{"mail", "ghost"}
		}, "its reader ghost has no account"},
		"a subject with two publishers": {func(r *register, _ *accounts, _ map[string]bool) {
			r.Subjects[0].Producers = []string{"api", "billing"}
		}, "has 2 publishers (api, billing) and sharedPublishers does not name it"},
		"a shared subject with another publisher": {func(r *register, a *accounts, _ map[string]bool) {
			r.Subjects[0].Producers = []string{"api", "billing"}
			a.SharedPublishers = []shared{{Subject: "catalyst.order.placed", Producers: []string{"billing", "mail"}, Reason: "r"}}
		}, "the register names the publishers [api billing], sharedPublishers [billing mail]"},
		"a shared subject that is not shared": {func(_ *register, a *accounts, _ map[string]bool) {
			a.SharedPublishers = []shared{{Subject: "catalyst.order.placed", Producers: []string{"billing"}, Reason: "r"}}
		}, "which has one publisher"},
		"a subject with nobody": {func(r *register, _ *accounts, _ map[string]bool) {
			r.Subjects = append(r.Subjects, subject{Subject: "catalyst.left.over"})
		}, "has no publisher and no reader"},
		"a wildcard": {func(r *register, _ *accounts, _ map[string]bool) {
			r.Subjects[0].Subject = "catalyst.order.*"
		}, "is no single subject"},
		"a right without a subject": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Reads = append(a.Accounts[1].Reads, reader{Group: "second", In: "mail.go", Subjects: []string{"catalyst.audit.recorded"}})
		}, "the register does not name mail as its reader"},
		"an account without a subject": {func(r *register, a *accounts, _ map[string]bool) {
			r.Subjects[1].Producers, a.Accounts[2].Reads = []string{"billing"}, nil
			r.Subjects[1].Consumers = []string{"mail"}
		}, "account api has no subject of the register"},
		"a reader that nobody describes": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Reads = nil
		}, "no account of its reader mail says how it reads it"},
		"two accounts that publish for one component": {func(_ *register, a *accounts, u map[string]bool) {
			a.Accounts = append(a.Accounts, account{Name: "billing-2", Component: "billing", Namespace: "n", ServiceAccount: "b2", Epoch: 1})
			u["billing-2"] = true
		}, "has 2 accounts that publish, not 1"},
		"two accounts of one workload": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].ServiceAccount = "billing"
		}, "have the same workload n/billing"},
		"a durable name that the source does not hold": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Reads[0].Group = "post"
		}, `mail.go does not hold the name "post"`},
		"an account that no chart uses": {func(_ *register, _ *accounts, u map[string]bool) {
			delete(u, "mail")
		}, "account mail: no chart mounts its password"},
		"a silent account that a chart uses": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Connects, a.Accounts[1].Reason = flagged(false), "r"
		}, "connects: false does not hold"},
		"a pattern that takes a subject of others": {func(r *register, a *accounts, _ map[string]bool) {
			r.Subjects = append(r.Subjects, subject{Subject: "catalyst.audit.deleted", Producers: []string{"api"}, Consumers: []string{"mail"}})
			a.Accounts[2].Reads = []reader{{Core: true, Patterns: []string{"catalyst.audit.*"}}}
		}, "pattern catalyst.audit.* takes catalyst.audit.deleted, which the account does not read"},
		"a pattern without an end": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[2].Reads = []reader{{Core: true, Patterns: []string{"catalyst.>"}}}
		}, "takes no subject of the register, or has no end"},
		"rights by hand": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Publish = []string{"catalyst.order.placed"}
		}, "its rights come from the register"},
		"a platform account with a subject of the register": {func(_ *register, a *accounts, _ map[string]bool) {
			a.PlatformAccounts = []account{{Name: "tool", Namespace: "bus", ServiceAccount: "tool", Epoch: 1, Reason: "r", Publish: []string{"catalyst.order.placed"}}}
		}, "reaches subjects of the register"},
		"a platform account with a wildcard": {func(_ *register, a *accounts, _ map[string]bool) {
			a.PlatformAccounts = []account{{Name: "tool", Namespace: "bus", ServiceAccount: "tool", Epoch: 1, Reason: "r", Publish: []string{"$JS.API.STREAM.*.SCRATCH"}}}
		}, "or holds a wildcard"},
		"a service with the inbox of every client": {func(_ *register, a *accounts, _ map[string]bool) {
			a.Accounts[1].Inbox = "_INBOX"
		}, "account mail: inbox is only for platformAccounts"},
		"an inbox with another name": {func(_ *register, a *accounts, _ map[string]bool) {
			a.PlatformAccounts = []account{{Name: "tool", Namespace: "bus", ServiceAccount: "tool", Epoch: 1, Reason: "r", Publish: []string{"x"}, Inbox: "_INBOX_mail"}}
		}, `and not "_INBOX_mail"`},
		"two accounts with the same inbox": {func(_ *register, a *accounts, _ map[string]bool) {
			for _, n := range []string{"tool", "other"} {
				a.PlatformAccounts = append(a.PlatformAccounts, account{Name: n, Namespace: "bus", ServiceAccount: n, Epoch: 1, Reason: "r", Publish: []string{"x"}, Inbox: "_INBOX"})
			}
		}, "platform accounts tool and other have the same inbox"},
	} {
		t.Run(name, func(t *testing.T) {
			reg, acc, used := base()
			c.change(&reg, &acc, used)
			_, wrong := judge(reg, acc, source, used)
			if !strings.Contains(strings.Join(wrong, "\n"), c.want) {
				t.Errorf("got %q, want a line with %q", wrong, c.want)
			}
		})
	}
}

// An account listens on an inbox of its own name; the one program that cannot set a prefix, on the client's.
func TestInboxes(t *testing.T) {
	reg, acc, used := base()
	acc.PlatformAccounts = []account{{Name: "tool", Namespace: "bus", ServiceAccount: "tool", Epoch: 1, Reason: "r", Publish: []string{"x"}, Inbox: "_INBOX"}}
	rights, wrong := judge(reg, acc, source, used)
	if len(wrong) > 0 {
		t.Fatal(wrong)
	}
	want := map[string]string{"billing": "_INBOX_billing.>", "mail": "_INBOX_mail.>", "api": "_INBOX_api.>", "tool": "_INBOX.>"}
	for _, r := range rights {
		if r.reads[0] != want[r.name] {
			t.Errorf("%s listens on %s, want %s", r.name, r.reads[0], want[r.name])
		}
	}
}

// The committed list is the one that the register and the accounts give, and a changed one is found.
func TestTheTree(t *testing.T) {
	root := "../../../.."
	var out, errOut bytes.Buffer
	if code := run(root, true, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	now, err := os.ReadFile(filepath.Join(root, rightsPath)) // #nosec G304 -- a fixed path of the tree
	if err != nil {
		t.Fatal(err)
	}
	var acc accounts
	if err := readYAML(filepath.Join(root, accountsPath), &acc); err != nil {
		t.Fatal(err)
	}
	patterns := map[string]bool{}
	for _, a := range acc.Accounts {
		for _, r := range a.Reads {
			for _, p := range r.Patterns {
				patterns[p] = true
			}
		}
	}
	for _, line := range strings.Split(string(now), "\n") {
		if s := strings.Trim(line, ` -"`); strings.HasPrefix(s, "catalyst.") && strings.ContainsAny(s, "*>") && !patterns[s] {
			t.Errorf("a right over subjects of the register is a wildcard that no account names: %s", s)
		}
	}
}

// Every program that opens the bus signs in with its account.
func TestEveryConnectionSignsIn(t *testing.T) {
	root, found := "../../../..", 0
	for _, top := range []string{"core", "products", "platform"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "natstest") {
				return filepath.SkipDir
			}
			if filepath.Ext(p) != ".go" || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			// The projector reads streams of its own and no installation runs it.
			if strings.HasSuffix(p, "core/cmd/projector/internal/nats/consumer.go") {
				return nil
			}
			text, err := os.ReadFile(p) // #nosec G304 G122 -- a file of this repository's tree
			if err != nil {
				return err
			}
			opens := strings.Count(string(text), "nats.Connect(")
			found += opens
			if signs := strings.Count(string(text), "ignIn()"); signs < opens {
				t.Errorf("%s opens the bus %d times and signs in %d times", p, opens, signs)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found < 10 {
		t.Errorf("found %d connections to the bus, want the services', the controllers' and catalyst-api's", found)
	}
}

// Every check, test and script that runs the bus's own tool in the toolbox signs in.
func TestEveryUseOfTheToolboxSignsIn(t *testing.T) {
	root := "../../../.."
	runs := regexp.MustCompile(`(?:deploy/|deployment/|pod/)nats[a-z-]*-box`)
	found := 0
	for _, top := range []string{"core", "products", "platform", "scripts", "tests", "tools", "clusters", "infra", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			// A test's fake of the toolbox reads no bus.
			if d.IsDir() || d.Type()&fs.ModeSymlink != 0 || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			text, err := os.ReadFile(p) // #nosec G304 G122 -- a file of this repository's tree
			if err != nil {
				return err
			}
			if !runs.Match(text) {
				return nil
			}
			found++
			if !strings.Contains(string(text), "NATS_SIGNIN_FILE") || !strings.Contains(string(text), `--inbox-prefix "_INBOX_$NATS_USER"`) {
				t.Errorf("%s runs the tool of the bus without the account of the toolbox", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found < 2 {
		t.Errorf("found %d users of the toolbox, want the two checks that read an event", found)
	}
}
