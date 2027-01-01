package nodesshtrust

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// reads answers sshd -T from the node's files as sshd does: the first value of
// a setting counts, one inside a Match that fits the login counts before it,
// and a Match ends with its file. An sshd that does not know Include refuses a
// file that has one.
func (n *node) reads(t *testing.T, knowsInclude bool) func([]string) ([]byte, error) {
	t.Helper()
	return func(args []string) ([]byte, error) {
		value := func(name, or string) string {
			if i := slices.Index(args, name); i >= 0 {
				return args[i+1]
			}
			return or
		}
		user, _, _ := strings.Cut(strings.TrimPrefix(value("-C", ""), "user="), ",")
		global, matched := map[string]string{}, map[string]string{}
		var parse func(file string) error
		parse = func(file string) error {
			body, _, _ := n.read(t, file)
			into := global
			for _, line := range strings.Split(body, "\n") {
				w := strings.Fields(line)
				if len(w) < 2 || strings.HasPrefix(w[0], "#") {
					continue
				}
				switch k := strings.ToLower(w[0]); k {
				case "include":
					if !knowsInclude {
						return errors.New("exit status 255")
					}
					list, err := filepath.Glob(filepath.Join(n.root, w[1]))
					if err != nil {
						return err
					}
					for _, x := range list {
						if err := parse(strings.TrimPrefix(x, n.root)); err != nil {
							return err
						}
					}
				case "match":
					into = map[string]string{} // read, and of no use to this login
					if strings.EqualFold(w[1], "all") || w[len(w)-1] == user {
						into = matched
					}
				default:
					if _, ok := into[k]; !ok {
						into[k] = w[1]
					}
				}
			}
			return nil
		}
		if err := parse(value("-f", MainFile)); err != nil {
			return []byte("Bad configuration option: Include"), err
		}
		all := map[string]string{"trustedusercakeys": "none", "authorizedprincipalsfile": "none", "authenticationmethods": "any"}
		maps.Copy(all, global)
		maps.Copy(all, matched)
		var out strings.Builder
		for k, v := range all {
			out.WriteString(k + " " + v + "\n")
		}
		return []byte(out.String()), nil
	}
}

// etc is every file and link below the node's /etc, with what it holds.
func (n *node) etc(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(filepath.Join(n.root, "etc"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, n.root)
		if d.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			out[rel] = "-> " + link
			return err
		}
		body, mode, _ := n.read(t, rel)
		out[rel] = mode.String() + " " + body
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func trustNode(n *node) error {
	_, err := Trust(context.Background(), n.root, "catalyst", "acc.guacamole.catalyst", []string{caKey})
	return err
}

const (
	folder  = "Include /etc/ssh/sshd_config.d/*.conf\n"
	ownerCA = "TrustedUserCAKeys /etc/ssh/owner_ca.pub\n"
)

// An owner who signs in with certificates of his own authority keeps his way
// in: the node is refused before a login is made or a file is written.
func TestTheOwnersAuthorityIsNotReplaced(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		link  string // of /etc/ssh/linked.conf
		names string
	}{
		"his authority":                    {map[string]string{MainFile: "Port 22\nPasswordAuthentication no\n" + ownerCA}, "", "line 3 of /etc/ssh/sshd_config, TrustedUserCAKeys /etc/ssh/owner_ca.pub"},
		"written another way":              {map[string]string{MainFile: "  trustedusercakeys=\"/etc/ssh/owner_ca.pub\"\r\n"}, "", "/etc/ssh/owner_ca.pub"},
		"his principals":                   {map[string]string{MainFile: "AuthorizedPrincipalsFile .ssh/principals\n"}, "", ".ssh/principals"},
		"for one login alone":              {map[string]string{MainFile: folder + "Match User deploy\n  " + ownerCA}, "", "line 3 of"},
		"in a file of the folder":          {map[string]string{MainFile: folder, "/etc/ssh/sshd_config.d/50-owner.conf": ownerCA}, "", "50-owner.conf"},
		"in a file by a name of /etc/ssh":  {map[string]string{MainFile: "Include owner.conf\n", "/etc/ssh/owner.conf": ownerCA}, "", "line 1 of /etc/ssh/owner.conf"},
		"behind a link of the node's root": {map[string]string{MainFile: "Include /etc/ssh/linked.conf\n", "/etc/owner.conf": ownerCA}, "/etc/owner.conf", "line 1 of /etc/owner.conf"},
		"behind the platform's own line":   {map[string]string{MainFile: "Include " + DropIn + "\n" + ownerCA}, "", "line 2 of"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, passwd)
			for p, body := range c.files {
				n.file(t, p, body)
			}
			if c.link != "" {
				if err := os.Symlink(c.link, filepath.Join(n.root, "/etc/ssh/linked.conf")); err != nil {
					t.Fatal(err)
				}
			}
			n.sshd = n.reads(t, true)
			before := n.etc(t)
			err := trustNode(n)
			if err == nil || !strings.Contains(err.Error(), c.names) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Errorf("%v, want a refusal that names %q", err, c.names)
			}
			if now := n.etc(t); !maps.Equal(now, before) {
				t.Errorf("the node was changed: %q, was %q", now, before)
			}
			if len(n.calls) != 0 || len(n.signals) != 0 {
				t.Errorf("calls %q, signals %v", n.calls, n.signals)
			}
		})
	}
}

