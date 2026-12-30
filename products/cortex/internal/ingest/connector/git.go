package connector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

// GitSource is a Git repository to fetch: its https address, a branch or tag, the path patterns
// whose files are items (none: every file) and the mounted credential, "user:token" or a token.
type GitSource struct {
	URL        string
	Ref        string
	Paths      []string
	Credential []byte
}

// Limits bound one fetch (rule 8).
type Limits struct {
	MaxItems     int   // items
	MaxItemBytes int64 // bytes of one item
	MaxBytes     int64 // bytes read from the remote
}

// Item is one fetched file: its path in the repository and its content.
type Item struct {
	Path    string
	Content []byte
}

// MaxCredentialBytes bounds the credential file.
const MaxCredentialBytes = 4096

// MaxDepth bounds the directories of a fetched tree (rule 8).
const MaxDepth = 64

// gitMu holds the Git library's table of transports, which is global, for one fetch at a time.
var gitMu sync.Mutex

// errNotWhole is a fetched commit whose tree names an object the remote did not send.
var errNotWhole = errors.New("connector: the fetched tree is not whole")

// FetchGit fetches the commit at src.Ref, its history no deeper than that commit, and calls emit
// with each of its text files that src.Paths admits, and returns their number. Symbolic links,
// submodules and files that are not text are not items; a path that is not a relative name, an
// object the remote did not send, an item over the bounds or more items than the bound fail the
// fetch, so a fetch either reads the whole tree or fails. A failed fetch returns an error whose
// text is the rule or the class of answer that stopped it, never the remote's text nor the
// credential.
func FetchGit(ctx context.Context, f *Fence, tlsConf *tls.Config, src GitSource, lim Limits, emit func(Item) error) (int, error) {
	u, err := CheckURL(src.URL)
	if err != nil {
		return 0, err
	}
	if err := CheckRef(src.Ref); err != nil {
		return 0, err
	}
	for _, p := range src.Paths {
		if err := CheckPattern(p); err != nil {
			return 0, err
		}
	}
	auth, err := basicAuth(src.Credential)
	if err != nil {
		return 0, err
	}
	r := NewRemote(f, tlsConf, lim.MaxBytes)

	gitMu.Lock()
	defer gitMu.Unlock()
	for _, scheme := range []string{"file", "ssh", "git", "http"} {
		client.InstallProtocol(scheme, nil) // rule 5: https through the fence, nothing else
	}
	client.InstallProtocol("https", githttp.NewClient(r.Client))

	var repo *git.Repository
	for _, ref := range []plumbing.ReferenceName{plumbing.NewBranchReferenceName(src.Ref), plumbing.NewTagReferenceName(src.Ref)} {
		repo, err = git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{
			URL: u.String(), Auth: auth, ReferenceName: ref, SingleBranch: true, Depth: 1, Tags: git.NoTags,
		})
		if err == nil || !refMissing(err) || r.Tripped() != nil {
			break
		}
	}
	if err != nil {
		return 0, failure(ctx, r, src.Ref, err)
	}
	if t := r.Tripped(); t != nil {
		return 0, t // a bound passed after the library had read what it needed
	}
	commit, err := headCommit(repo)
	if err != nil {
		return 0, errors.New("connector: the fetched ref does not name a commit")
	}
	tree, err := commit.Tree()
	if err != nil {
		return 0, errNotWhole
	}
	w := &walker{repo: repo, paths: src.Paths, lim: lim, emit: emit}
	if err := w.tree(tree, "", 0); err != nil {
		if rf := (*Refusal)(nil); errors.As(err, &rf) {
			return 0, rf
		}
		if w.emitErr != nil {
			return 0, fmt.Errorf("connector: the hub did not take an item: %w", w.emitErr)
		}
		return 0, errNotWhole
	}
	return w.count, nil
}

// walker reads a fetched tree itself rather than through the library's file iterator, which
// ends a walk early, without an error, at a directory the remote did not send.
type walker struct {
	repo    *git.Repository
	paths   []string
	lim     Limits
	emit    func(Item) error
	emitErr error
	count   int
}

