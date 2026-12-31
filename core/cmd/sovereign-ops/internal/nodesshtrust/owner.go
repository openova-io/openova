package nodesshtrust

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// trust holds the two settings of the drop-in that count for every login, and
// the values this program gives them. sshd takes the first value it reads, so
// the drop-in would put out another one that stands behind it.
var trust = map[string]string{
	"trustedusercakeys":        CAFile,
	"authorizedprincipalsfile": PrincipalsDir + "/%u",
}

const (
	maxIncludes = 16 // sshd's own limit of files that include one another
	maxLinks    = 40 // the kernel's limit of links in one path
)

// words splits a line of sshd's configuration as sshd does.
func words(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" \t\r=\"", r) })
}

// owners tells whether the line, in words, is one of the two settings with a
// value that is neither this program's nor "none".
func owners(line []string) bool {
	if len(line) < 2 {
		return false
	}
	ours, ok := trust[strings.ToLower(line[0])]
	return ok && line[1] != ours && !strings.EqualFold(line[1], "none")
}

// refuseOwners fails when somebody signs in to the node with certificates of
// another authority, or by principals of his own: the drop-in would cut him
// off. It changes no file. The files are read first, because sshd -T shows
// only what counts for one login, and a Match can hold the setting for
// another; sshd -T then shows a value that stands in none of them.
func refuseOwners(ctx context.Context, host, user string) error {
	found, err := ownersLine(host, MainFile, 0)
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if found == "" {
		lines, err := settings(ctx, host, user)
		if err != nil {
			return fmt.Errorf("nothing was changed: %w", err)
		}
		for _, l := range lines {
			if w := words(l); owners(w) {
				found = "sshd -T reads " + w[0] + " " + w[1]
				break
			}
		}
	}
	if found == "" {
		return nil
	}
	return errors.New("the node's owner has a setting of his own for signing in with certificates: " + found +
		". The platform's setting would take its place and could cut off everybody who signs in by it, so nothing was changed. " +
		"To repair: give them another way in first, for instance the authority as a line \"cert-authority <its public key>\" in the authorized_keys file of each login, try it, and then take the setting out")
}

// ownersLine names the first line of the node's file, or of one it includes, that
// is an owner's setting, also inside a Match; "" is none.
func ownersLine(host, file string, depth int) (string, error) {
	file, err := inRoot(host, file)
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(filepath.Join(host, file)) // #nosec G304 -- sshd's own configuration under the mounted root
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for i, l := range strings.Split(string(body), "\n") {
		w := words(l)
		if owners(w) {
			return fmt.Sprintf("line %d of %s, %s %s", i+1, file, w[0], w[1]), nil
		}
		if len(w) == 0 || !strings.EqualFold(w[0], "include") || depth == maxIncludes {
			continue
		}
		for _, pattern := range w[1:] {
			if !path.IsAbs(pattern) {
				pattern = path.Join(path.Dir(MainFile), pattern)
			}
			dir, err := inRoot(host, path.Dir(pattern))
			if err != nil {
				return "", err
			}
			list, err := filepath.Glob(filepath.Join(host, dir, path.Base(pattern)))
			if err != nil {
				return "", fmt.Errorf("line %d of %s: %w", i+1, file, err)
			}
			for _, x := range list {
				found, err := ownersLine(host, path.Join(dir, filepath.Base(x)), depth+1)
				if found != "" || err != nil {
					return found, err
				}
			}
		}
	}
	return "", nil
}

// inRoot follows the links of p as the node does: one that begins with / begins
// at the node's root, not at that of this program. The answer is a path of the
// node without a link.
func inRoot(host, p string) (string, error) {
	at, rest, links := "/", strings.Split(p, "/"), 0
	for len(rest) > 0 {
		next := path.Join(at, rest[0])
		rest = rest[1:]
		link, err := os.Readlink(filepath.Join(host, next))
		if err != nil { // no link, or not there: who reads it is told
			at = next
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("%s: too many links", p)
		}
		if path.IsAbs(link) {
			at = "/"
		}
		rest = append(strings.Split(link, "/"), rest...)
	}
	return at, nil
}