// What stands in no file, sshd itself says.
func TestASettingOnlySshdKnowsIsNotReplaced(t *testing.T) {
	n := newNode(t, passwd)
	n.sshdOut = "port 22\ntrustedusercakeys /opt/owner_ca.pub\nauthorizedprincipalsfile none\n"
	before := n.etc(t)
	if err := trustNode(n); err == nil || !strings.Contains(err.Error(), "sshd -T reads trustedusercakeys /opt/owner_ca.pub") {
		t.Errorf("%v", err)
	}
	if now := n.etc(t); !maps.Equal(now, before) || len(n.calls) != 1 || len(n.signals) != 0 {
		t.Errorf("the node was changed: %q; calls %q", now, n.calls)
	}
}

// An ordinary cloud machine has neither setting. It gets the three files of
// Files and nothing else, also when it was enrolled as a machine.
func TestAnOrdinaryCloudMachineGetsTheSameFiles(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"the image":   {},
		"set to none": {"/etc/ssh/sshd_config.d/60-none.conf": "TrustedUserCAKeys none\nAuthorizedPrincipalsFile none\n"},
		"enrolled": {"/etc/ssh/sshd_config.d/00-catalyst-ops.conf": "Match User catalyst-ops\n  TrustedUserCAKeys " + CAFile +
			"\n  AuthorizedPrincipalsFile " + PrincipalsDir + "/%u\n  AuthenticationMethods publickey\nMatch all\n"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, passwd)
			n.file(t, MainFile, "# as the image brings it\n\n"+folder+"\nKbdInteractiveAuthentication no\n#AuthorizedPrincipalsFile .ssh/x\n")
			n.file(t, "/etc/ssh/sshd_config.d/60-cloudimg-settings.conf", "PasswordAuthentication no\n")
			for p, body := range files {
				n.file(t, p, body)
			}
			n.sshd = n.reads(t, true)
			want := n.etc(t)
			want[CAFile] = "-rw-r--r-- " + caKey + "\n"
			want[PrincipalsDir+"/catalyst"] = "-rw-r--r-- acc.guacamole.catalyst\n"
			want[DropIn] = "-rw-r--r-- " + dropIn
			for range 2 {
				if err := trustNode(n); err != nil {
					t.Fatal(err)
				}
				if now := n.etc(t); !maps.Equal(now, want) {
					t.Errorf("%q, want %q", now, want)
				}
			}
			if len(n.signals) != 2 {
				t.Errorf("signals %v", n.signals)
			}
		})
	}
}

// sshd judges the new configuration before it takes the place of the old one, so
// a run that is cut off at any moment leaves one that sshd reads.
func TestTheConfigurationIsJudgedBeforeItIsReplaced(t *testing.T) {
	const own = "Port 22\n"
	for name, knowsInclude := range map[string]bool{"an sshd that knows Include": true, "an sshd older than 8.2": false} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, passwd)
			n.file(t, MainFile, own)
			before := n.etc(t)
			answer, judged := n.reads(t, knowsInclude), false
			n.sshd = func(args []string) ([]byte, error) {
				live, _, _ := n.read(t, MainFile)
				if live != own && !judged {
					t.Errorf("sshd_config %q was replaced before sshd judged it", live)
				}
				out, err := answer(args)
				if slices.Contains(args, nextMain) && err == nil {
					judged = true
				}
				return out, err
			}
			err := trustNode(n)
			if knowsInclude {
				if live, _, _ := n.read(t, MainFile); err != nil || !judged || live != "Include "+DropIn+"\n"+own {
					t.Errorf("%v, judged %v, sshd_config %q", err, judged, live)
				}
				if _, _, ok := n.read(t, nextMain); ok {
					t.Error("the judged file is left behind")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "Include") {
				t.Errorf("%v, want sshd's own words", err)
			}
			if now := n.etc(t); !maps.Equal(now, before) || len(n.signals) != 0 {
				t.Errorf("the node was changed: %q, was %q", now, before)
			}
		})
	}
}
