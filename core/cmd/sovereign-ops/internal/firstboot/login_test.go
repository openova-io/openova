package firstboot

import (
	"context"
	"encoding/base64"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// releaseToken stands for the release registry's token in user data.
const releaseToken = "SECRET-RELEASE-TOKEN"

// knownLogins are the contract's exact lines (§8a(c)) for two known inputs,
// the second with the characters the template's jsonencode escapes.
var knownLogins = []struct{ user, token, line string }{
	{"example-bot", "example-token", loginVariable + "=eyJhdXRocyI6eyJnaGNyLmlvIjp7ImF1dGgiOiJaWGhoYlhCc1pTMWliM1E2WlhoaGJYQnNaUzEwYjJ0bGJnPT0iLCJwYXNzd29yZCI6ImV4YW1wbGUtdG9rZW4iLCJ1c2VybmFtZSI6ImV4YW1wbGUtYm90In19fQ=="},
	{"example-bot", "a<b>&c", loginVariable + "=eyJhdXRocyI6eyJnaGNyLmlvIjp7ImF1dGgiOiJaWGhoYlhCc1pTMWliM1E2WVR4aVBpWmoiLCJwYXNzd29yZCI6ImFcdTAwM2NiXHUwMDNlXHUwMDI2YyIsInVzZXJuYW1lIjoiZXhhbXBsZS1ib3QifX19"},
}

// TestComposedLoginBytes holds the composed line to the contract's bytes, and
// the composed seed to the seed, a line break if it lacks its last one, the
// line and a line break.
func TestComposedLoginBytes(t *testing.T) {
	for _, c := range knownLogins {
		got, err := registryLogin(c.user, c.token, releaseRegistry)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.line {
			t.Errorf("login of %q:\n got %s\nwant %s", c.token, got, c.line)
		}
	}
	v := Values{"ghcr_pull_user": knownLogins[0].user, "ghcr_pull_token": knownLogins[0].token}
	for seed, want := range map[string]string{
		"":           knownLogins[0].line + "\n",
		"A=1":        "A=1\n" + knownLogins[0].line + "\n",
		"A=1\nB=2\n": "A=1\nB=2\n" + knownLogins[0].line + "\n",
	} {
		got, composed, err := withLogin([]byte(seed), v)
		if err != nil || !composed || string(got) != want {
			t.Errorf("seed %q: got %q %v %v, want %q composed", seed, got, composed, err, want)
		}
	}
}

// TestComposedLoginIsWhatTheTemplateWrites renders today's template (its old
// form, where it writes the login itself) for layouts of two packs, with a
// name and a token as the packs hand them (the token holding characters
// jsonencode escapes), and holds the program's line to the template's, byte
// for byte.
func TestComposedLoginIsWhatTheTemplateWrites(t *testing.T) {
	const user, token = "example-bot", "example<token>&1  "
	vals := map[string]Values{}
	for _, name := range []string{"huawei-2-primary", "aws-6-secondary"} {
		v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
		if err != nil {
			t.Fatal(err)
		}
		v = maps.Clone(v)
		v["ghcr_pull_username"], v["ghcr_pull_token"] = user, token
		// What every pack computes: base64encode("${username}:${token}").
		v["ghcr_pull_auth_b64"] = base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
		vals[name] = v
	}
	want, err := registryLogin(user, token, releaseRegistry)
	if err != nil {
		t.Fatal(err)
	}
	renders := tofuRender(t, vals)
	if len(renders) != len(vals) {
		t.Fatalf("%d renders, want %d", len(renders), len(vals))
	}
	for name, files := range renders {
		seed, ok := files[catalystDir+"/"+seedName]
		if !ok {
			t.Errorf("%s: today's template writes no %s", name, seedName)
			continue
		}
		var lines []string
		for _, l := range strings.Split(seed, "\n") {
			if strings.HasPrefix(l, loginVariable+"=") {
				lines = append(lines, l)
			}
		}
		if len(lines) != 1 || lines[0] != string(want) {
			t.Errorf("%s: the template's login lines %q, the program composes %q", name, lines, want)
		}
	}
}

// placeStaged runs the staged steps of a boot up to the placement, as runBoot
// does: open the folder, load the values, check the entries, place.
func placeStaged(t *testing.T, b *boot) error {
	t.Helper()
	d, err := b.openStage(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if b.v, _, err = b.loadStaged(d); err != nil {
		t.Fatal(err)
	}
	if err := b.checkStaged(d); err != nil {
		t.Fatal(err)
	}
	return b.place(d)
}

// TestLoginComposedWhenTheSeedLacksIt: a staged seed without the login (the
// template's new form) is placed with the login composed from the name (the
// image's default, or user data's over it) and the staged token: one line,
// mode 0600, nothing of the token in the log, and the staged values that held
// the token shredded.
func TestLoginComposedWhenTheSeedLacksIt(t *testing.T) {
	for _, c := range []struct{ name, userData, image, want string }{
		{"name from the image", "", "image-bot", "image-bot"},
		{"name in user data over the image's", "user-data-bot", "image-bot", "user-data-bot"},
		{"name in user data and no defaults file", "user-data-bot", "", "user-data-bot"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _, log := stageBoot(t, "https://console.example.test", func(v Values) {
				v["ghcr_pull_token"] = releaseToken
				delete(v, "ghcr_pull_user")
				if c.userData != "" {
					v["ghcr_pull_user"] = c.userData
				}
			})
			if c.image != "" {
				putDefaults(t, b.root, map[string]any{"ghcr_pull_user": c.image})
			}
			put(t, b.root, stagingDir+"/"+seedName, "SECRET-SEED\n")
			if err := placeStaged(t, b); err != nil {
				t.Fatal(err)
			}
			line, err := registryLogin(c.want, releaseToken, releaseRegistry)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(b.root, catalystDir, seedName)
			data, err := os.ReadFile(filepath.Clean(p))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "SECRET-SEED\n"+string(line)+"\n" {
				t.Errorf("placed seed %q, want the staged seed and the login of %s", data, c.want)
			}
			if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("placed seed: %v %v, want mode 600", info, err)
			}
			if !strings.Contains(log.String(), "placed 6 staged files and composed the release registry's login") {
				t.Errorf("the log does not name the composition:\n%s", log)
			}
			encoded := strings.TrimPrefix(string(line), loginVariable+"=")
			if strings.Contains(log.String(), releaseToken) || strings.Contains(log.String(), encoded) {
				t.Errorf("the log holds the token or the login:\n%s", log)
			}
			if left, _ := os.ReadDir(filepath.Join(b.root, stagingDir)); len(left) != 0 {
				t.Errorf("%d files left in the staging folder", len(left))
			}
			for _, f := range stagedFiles {
				if (f.name == "values.json" || f.name == seedName) && !f.secret {
					t.Errorf("%s holds the token but is removed, not shredded", f.name)
				}
			}
		})
	}
}