func (w *walker) tree(t *object.Tree, base string, depth int) error {
	if depth > MaxDepth {
		return refuse("8", "the repository nests more than %d directories", MaxDepth)
	}
	for _, e := range t.Entries {
		name := e.Name
		if base != "" {
			name = base + "/" + e.Name
		}
		if strings.Contains(e.Name, "/") {
			return refuse("7", "a tree entry holds a '/'")
		}
		if err := CleanPath(name); err != nil {
			return err
		}
		switch e.Mode {
		case filemode.Dir:
			sub, err := w.repo.TreeObject(e.Hash)
			if err != nil {
				return errNotWhole
			}
			if err := w.tree(sub, name, depth+1); err != nil {
				return err
			}
		case filemode.Regular, filemode.Executable, filemode.Deprecated:
			if err := w.file(name, e.Hash); err != nil {
				return err
			}
		default:
			// Rule 7: a symbolic link is not followed and a submodule is not fetched; neither
			// is an item.
		}
	}
	return nil
}

func (w *walker) file(name string, h plumbing.Hash) error {
	if !Matches(w.paths, name) {
		return nil
	}
	blob, err := w.repo.BlobObject(h)
	if err != nil {
		return errNotWhole
	}
	if blob.Size > w.lim.MaxItemBytes {
		return refuse("8", "the file %s is larger than %d bytes", name, w.lim.MaxItemBytes)
	}
	rd, err := blob.Reader()
	if err != nil {
		return errNotWhole
	}
	content, err := io.ReadAll(io.LimitReader(rd, w.lim.MaxItemBytes+1))
	_ = rd.Close()
	if err != nil {
		return errNotWhole
	}
	if int64(len(content)) > w.lim.MaxItemBytes {
		return refuse("8", "the file %s is larger than %d bytes", name, w.lim.MaxItemBytes)
	}
	if len(content) == 0 || !IsText(content) {
		return nil
	}
	if w.count++; w.count > w.lim.MaxItems {
		return refuse("8", "the repository holds more than %d items", w.lim.MaxItems)
	}
	if err := w.emit(Item{Path: name, Content: content}); err != nil {
		w.emitErr = err
		return err
	}
	return nil
}

// basicAuth reads the credential: "user:token", or a token with the user git; none for a
// public repository.
func basicAuth(cred []byte) (transport.AuthMethod, error) {
	c := strings.TrimSpace(string(cred))
	switch {
	case c == "":
		return nil, nil
	case len(cred) > MaxCredentialBytes || strings.IndexFunc(c, unicode.IsControl) >= 0:
		return nil, errors.New("connector: the credential file is not one line of at most 4 KiB")
	}
	user, token, ok := strings.Cut(c, ":")
	if !ok {
		user, token = "git", c
	}
	return &githttp.BasicAuth{Username: user, Password: token}, nil
}

func refMissing(err error) bool {
	return errors.Is(err, git.NoMatchingRefSpecError{}) || errors.Is(err, plumbing.ErrReferenceNotFound)
}

// headCommit returns the commit HEAD names, through an annotated tag.
func headCommit(repo *git.Repository) (*object.Commit, error) {
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	if tag, err := repo.TagObject(head.Hash()); err == nil {
		return tag.Commit()
	}
	return repo.CommitObject(head.Hash())
}

// failure is the reason of a failed clone, from what stopped it, never from the remote's text.
func failure(ctx context.Context, r *Remote, ref string, err error) error {
	if t := r.Tripped(); t != nil {
		return t
	}
	if rf := (*Refusal)(nil); errors.As(err, &rf) {
		return rf
	}
	text := "the remote could not be read"
	switch st := r.Status(); {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		text = "the fetch ran out of time"
	case st == 401 || st == 403:
		text = "the remote refused the credential"
	case st == 404:
		text = "the remote has no such repository"
	case refMissing(err):
		text = fmt.Sprintf("the remote has no branch or tag %q", ref)
	case st >= 400:
		text = fmt.Sprintf("the remote answered HTTP %d", st)
	}
	return errors.New("connector: " + text)
}

// Reason is the text of a fetch error without the package's prefix, as the run records it.
func Reason(err error) string {
	return strings.TrimPrefix(err.Error(), "connector: ")
}
