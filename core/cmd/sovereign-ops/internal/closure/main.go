package closure

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

const usage = "usage: closure-copy (--version <v> | --channel <c>) --to <host> --release-path <path> " +
	"(--from <host> [--candidate <id> --candidate-kit <address>] [--proxy-projects <json> [--public-origins <json>] [--xpkg-path <path>]] [--platforms <os/arch>,... [--whole <file>] [--whole-out <file>]] [--node-platforms <os/arch>,...] [--set-channel <c>] [--pack-repo <git address> --git-credentials <dir> [--pack-path <path>]] | --verify-only [--node-platforms <os/arch>,...]) " +
	"[--capabilities <NAME>=<value>,...] [--from-scheme https|http] [--to-scheme https|http] [--from-ca <file>] [--to-ca <file>] [--auth-file <file>]... [--to-login-dir <dir> | --to-auth-file <file>] [--to-dial <host>:<port>]"

// Workers is how many artifacts a run copies at once.
const Workers = 8

// config is what the flags of closure-copy say.
type config struct {
	version, channel, from, to, fromScheme, toScheme, fromCA, toCA, releasePath string
	setChannel, packRepo, packPath, gitCreds, toLoginDir, listCharts            string
	candidate, candidateKit, proxyProjects, publicOrigins, xpkgPath             string
	toDial, toAuthFile                                                          string
	platforms, whole, wholeOut, nodePlatforms, capabilities                     string
	verifyOnly                                                                  bool
	authFiles                                                                   []string
}

type files []string

func (f *files) String() string     { return strings.Join(*f, ",") }
func (f *files) Set(v string) error { *f = append(*f, v); return nil }

