package planissue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
)

// GitHub is the Host on github.com, through the command gh and the sign-in it holds. The
// program itself never sees a credential. A text goes to gh on its standard input, never as
// an argument.
type GitHub struct {
	repo string // <owner>/<name>
	run  func(stdin []byte, args ...string) ([]byte, error)
}

var remote = regexp.MustCompile(`github\.com[:/]([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

// NewGitHub returns the Host for the repository that the address of a remote names.
func NewGitHub(address string) (*GitHub, error) {
	m := remote.FindStringSubmatch(strings.TrimSpace(address))
	if m == nil {
		return nil, errors.New("the remote origin is not a repository on github.com")
	}
	return &GitHub{repo: m[1], run: gh}, nil
}

var errNotFound = errors.New("not found")

func gh(stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("gh", append([]string{"api"}, args...)...) // #nosec G204 -- a path of the repository and fixed flags
	cmd.Stdin = bytes.NewReader(stdin)
	var out, log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &log
	if err := cmd.Run(); err != nil {
		if strings.Contains(log.String(), "(HTTP 404)") {
			err = errNotFound
		}
		return nil, fmt.Errorf("gh api %s: %w: %s", args[0], err, strings.TrimSpace(log.String()))
	}
	return out.Bytes(), nil
}

// list reads every page of a list: gh prints one JSON list per page, one after another.
func list[T any](g *GitHub, path string) ([]T, error) {
	out, err := g.run(nil, "repos/"+g.repo+"/"+path, "--paginate")
	if err != nil {
		return nil, err
	}
	var all []T
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var page []T
		if err := dec.Decode(&page); errors.Is(err, io.EOF) {
			return all, nil
		} else if err != nil {
			return nil, fmt.Errorf("the answer to %s cannot be read: %w", path, err)
		}
		all = append(all, page...)
	}
}

func (g *GitHub) send(method, path string, body map[string]string) error {
	in, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = g.run(in, "repos/"+g.repo+"/"+path, "--method", method, "--input", "-")
	return err
}

// OpenIssues returns the open issues; the code host lists the pull requests with them.
func (g *GitHub) OpenIssues() ([]Issue, error) {
	rows, err := list[struct {
		Number int
		Title  string
		Body   string
		User   struct{ Login string }
		Pull   *struct{} `json:"pull_request"`
	}](g, "issues?state=open&per_page=100")
	var out []Issue
	for _, r := range rows {
		if r.Pull == nil {
			out = append(out, Issue{Number: r.Number, Title: r.Title, Body: r.Body, Author: r.User.Login})
		}
	}
	return out, err
}

// MayWrite reads the right itself: being a member of the organisation does not say it.
func (g *GitHub) MayWrite(login string) (bool, error) {
	if login == "" { // the account is gone
		return false, nil
	}
	out, err := g.run(nil, "repos/"+g.repo+"/collaborators/"+url.PathEscape(login)+"/permission")
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var right struct{ Permission string }
	if err := json.Unmarshal(out, &right); err != nil {
		return false, fmt.Errorf("the right of an author cannot be read: %w", err)
	}
	return right.Permission == "admin" || right.Permission == "write", nil
}

// Comments returns the comments of an issue, oldest first.
func (g *GitHub) Comments(issue int) ([]string, error) {
	rows, err := list[struct{ Body string }](g, fmt.Sprintf("issues/%d/comments?per_page=100", issue))
	var out []string
	for _, r := range rows {
		out = append(out, r.Body)
	}
	return out, err
}

// Comment writes a comment.
func (g *GitHub) Comment(issue int, text string) error {
	return g.send("POST", fmt.Sprintf("issues/%d/comments", issue), map[string]string{"body": text})
}

// SetTitle changes the title of an issue.
func (g *GitHub) SetTitle(issue int, title string) error {
	return g.send("PATCH", fmt.Sprintf("issues/%d", issue), map[string]string{"title": title})
}
