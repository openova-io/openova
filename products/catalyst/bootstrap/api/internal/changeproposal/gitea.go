package changeproposal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// branchPrefix is the head branch of every proposal (gitwrite.ChangeBranch).
const branchPrefix = "change/"

// pageSize is the page of a Gitea list; maxPages bounds a walk of the pages.
const (
	pageSize = 50
	maxPages = 20
)

// Proposal is one open pull request from a change/ branch of an
// Organization's tenant repository.
type Proposal struct {
	URL    string
	Branch string
	Paths  []string
}

// OpenProposals lists the open proposals of an Organization.
type OpenProposals interface {
	Open(ctx context.Context, org string) ([]Proposal, error)
}

// NewGitea returns the OpenProposals that reads the Gitea API of cfg
// (BaseURL without /api/v1) with the token of the Organization's intent
// robot. Every failure, a status other than 2xx included, wraps
// gitwrite.ErrUnavailable: a failed read is never "none is open".
func NewGitea(cfg gitwrite.Config) OpenProposals {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &giteaLister{base: strings.TrimRight(cfg.BaseURL, "/"), tokens: cfg.Tokens, http: &http.Client{Timeout: timeout}}
}

type giteaLister struct {
	base   string
	tokens gitwrite.TokenSource
	http   *http.Client
}

type giteaPull struct {
	Number  int64  `json:"number"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

type giteaFile struct {
	Filename string `json:"filename"`
}

// Open lists the open pull requests of <org>/catalyst-tenant whose head is a
// change/ branch, each with the paths it changes.
func (g *giteaLister) Open(ctx context.Context, org string) ([]Proposal, error) {
	if g.base == "" || g.tokens == nil {
		return nil, fmt.Errorf("%w: the Gitea lister is not configured", gitwrite.ErrUnavailable)
	}
	token, err := g.tokens.Token(ctx, gitwrite.OrgIntent(org).Robot)
	if err != nil {
		return nil, fmt.Errorf("%w: the token of the intent robot: %v", gitwrite.ErrUnavailable, err)
	}
	repo := "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(intent.TenantRepoName)
	var out []Proposal
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: more than %d pages of open pull requests", gitwrite.ErrUnavailable, maxPages)
		}
		var pulls []giteaPull
		if err := g.get(ctx, token, fmt.Sprintf("%s/pulls?state=open&limit=%d&page=%d", repo, pageSize, page), &pulls); err != nil {
			return nil, err
		}
		for _, p := range pulls {
			if !strings.HasPrefix(p.Head.Ref, branchPrefix) {
				continue
			}
			paths, err := g.files(ctx, token, repo, p.Number)
			if err != nil {
				return nil, err
			}
			out = append(out, Proposal{URL: p.HTMLURL, Branch: p.Head.Ref, Paths: paths})
		}
		if len(pulls) < pageSize {
			return out, nil
		}
	}
}

// files lists the paths one pull request changes.
func (g *giteaLister) files(ctx context.Context, token, repo string, number int64) ([]string, error) {
	var paths []string
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: more than %d pages of files in pull request %d", gitwrite.ErrUnavailable, maxPages, number)
		}
		var files []giteaFile
		if err := g.get(ctx, token, fmt.Sprintf("%s/pulls/%d/files?limit=%d&page=%d", repo, number, pageSize, page), &files); err != nil {
			return nil, err
		}
		for _, f := range files {
			paths = append(paths, f.Filename)
		}
		if len(files) < pageSize {
			return paths, nil
		}
	}
}

// get reads one Gitea API endpoint into v.
func (g *giteaLister) get(ctx context.Context, token, endpoint string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/api/v1"+endpoint, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", gitwrite.ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", gitwrite.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%w: read %s: %v", gitwrite.ErrUnavailable, endpoint, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: GET %s answered %d", gitwrite.ErrUnavailable, endpoint, resp.StatusCode)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w: decode %s: %v", gitwrite.ErrUnavailable, endpoint, err)
	}
	return nil
}
