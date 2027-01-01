package main

// ownci logins: the machine's check of its own registry logins, run by run-workflow.sh before the
// round of a pull request is handed anything. Exit 0: every registry login a round can reach here
// is the one that only reads. Exit 1: each reason, one per line; no value is ever printed.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// readLogin is the login of the rounds; writeLogins publish and lie on the releasing machine alone
// (ghcr-pull.token is the name the publishing login had while both kinds of run shared it).
const readLogin = "ghcr-read.token"

var writeLogins = []string{"ghcr-push.token", "ghcr-pull.token", "bastion-harbor-robot.token"}

// readScope is the one right the login of the rounds has.
const readScope = "read:packages"

// loginsPause is the unit of the pause before GitHub is asked again (retryPause).
var loginsPause = time.Second

func runLogins(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("logins", flag.ContinueOnError)
	fl.SetOutput(stderr)
	etc := fl.String("etc", "/etc/ownci", "the folder of the machine's logins")
	home := fl.String("home", "/root", "the home of the jobs that run on the machine itself")
	api := fl.String("api", "https://api.github.com", "GitHub's API")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	problems := judgeLogins(*etc, *home, *api)
	for _, p := range problems {
		_, _ = fmt.Fprintln(stderr, "ownci logins: "+p)
	}
	if len(problems) > 0 {
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "ownci logins: the registry login of the rounds reads and changes nothing")
	return 0
}

func judgeLogins(etc, home, api string) []string {
	var problems []string
	for _, name := range writeLogins {
		if _, err := os.Lstat(filepath.Join(etc, name)); !os.IsNotExist(err) {
			problems = append(problems, filepath.Join(etc, name)+" is here: no round of a pull request runs on a machine that holds a login that publishes")
		}
	}
	file := filepath.Join(etc, readLogin)
	b, err := os.ReadFile(file) // #nosec G304 -- the login file of the machine
	token := string(bytes.TrimSpace(b))
	if err != nil || token == "" {
		return append(problems, file+" is missing")
	}
	for _, p := range []string{filepath.Join(home, ".docker/config.json"), filepath.Join(home, ".config/helm/registry/config.json")} {
		if !storedLoginIs(p, token) {
			problems = append(problems, p+" holds another ghcr.io login than "+file+": run registry-login.sh")
		}
	}
	cache := filepath.Join(etc, "regcache", "ghcr.yml")
	b, err = os.ReadFile(cache) // #nosec G304 -- the cache's settings on the machine
	if (err != nil && !os.IsNotExist(err)) || (bytes.Contains(b, []byte("password:")) && !bytes.Contains(b, []byte(`password: "`+token+`"`))) {
		problems = append(problems, cache+" holds another login than "+file+": run regcache.sh")
	}
	if err := onlyReads(api, token); err != nil {
		problems = append(problems, file+": "+err.Error())
	}
	return problems
}

// storedLoginIs tells whether every ghcr.io login that docker or helm stored in path is token. No
// file and no such login hold nothing; what cannot be read or decoded is another login.
func storedLoginIs(path, token string) bool {
	b, err := os.ReadFile(path) // #nosec G304 -- the login store of docker or helm
	if err != nil {
		return os.IsNotExist(err)
	}
	var doc struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return false
	}
	for host, a := range doc.Auths {
		if !strings.Contains(host, "ghcr.io") {
			continue
		}
		login, err := base64.StdEncoding.DecodeString(a.Auth)
		if _, password, _ := strings.Cut(string(login), ":"); err != nil || password != token {
			return false
		}
	}
	return true
}

// onlyReads asks GitHub which rights the login has (the header X-OAuth-Scopes of a token (classic),
// the one kind the registry takes) and refuses every answer but readScope alone. The address asked
// counts against no limit of the API.
func onlyReads(api, token string) error {
	var resp *http.Response
	client := &http.Client{Timeout: 20 * time.Second}
	for try := 1; ; try++ {
		req, err := http.NewRequest(http.MethodGet, api+"/rate_limit", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err = client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
			err = fmt.Errorf("GitHub answers %s", resp.Status)
		}
		if try == 3 {
			return fmt.Errorf("its rights could not be read: %w", err)
		}
		retryPause(try, loginsPause)
	}
	if got := strings.Join(resp.Header.Values("X-OAuth-Scopes"), ","); strings.TrimSpace(got) != readScope {
		return fmt.Errorf("its rights are %q, not %q alone: this is not the login of a round", got, readScope)
	}
	return nil
}