// TestSeedWithALoginPlacedUnchanged: a staged seed that already sets the login
// (the template's old form) is placed byte for byte, with or without a name
// and a token in the values, and nothing is required.
func TestSeedWithALoginPlacedUnchanged(t *testing.T) {
	const seed = "A=1\n" + loginVariable + "=FROM-THE-TEMPLATE\nB=2\n"
	for name, change := range map[string]func(Values){
		"no name, no token":  func(v Values) { delete(v, "ghcr_pull_user"); delete(v, "ghcr_pull_token") },
		"a name and a token": func(v Values) { v["ghcr_pull_user"], v["ghcr_pull_token"] = "user-data-bot", releaseToken },
	} {
		t.Run(name, func(t *testing.T) {
			b, _, log := stageBoot(t, "https://console.example.test", change)
			put(t, b.root, stagingDir+"/"+seedName, seed)
			if err := placeStaged(t, b); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Clean(filepath.Join(b.root, catalystDir, seedName)))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != seed {
				t.Errorf("placed seed %q, want the staged %q", data, seed)
			}
			if strings.Contains(log.String(), "composed") {
				t.Errorf("the log claims a composition:\n%s", log)
			}
		})
	}
}

// TestMissingLoginPartRefusedByNameBeforeAnyChange: a staged seed without the
// login and values without a name (none in user data, no default) or without
// the token fail the boot naming only the missing keys, before any file is
// placed or any staged file removed; only the failure mark is written.
func TestMissingLoginPartRefusedByNameBeforeAnyChange(t *testing.T) {
	for _, c := range []struct {
		name, user, token string
		defaults          bool // a defaults file without the name
		want              string
	}{
		{"no name", "", releaseToken, false, "ghcr_pull_user"},
		{"no name in the defaults file", "", releaseToken, true, "ghcr_pull_user"},
		{"no token", "user-data-bot", "", false, "ghcr_pull_token"},
		{"neither", "", "", false, "ghcr_pull_user, ghcr_pull_token"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newLogServer(t, http.StatusOK)
			b, f, log := stageBoot(t, srv.URL, func(v Values) {
				delete(v, "ghcr_pull_user")
				delete(v, "ghcr_pull_token")
				if c.user != "" {
					v["ghcr_pull_user"] = c.user
				}
				if c.token != "" {
					v["ghcr_pull_token"] = c.token
				}
			})
			if c.defaults {
				putDefaults(t, b.root, map[string]any{"registry_pull_user": "robot$example-pull"})
			}
			put(t, b.root, stagingDir+"/"+seedName, "SECRET-SEED\n")
			before := tree(t, b.root)
			_, err := runBoot(context.Background(), b, "v1")
			want := "staging-FAILED: bootstrap-seed.env has no GHCR_PULL_DOCKERCONFIGJSON line and the values lack: " + c.want
			if err == nil || err.Error() != want {
				t.Fatalf("got %v, want %q", err, want)
			}
			after := tree(t, b.root)
			mark := filepath.Join(b.root, failMarkDir, "staging-FAILED")
			if _, ok := after[mark]; !ok {
				t.Error("the failure is not marked")
			}
			delete(after, mark)
			if !maps.Equal(before, after) {
				t.Errorf("the fake root changed beyond the failure mark: %d entries before, %d after", len(before), len(after))
			}
			if len(f.cmds) != 0 || len(f.started) != 0 {
				t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
			}
			if !strings.Contains(log.String(), "FATAL: "+want) || strings.Contains(log.String(), releaseToken) {
				t.Errorf("refusal not logged, or the token logged:\n%s", log)
			}
		})
	}
}