// parse reads the flags. --version wins over --channel when both are given
// (the step passes both variables, RELEASE_VERSION empty by default); one of
// them is needed. --verify-only reads only --to and writes nothing, so it is
// refused beside --from, --set-channel or --pack-repo. --list-charts reads the
// bill (on --from, or on --to with --verify-only) and writes only a file, so it
// is refused beside --set-channel or --pack-repo. --candidate and --candidate-kit
// say where a release is staged that is copied to --to, and --proxy-projects,
// --public-origins and --xpkg-path where its artifacts are read, and --platforms
// what is copied of them, so --verify-only refuses them. --node-platforms changes
// no copy but one that lacks a platform, and the check takes it too.
func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	fs := flag.NewFlagSet("closure-copy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.version, "version", "", "the release version: the tag of catalyst-bom")
	fs.StringVar(&c.channel, "channel", "", "the release channel, when --version is empty")
	fs.StringVar(&c.from, "from", "", "the origin registry host")
	fs.StringVar(&c.to, "to", "", "the Sovereign's registry host")
	fs.StringVar(&c.fromScheme, "from-scheme", "https", "https or http")
	fs.StringVar(&c.toScheme, "to-scheme", "https", "https or http")
	fs.StringVar(&c.fromCA, "from-ca", "", "a PEM bundle trusted for every registry that is read, beside the system's")
	fs.StringVar(&c.toCA, "to-ca", "", "a PEM bundle trusted for --to beside the system's")
	fs.StringVar(&c.releasePath, "release-path", "", "REGISTRY_PATH_RELEASE: the path of catalyst-bom and catalyst-kit")
	fs.BoolVar(&c.verifyOnly, "verify-only", false, "check the release on --to and write nothing")
	fs.StringVar(&c.setChannel, "set-channel", "", "move this channel tag on --to to the release, last")
	fs.StringVar(&c.packRepo, "pack-repo", "", "the Git repository that receives the release's provider packs, each under infra/providers/<pack>, as tag v<version>")
	fs.StringVar(&c.packPath, "pack-path", "", "the Sovereign's own provider pack, when the release lists more than one")
	fs.StringVar(&c.gitCreds, "git-credentials", "", "a directory with the files username and password for --pack-repo")
	fs.StringVar(&c.toLoginDir, "to-login-dir", "", "a directory with the files username and password for --to")
	fs.StringVar(&c.toAuthFile, "to-auth-file", "", "a Docker configuration whose login of --to is used for --to alone, where --from has the same name and another login")
	fs.StringVar(&c.toDial, "to-dial", "", "the <host>:<port> where --to is reached, when its name leads to another registry; its certificate is still that of --to")
	fs.Var((*files)(&c.authFiles), "auth-file", "a Docker configuration with registry logins (repeatable)")
	fs.StringVar(&c.listCharts, "list-charts", "", "write the release's chart pins (<chart>\\t<tag> per line) to this file and copy nothing")
	fs.StringVar(&c.candidate, "candidate", "", "the id of the release when it is a candidate that is not promoted; any other value names none")
	fs.StringVar(&c.candidateKit, "candidate-kit", "", "the address <scheme>://<host>/<repository>/<kit> of the candidate's kit, on --from or another registry")
	fs.StringVar(&c.proxyProjects, "proxy-projects", "", "REGISTRY_PROXY_PROJECTS_JSON: the project of each registry whose artifacts the release lists")
	fs.StringVar(&c.publicOrigins, "public-origins", "", "the addresses a registry is read at, in this order, as {\"<registry>\": [\"<scheme>://<host>\"]}, where they are not https://<registry> or the built-in ones of docker.io")
	fs.StringVar(&c.platforms, "platforms", "", "copy the images of other registries for these platforms only, <os>/<architecture>, comma separated; empty: every platform")
	fs.StringVar(&c.whole, "whole", "", "a file with the digests of images that --platforms leaves whole")
	fs.StringVar(&c.wholeOut, "whole-out", "", "write the digests of the images that lie whole on --to to this file, for --whole of the next region")
	fs.StringVar(&c.nodePlatforms, "node-platforms", "", "the platforms of the nodes that pull from --to, as --platforms: an image held without one of them that the release has is copied again, and fails the check")
	fs.StringVar(&c.capabilities, "capabilities", "", "the Sovereign's switches, <NAME>=<value> comma separated: an image of switches that are all false is left out; empty: nothing is")
	fs.StringVar(&c.xpkgPath, "xpkg-path", "", "REGISTRY_PATH_XPKG: the path of the Crossplane packages")
	err := fs.Parse(args)
	bad := err != nil || fs.NArg() != 0 || (c.version == "" && c.channel == "") || c.to == "" || c.releasePath == "" ||
		(c.packPath != "" && c.packRepo == "") || (c.gitCreds != "" && c.packRepo == "") || (c.packRepo != "" && c.gitCreds == "") ||
		((c.publicOrigins != "" || c.xpkgPath != "") && c.proxyProjects == "") ||
		((c.whole != "" || c.wholeOut != "") && c.platforms == "") || (c.platforms != "" && c.listCharts != "") ||
		(c.listCharts != "" && (c.setChannel != "" || c.packRepo != "")) ||
		(c.toLoginDir != "" && c.toAuthFile != "")
	if c.verifyOnly {
		bad = bad || c.from != "" || c.candidate != "" || c.candidateKit != "" || c.proxyProjects != "" || c.platforms != "" || c.setChannel != "" || c.packRepo != ""
	} else {
		bad = bad || c.from == ""
	}
	if bad {
		return c, errors.New(usage)
	}
	return c, nil
}

