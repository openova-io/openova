// Package nodesshtrust is the subcommand node-ssh-trust: it makes a node of
// the cluster trust the SSH certificate authority of the Sovereign for one
// login, so a session of the access plane signs in to the node with a
// short-lived certificate and no static key.
//
//	sovereign-ops node-ssh-trust [--host /host] [--login catalyst] [--principal acc.guacamole.catalyst] [--namespace catalyst-infra] [--name machine-access]
//
// It reads the public keys of the authority from the ConfigMap the machine
// inventory publishes (key access.auto.tfvars.json, variable
// ssh_ca_public_keys) and, on the node's root mounted at --host:
//   - refuses, before it changes anything, a node whose owner has a certificate
//     authority or principals of his own in sshd's configuration: the drop-in
//     would take their place for every login and cut him off;
//   - creates the login when the node has none: a home and a shell, no
//     password and no sudo;
//   - writes /etc/ssh/catalyst_user_ca.pub (the keys),
//     /etc/ssh/auth_principals/<login> (the one principal a certificate must
//     name) and the drop-in /etc/ssh/sshd_config.d/00-catalyst-node.conf,
//     which trusts the keys and lets the login in with a key alone;
//   - puts one Include of that drop-in in front of /etc/ssh/sshd_config when
//     the distribution's own file does not read the folder (some of the RPM
//     family do not), and keeps the file as it was beside it, once. sshd -T
//     judges the new file before it takes the place of the old one;
//   - checks with sshd -T that sshd reads the result, and puts every file it
//     changed back when sshd does not;
//   - sends SIGHUP to the running sshd, so it reads the files.
//
// The commands run in the node's root (chroot): the node's own useradd and
// sshd. A file that already holds the right bytes is not rewritten. A
// ConfigMap that is not there yet, or that holds no key yet, is transient
// (exit 75): the inventory publishes it once the authority exists. A key that
// is not an SSH public key fails the run and changes nothing.
package nodesshtrust

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	usage = "usage: node-ssh-trust [--host <dir>] [--login <name>] [--principal <name>] [--namespace <ns>] [--name <configmap>]"
	// Key and Variable name the document of the ConfigMap and the list in it.
	Key      = "access.auto.tfvars.json"
	Variable = "ssh_ca_public_keys"
	// The files on the node.
	CAFile         = "/etc/ssh/catalyst_user_ca.pub"
	PrincipalsDir  = "/etc/ssh/auth_principals"
	DropIn         = "/etc/ssh/sshd_config.d/00-catalyst-node.conf"
	MainFile       = "/etc/ssh/sshd_config"
	KeptMain       = MainFile + ".before-catalyst"
	nextMain       = MainFile + ".catalyst-next"
	PIDFile        = "/run/sshd.pid"
	privilegeSep   = "/run/sshd"
	useradd        = "/usr/sbin/useradd"
	sshd           = "/usr/sbin/sshd"
	maxPublicKeys  = 8
	maxDocumentLen = 64 << 10
)

var (
	login     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	principal = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,253}$`)
	keyType   = regexp.MustCompile(`^(ssh|ecdsa|sk)-[a-z0-9@.-]+$`)
)

// serviceAccount is where Kubernetes mounts the Pod's token and the
// cluster's certificate authority; a test points it at its own directory.
var serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// run runs name with args in the root directory root and returns what it
// printed; a test replaces it.
var run = func(ctx context.Context, root, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- useradd or sshd of the node, with a checked login
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	return cmd.CombinedOutput()
}

// signal sends sig to the process pid; a test replaces it.
var signal = syscall.Kill

// config is what the flags of node-ssh-trust say.
type config struct {
	host, login, principal, namespace, name string
}

func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	set := flag.NewFlagSet("node-ssh-trust", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&c.host, "host", "/host", "the node's root directory")
	set.StringVar(&c.login, "login", "catalyst", "the login a certificate signs in as")
	set.StringVar(&c.principal, "principal", "acc.guacamole.catalyst", "the principal a certificate must name")
	set.StringVar(&c.namespace, "namespace", "catalyst-infra", "the namespace of the ConfigMap of the authority")
	set.StringVar(&c.name, "name", "machine-access", "the ConfigMap of the authority")
	if err := set.Parse(args); err != nil || set.NArg() != 0 || !filepath.IsAbs(c.host) || c.namespace == "" || c.name == "" {
		return c, errors.New(usage)
	}
	if !login.MatchString(c.login) || c.login == "root" {
		return c, fmt.Errorf("login %q: a login of the node other than root, as useradd takes it", c.login)
	}
	if !principal.MatchString(c.principal) {
		return c, fmt.Errorf("principal %q: one name of letters, digits and . _ @ -", c.principal)
	}
	return c, nil
}

// Main reads the keys of the authority from the cluster the Pod runs in and
// makes the node at --host trust them for --login.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	api, err := inCluster()
	if err != nil {
		return nil, err
	}
	data, err := api.configMapData(ctx, c.namespace, c.name)
	if err != nil {
		return nil, err
	}
	keys, err := Keys(data)
	if err != nil {
		return nil, fmt.Errorf("ConfigMap %s/%s: %w", c.namespace, c.name, err)
	}
	return Trust(ctx, c.host, c.login, c.principal, keys)
}

// Keys returns the public keys of the authority in the data of the
// ConfigMap, each as "type base64". No key yet is transient; a document that
// is not the inventory's, or a key that is not an SSH public key, is an error.
func Keys(data map[string]string) ([]string, error) {
	doc, ok := data[Key]
	if !ok {
		return nil, fmt.Errorf("no key %s", Key)
	}
	if len(doc) > maxDocumentLen {
		return nil, fmt.Errorf("key %s holds more than %d bytes", Key, maxDocumentLen)
	}
	var v map[string][]string
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		return nil, fmt.Errorf("key %s: %w", Key, err)
	}
	list, ok := v[Variable]
	if !ok {
		return nil, fmt.Errorf("key %s has no variable %s", Key, Variable)
	}
	if len(list) == 0 {
		return nil, ops.Transient(fmt.Errorf("variable %s holds no key of the authority yet", Variable))
	}
	if len(list) > maxPublicKeys {
		return nil, fmt.Errorf("variable %s holds %d keys, more than %d", Variable, len(list), maxPublicKeys)
	}
	keys := make([]string, 0, len(list))
	for i, line := range list {
		k, err := publicKey(line)
		if err != nil {
			return nil, fmt.Errorf("variable %s, key %d: %w", Variable, i, err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// publicKey checks that line is an SSH public key in the form of
// authorized_keys, "type base64 [comment]", whose blob names its own type,
// and returns it without the comment.
func publicKey(line string) (string, error) {
	f := strings.Fields(line)
	if len(f) < 2 || !keyType.MatchString(f[0]) {
		return "", errors.New("not an SSH public key: no type and no base64 blob")
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return "", fmt.Errorf("not an SSH public key: %w", err)
	}
	if len(blob) < 4 {
		return "", errors.New("not an SSH public key: a blob too short")
	}
	n := binary.BigEndian.Uint32(blob[:4])
	if int64(n) > int64(len(blob)-4) || string(blob[4:4+n]) != f[0] {
		return "", fmt.Errorf("not an SSH public key: the blob is not of type %s", f[0])
	}
	return f[0] + " " + f[1], nil
}

// Files returns the three files that make sshd trust keys for login: the
// keys, the principal of login and the drop-in.
func Files(user, princ string, keys []string) []File {
	return []File{
		{Path: CAFile, Body: []byte(strings.Join(keys, "\n") + "\n"), Mode: 0o644},
		{Path: PrincipalsDir + "/" + user, Body: []byte(princ + "\n"), Mode: 0o644},
		{Path: DropIn, Body: []byte("TrustedUserCAKeys " + CAFile + "\nAuthorizedPrincipalsFile " + PrincipalsDir + "/%u\nMatch User " + user + "\n  AuthenticationMethods publickey\n"), Mode: 0o644},
	}
}

// File is a file on the node: its path in the node's root, bytes and mode.
type File struct {
	Path string
	Body []byte
	Mode fs.FileMode
}

// was is what a file held before Trust wrote it.
type was struct {
	path    string
	existed bool
	body    []byte
	mode    fs.FileMode
}

// Trust makes the node whose root is host trust keys for user with the
// principal princ, as the package says.
func Trust(ctx context.Context, host, user, princ string, keys []string) ([]string, error) {
	var evidence []string
	if err := refuseOwners(ctx, host, user); err != nil {
		return nil, err
	}
	own, err := include(host)
	if err != nil {
		return nil, err
	}
	ev, err := ensureLogin(ctx, host, user)
	if err != nil {
		return nil, err
	}
	evidence = append(evidence, ev)
	var changed []was
	for _, f := range append(Files(user, princ, keys), own...) {
		if f.Path == MainFile {
			if err := judge(ctx, host, user, f); err != nil {
				return nil, errors.Join(err, restore(host, changed))
			}
		}
		w, done, err := place(host, f)
		if err != nil {
			return nil, errors.Join(err, restore(host, changed))
		}
		if !done {
			evidence = append(evidence, f.Path+" holds the right bytes")
			continue
		}
		changed = append(changed, w)
		evidence = append(evidence, f.Path+" written")
	}
	ev, err = check(ctx, host, user)
	if err != nil {
		return nil, errors.Join(err, restore(host, changed))
	}
	evidence = append(evidence, ev)
	// sshd is signalled on every run, also when no file changed: a run cut
	// between the write and the signal leaves the right files and an sshd
	// that has not read them.
	ev, err = reload(host)
	if err != nil {
		return nil, err
	}
	return append(evidence, ev), nil
}

// include returns the files that make sshd read the drop-in on a node whose
// own configuration does not: the node's file as it was, unless a run before
// kept one, and that file with one Include in front. The Include names the
// drop-in alone: no other file of the folder begins to count. A node without
// the file has sshd's own, and sshd -T judges it.
func include(host string) ([]File, error) {
	to := filepath.Join(host, MainFile)
	info, err := os.Stat(to)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(to) // #nosec G304 -- sshd's own configuration under the mounted root
	if err != nil {
		return nil, err
	}
	if includesDropIn(string(body)) {
		return nil, nil
	}
	with := File{Path: MainFile, Body: append([]byte("Include "+DropIn+"\n"), body...), Mode: info.Mode().Perm()}
	if _, err := os.Lstat(filepath.Join(host, KeptMain)); err == nil {
		return []File{with}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return []File{{Path: KeptMain, Body: body, Mode: info.Mode().Perm()}, with}, nil
}

// includesDropIn says whether the configuration config reads the drop-in for
// every session: an Include before the first Match, one of whose patterns
// names it. sshd reads a pattern without a folder in /etc/ssh.
func includesDropIn(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		f := words(line)
		if len(f) == 0 {
			continue
		}
		switch strings.ToLower(f[0]) {
		case "match":
			return false
		case "include":
			for _, p := range f[1:] {
				if !path.IsAbs(p) {
					p = path.Join(path.Dir(MainFile), p)
				}
				if ok, err := path.Match(p, DropIn); err == nil && ok {
					return true
				}
			}
		}
	}
	return false
}

// ensureLogin creates user on the node when its /etc/passwd has no such
// login: a home and a shell, the password field "*" that no password matches
// and no group beyond its own, so no sudo.
func ensureLogin(ctx context.Context, host, user string) (string, error) {
	passwd, err := os.ReadFile(filepath.Join(host, "etc", "passwd")) // #nosec G304 -- the node's /etc/passwd under the mounted root
	if err != nil {
		return "", fmt.Errorf("read the node's /etc/passwd: %w", err)
	}
	for _, line := range strings.Split(string(passwd), "\n") {
		if strings.HasPrefix(line, user+":") {
			return "login " + user + " exists", nil
		}
	}
	if out, err := run(ctx, host, useradd, "--create-home", "--shell", "/bin/bash", "--password", "*", user); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", useradd, user, err, strings.TrimSpace(string(out)))
	}
	return "login " + user + " created", nil
}

// place writes f under host unless it holds f's bytes and mode already, and
// returns what the path held before and whether it wrote.
func place(host string, f File) (was, bool, error) {
	to := filepath.Join(host, f.Path)
	w := was{path: f.Path}
	if info, err := os.Lstat(to); err == nil {
		if !info.Mode().IsRegular() {
			return w, false, fmt.Errorf("%s is not a regular file", f.Path)
		}
		body, err := os.ReadFile(filepath.Clean(to))
		if err != nil {
			return w, false, err
		}
		if bytes.Equal(body, f.Body) && info.Mode().Perm() == f.Mode {
			return w, false, nil
		}
		w.existed, w.body, w.mode = true, body, info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return w, false, err
	}
	// #nosec G301 -- sshd reads the principals file as the login, so its directory is world-readable like /etc/ssh.
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return w, false, err
	}
	if err := write(to, f.Body, f.Mode); err != nil {
		return w, false, err
	}
	return w, true, nil
}

// restore puts back what the changed files held, the last one first.
func restore(host string, changed []was) error {
	var errs []error
	for i := len(changed) - 1; i >= 0; i-- {
		w, to := changed[i], filepath.Join(host, changed[i].path)
		if w.existed {
			errs = append(errs, write(to, w.body, w.mode))
		} else if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// judge lets the node's sshd read f, its new configuration, beside the one in
// use, and fails unless check takes it. So a run that is cut off never leaves
// a configuration sshd does not start with, as an sshd older than 8.2, which
// does not know Include, would not.
func judge(ctx context.Context, host, user string, f File) error {
	to := filepath.Join(host, nextMain)
	if err := write(to, f.Body, f.Mode); err != nil {
		return err
	}
	_, err := check(ctx, host, user, "-f", nextMain)
	return errors.Join(err, os.Remove(to))
}

// settings are the lines the node's sshd -T shows for a session of user; args
// go in front of its own.
func settings(ctx context.Context, host, user string, args ...string) ([]string, error) {
	// #nosec G301 -- the privilege separation directory of sshd, as its own unit creates it.
	if err := os.MkdirAll(filepath.Join(host, privilegeSep), 0o755); err != nil {
		return nil, err
	}
	out, err := run(ctx, host, sshd, append(args, "-T", "-C", "user="+user+",host=localhost,addr=127.0.0.1")...)
	if err != nil {
		return nil, fmt.Errorf("%s -T: %w: %s", sshd, err, strings.TrimSpace(string(out)))
	}
	return strings.Split(string(out), "\n"), nil
}

// check runs the node's sshd -T for a session of user and fails unless the
// configuration it reads trusts the keys, takes the principals file and lets
// user in with a key alone.
func check(ctx context.Context, host, user string, args ...string) (string, error) {
	out, err := settings(ctx, host, user, args...)
	if err != nil {
		return "", err
	}
	lines := map[string]bool{}
	for _, l := range out {
		lines[strings.TrimSpace(l)] = true
	}
	for _, want := range []string{
		"trustedusercakeys " + CAFile,
		"authorizedprincipalsfile " + PrincipalsDir + "/%u",
		"authenticationmethods publickey",
	} {
		if !lines[want] {
			return "", fmt.Errorf("%s -T does not read %q: another setting comes first", sshd, want)
		}
	}
	return "sshd -T reads the trust for " + user, nil
}

// reload sends SIGHUP to the sshd whose pid the node's pid file holds. The
// node's /proc tells that the pid is a running sshd; without one the next
// sshd reads the files when it starts.
func reload(host string) (string, error) {
	b, err := os.ReadFile(filepath.Join(host, PIDFile)) // #nosec G304 -- the pid file of sshd under the mounted root
	if errors.Is(err, fs.ErrNotExist) {
		return "no sshd runs: the next one reads the files", nil
	}
	if err != nil {
		return "", err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return "", fmt.Errorf("%s does not hold a pid: %q", PIDFile, strings.TrimSpace(string(b)))
	}
	comm, err := os.ReadFile(filepath.Join(host, "proc", strconv.Itoa(pid), "comm")) // #nosec G304 -- the name of a pid under the mounted root's /proc
	if err != nil || strings.TrimSpace(string(comm)) != "sshd" {
		return "pid " + strconv.Itoa(pid) + " of " + PIDFile + " is no running sshd: the next one reads the files", nil
	}
	if err := signal(pid, syscall.SIGHUP); err != nil {
		return "", fmt.Errorf("SIGHUP to sshd %d: %w", pid, err)
	}
	return "sshd " + strconv.Itoa(pid) + " reloads", nil
}

// write puts body at to with mode through a hidden temporary file in the
// same directory, renamed over to once its bytes are on disk.
func write(to string, body []byte, mode fs.FileMode) error {
	dir, base := filepath.Split(to)
	tmp, err := os.CreateTemp(dir, "."+base+".")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(body)
	if werr == nil {
		werr = tmp.Chmod(mode)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), to)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// apiServer reads objects through the Kubernetes API with a bearer token.
type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("node-ssh-trust runs in a Pod: no Kubernetes service address or service account")
	}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, Timeout: 30 * time.Second}}, nil
}

// configMapData returns the data of ConfigMap namespace/name. A missing
// ConfigMap is transient: the inventory that publishes it installs after the
// node's upgrade controller. A refused token (401, 403) is transient too,
// like an unreachable server.
func (a *apiServer) configMapData(ctx context.Context, namespace, name string) (map[string]string, error) {
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/configmaps/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch c := resp.StatusCode; {
	case c == http.StatusNotFound:
		return nil, ops.Transient(fmt.Errorf("GET %s: the ConfigMap is not published yet", path))
	case c == http.StatusUnauthorized || c == http.StatusForbidden || c == http.StatusTooManyRequests || c >= 500:
		return nil, ops.Transient(fmt.Errorf("GET %s: HTTP %d", path, c))
	case c != http.StatusOK:
		return nil, fmt.Errorf("GET %s: HTTP %d", path, c)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*maxDocumentLen)).Decode(&cm); err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	return cm.Data, nil
}