// staged is the candidate the flags name, or nil: a --candidate that is not a
// candidate's id names a promoted release, also beside the address of a kit that
// was left over. It is read at the kit's own scheme and host: through from when
// they are those of from, else through a registry that trusts --from-ca and gets
// the login held for exactly its host, and over http none. So the login of
// --from never goes to another host, nor in the clear. That other registry is a
// mirror of the origin, whose files are waited for (registry.read), with a line
// to log for each wait.
func (c config) staged(from *registry, logins map[string]string, log io.Writer) (*candidate, error) {
	if !candidateForm.MatchString(c.candidate) {
		return nil, nil
	}
	if c.version == "" {
		return nil, fmt.Errorf("the candidate %s is copied only as the release --version names, and --version is empty: refused", c.candidate)
	}
	if c.candidateKit == "" {
		return nil, fmt.Errorf("the candidate %s is staged beside its kit, and --candidate-kit is empty: refused", c.candidate)
	}
	kit, err := kitAddress("--candidate-kit", c.candidateKit)
	if err != nil {
		return nil, err
	}
	cand := candidateOf(c.candidate, kit)
	if kit.Host == c.from && kit.Scheme == c.fromScheme {
		cand.reg = from
		return cand, nil
	}
	login := ""
	if kit.Scheme == "https" {
		login = logins[kit.Host]
	}
	if cand.reg, err = newRegistry(kit.Host, kit.Scheme, c.fromCA, login); err != nil {
		return nil, err
	}
	cand.reg.fill = log
	return cand, nil
}

// target is the registry of --to: with the login of --to-login-dir or
// --to-auth-file when one is given, else the one held for its host, and dialled
// at --to-dial when its name leads elsewhere.
func (c config) target(logins map[string]string) (*registry, error) {
	login := logins[c.to]
	switch {
	case c.toLoginDir != "":
		l, err := loginDir(c.toLoginDir)
		if err != nil {
			return nil, err
		}
		login = l
	case c.toAuthFile != "":
		own, err := loginsOf([]string{c.toAuthFile})
		if err != nil {
			return nil, err
		}
		if login = own[c.to]; login == "" {
			return nil, fmt.Errorf("the login file %s holds no login of %s", c.toAuthFile, c.to)
		}
	}
	r, err := newRegistry(c.to, c.toScheme, c.toCA, login)
	if err != nil {
		return nil, err
	}
	return r, r.reachedAt(c.toDial)
}

// Main runs closure-copy with the release key of the environment variable
// RELEASE_PUBLIC_KEY_B64.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	stderr = shared(stderr)
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	key, err := parseKey(os.Getenv("RELEASE_PUBLIC_KEY_B64"))
	if err != nil {
		return nil, err
	}
	logins, err := loginsOf(c.authFiles)
	if err != nil {
		return nil, err
	}
	to, err := c.target(logins)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "closure-copy-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	o := Options{Version: c.version, Channel: c.channel, To: to, ReleasePath: c.releasePath, Key: key, VerifyOnly: c.verifyOnly,
		SetChannel: c.setChannel, ListCharts: c.listCharts, Workers: Workers, TempDir: tmp, Log: stderr}
	to.dials.keep = true
	if o.Capabilities, err = release.ParseCapabilities(c.capabilities); err != nil {
		return nil, fmt.Errorf("--capabilities: %w", err)
	}
	if o.Nodes, err = platformsOf("--node-platforms", c.nodePlatforms); err != nil {
		return nil, err
	}
	if !c.verifyOnly {
		if o.From, err = newRegistry(c.from, c.fromScheme, c.fromCA, logins[c.from]); err != nil {
			return nil, err
		}
		if o.Candidate, err = c.staged(o.From, logins, stderr); err != nil {
			return nil, err
		}
		if o.Sources, err = c.sourceRule(o.From, logins); err != nil {
			return nil, err
		}
		if o.Platforms, err = platformsOf("--platforms", c.platforms); err != nil {
			return nil, err
		}
		if o.Whole, err = digestsIn(c.whole); err != nil {
			return nil, err
		}
		o.WholeOut = c.wholeOut
	}
	if c.packRepo != "" {
		login, err := loginDir(c.gitCreds)
		if err != nil {
			return nil, err
		}
		if o.Pack, err = newPackRepo(c.packRepo, c.packPath, login, "git"); err != nil {
			return nil, err
		}
	}
	return Run(ctx, o)
}
