// Package releaselogin is the subcommand release-login (SOV-520). It keeps
// the login that the CronJob release-sync of a region uses to copy a release
// into the region's registry: a system robot of the region's Harbor that may
// push and pull the release project and nothing else (in a region added after
// the hand-over every project, since release-sync fills that registry), and the docker
// config.json of that robot at one entry of the region's OpenBao, the file
// the CronJob's SecretProviderClass mounts. bp-harbor runs it as the Job
// release-sync-login; the Job logs in to OpenBao as the producer
// release-sync-login of bp-openbao, which may write the entry and read its
// version, never a value.
//
// The robot's description names the entry version that holds its login. A
// run whose robot names the entry's current version changes nothing (it only
// corrects the robot's rights or a disabled robot). Any other robot, and a
// missing one, gets a new login: the description is first set to version 0,
// the login is rotated with PATCH /api/v2.0/robots/{id} (a missing robot is
// created with POST /api/v2.0/robots), the entry is written and the
// description is set to the version written. A run cut between two steps
// leaves a robot that names no current version, so the next run starts over.
//
// The login is held in memory for the run only: it is never logged, never in
// an error text and never in the result line.
package releaselogin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

// AdminLoginFile is the file of Harbor's admin password, mounted from
// OpenBao by bp-harbor.adminPasswordVolume (SEC-343).
const AdminLoginFile = "/etc/harbor-admin/HARBOR_ADMIN_PASSWORD"

// descPrefix starts the robot's description; the entry version follows.
const descPrefix = "The push and pull login of the release project, kept by bp-harbor at OpenBao entry version "

// entryField is the field of the entry: the secretKey of the CronJob's
// SecretProviderClass release-sync-registry.
const entryField = "config"

// envNames are the variables of the Job, in the order ConfigFrom reads them.
var envNames = []string{"HARBOR_CORE_URL", "LOCAL_REGISTRY_HOST", "ROBOT_NAME", "ROBOT_PERMISSIONS",
	"OPENBAO_ADDR", "OPENBAO_ROLE", "OPENBAO_JWT_PATH", "OPENBAO_PATH"}

// baoPath is the form of OPENBAO_PATH: segments of a to z, 0 to 9 and -.
var baoPath = regexp.MustCompile(`^[a-z0-9-]+(/[a-z0-9-]+)*$`)

// Access is one right of a robot permission.
type Access struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

// Permission is one permission of a Harbor robot.
type Permission struct {
	Kind      string   `json:"kind"`
	Namespace string   `json:"namespace"`
	Access    []Access `json:"access"`
}

// pushPull is the one set of rights the robot may hold, in norm's order.
var pushPull = []Access{{Resource: "repository", Action: "pull"}, {Resource: "repository", Action: "push"}}

// Config is the Job's configuration.
type Config struct {
	HarborURL, Host, Robot    string
	Permissions               []Permission
	BaoAddr, BaoRole, JWTPath string
	BaoPath                   string
}

// ConfigFrom reads the configuration: every variable is required, the path
// is a path below the mount mounted and the permissions are push and pull on
// one named project or on every project (*).
func ConfigFrom(getenv func(string) string) (Config, error) {
	v := map[string]string{}
	var missing []string
	for _, n := range envNames {
		v[n] = strings.TrimSpace(getenv(n))
		if v[n] == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("the variables %s are empty", strings.Join(missing, ", "))
	}
	if !baoPath.MatchString(v["OPENBAO_PATH"]) {
		return Config{}, fmt.Errorf("OPENBAO_PATH is %q; it must be the path below the mount mounted, segments of a to z, 0 to 9 and -", v["OPENBAO_PATH"])
	}
	c := Config{HarborURL: strings.TrimRight(v["HARBOR_CORE_URL"], "/"), Host: v["LOCAL_REGISTRY_HOST"], Robot: v["ROBOT_NAME"],
		BaoAddr: strings.TrimRight(v["OPENBAO_ADDR"], "/"), BaoRole: v["OPENBAO_ROLE"], JWTPath: v["OPENBAO_JWT_PATH"], BaoPath: v["OPENBAO_PATH"]}
	dec := json.NewDecoder(strings.NewReader(v["ROBOT_PERMISSIONS"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c.Permissions); err != nil {
		return Config{}, fmt.Errorf("ROBOT_PERMISSIONS is not a list of robot permissions: %w", err)
	}
	if err := releaseOnly(c.Permissions); err != nil {
		return Config{}, err
	}
	return c, nil
}

// releaseOnly refuses any permissions but push and pull on one named project or
// on every project (*).
func releaseOnly(p []Permission) error {
	if len(p) != 1 || p[0].Kind != "project" || p[0].Namespace == "" ||
		!reflect.DeepEqual(norm(p)[0].Access, pushPull) {
		return errors.New("ROBOT_PERMISSIONS must be one permission of kind project on one named project, or on *, with the access repository push and repository pull, and nothing else")
	}
	return nil
}

// norm is a copy of p with each access list sorted.
func norm(p []Permission) []Permission {
	out := make([]Permission, len(p))
	for i, x := range p {
		x.Access = append([]Access{}, x.Access...)
		sort.Slice(x.Access, func(a, b int) bool {
			return x.Access[a].Resource+" "+x.Access[a].Action < x.Access[b].Resource+" "+x.Access[b].Action
		})
		out[i] = x
	}
	return out
}

// desc is the robot's description naming the entry version v; 0 names none.
func desc(v int) string { return descPrefix + strconv.Itoa(v) }

// robot is a Harbor robot as the API lists, creates and updates it.
type robot struct {
	ID          int64        `json:"id,omitempty"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Level       string       `json:"level"`
	Duration    int64        `json:"duration"`
	Disable     bool         `json:"disable"`
	Permissions []Permission `json:"permissions"`
}

// wiring is what Main hands a run: the environment, the HTTP client and the
// file of the admin password.
type wiring struct {
	getenv    func(string) string
	client    *http.Client
	adminFile string
}

// production is the wiring of the Job.
// Its client trusts the listener CA of OPENBAO_CA_FILE over https and sends
// the plain Harbor calls as they are.
var production = wiring{getenv: os.Getenv, client: storetls.New(30*time.Second, os.Getenv("OPENBAO_CA_FILE")), adminFile: AdminLoginFile}

// Main runs release-login with the Job's environment; it takes no arguments.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return production.main(ctx, args, stderr)
}

func (w wiring) main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New("usage: release-login")
	}
	c, err := ConfigFrom(w.getenv)
	if err != nil {
		return nil, err
	}
	jwt, err := readFile(c.JWTPath, "the service account token")
	if err != nil {
		return nil, err
	}
	admin, err := readFile(w.adminFile, "the admin password of Harbor")
	if err != nil {
		return nil, err
	}
	return Ensure(ctx, c, w.client, jwt, admin, stderr)
}

// readFile is the trimmed content of the file path, which must not be empty.
func readFile(path, what string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", what, err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s in %s is empty", what, path)
	}
	return s, nil
}

// run is one run of Ensure.
type run struct {
	c        Config
	client   *http.Client
	admin    string
	baoToken string
}

// Ensure keeps the robot and the entry (see the package comment) and
// returns the evidence.
func Ensure(ctx context.Context, c Config, client *http.Client, jwt, admin string, log io.Writer) ([]string, error) {
	r := &run{c: c, client: client, admin: admin}
	if err := r.login(ctx, jwt); err != nil {
		return nil, err
	}
	cur, err := r.version(ctx)
	if err != nil {
		return nil, err
	}
	found, err := r.find(ctx)
	if err != nil {
		return nil, err
	}
	want := robot{Name: c.Robot, Description: desc(0), Level: "system", Duration: -1, Permissions: c.Permissions}
	var secret string
	switch {
	case found == nil:
		if secret, err = r.create(ctx, &want); err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintf(log, "release-login: created the robot %s\n", want.Name)
	case cur == 0 || found.Description != desc(cur):
		want.ID, want.Name = found.ID, found.Name
		if err := r.update(ctx, want); err != nil {
			return nil, err
		}
		if secret, err = r.rotate(ctx, found.ID); err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintf(log, "release-login: rotated the login of the robot %s: the entry mounted/%s at version %d does not hold it\n", want.Name, c.BaoPath, cur)
	default:
		want.ID, want.Name, want.Description = found.ID, found.Name, desc(cur)
		line := "nothing to do: "
		if found.Disable != want.Disable || found.Duration != want.Duration || !reflect.DeepEqual(norm(found.Permissions), norm(want.Permissions)) {
			if err := r.update(ctx, want); err != nil {
				return nil, err
			}
			line = "corrected the rights of the robot: "
		}
		ev := line + r.held(want.Name, cur)
		_, _ = fmt.Fprintf(log, "release-login: %s\n", ev)
		return []string{ev}, nil
	}
	v, err := r.write(ctx, want.Name, secret)
	if err != nil {
		return nil, err
	}
	want.Description = desc(v)
	if err := r.update(ctx, want); err != nil {
		return nil, err
	}
	ev := r.held(want.Name, v)
	_, _ = fmt.Fprintf(log, "release-login: %s\n", ev)
	return []string{ev}, nil
}

// held is the evidence of the robot name whose login is at entry version v.
func (r *run) held(name string, v int) string {
	what := "the project " + r.c.Permissions[0].Namespace
	if r.c.Permissions[0].Namespace == "*" {
		what = "every project"
	}
	return fmt.Sprintf("the robot %s may push and pull %s of %s; its login is at mounted/%s, version %d",
		name, what, r.c.Host, r.c.BaoPath, v)
}

// login logs in to OpenBao with the service account token jwt.
func (r *run) login(ctx context.Context, jwt string) error {
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	in := map[string]string{"role": r.c.BaoRole, "jwt": jwt}
	if err := r.call(ctx, "log in to OpenBao as role "+r.c.BaoRole, http.MethodPost, r.c.BaoAddr+"/v1/auth/kubernetes/login", in, &out, http.StatusOK); err != nil {
		return err
	}
	if out.Auth.ClientToken == "" {
		return fmt.Errorf("log in to OpenBao as role %s: the answer holds no client token", r.c.BaoRole)
	}
	r.baoToken = out.Auth.ClientToken
	return nil
}

// version is the current version of the entry; 0 when there is none.
func (r *run) version(ctx context.Context) (int, error) {
	var out struct {
		Data struct {
			CurrentVersion int `json:"current_version"`
		} `json:"data"`
	}
	// A 404 answer (no entry yet) is not decoded: the version stays 0.
	if err := r.call(ctx, "read the version of mounted/"+r.c.BaoPath, http.MethodGet, r.c.BaoAddr+"/v1/mounted/metadata/"+r.c.BaoPath, nil, &out, http.StatusOK, http.StatusNotFound); err != nil {
		return 0, err
	}
	return out.Data.CurrentVersion, nil
}

// pageSize is the number of robots read per page of the list.
const pageSize = 100

// find is the system robot named c.Robot (the last $ segment of its name),
// or nil; it reads the list page by page up to the first page not full.
func (r *run) find(ctx context.Context) (*robot, error) {
	for page := 1; ; page++ {
		var list []robot
		url := fmt.Sprintf("%s/api/v2.0/robots?page=%d&page_size=%d", r.c.HarborURL, page, pageSize)
		if err := r.call(ctx, "list the robots of Harbor", http.MethodGet, url, nil, &list, http.StatusOK); err != nil {
			return nil, err
		}
		for i := range list {
			n := list[i].Name
			if list[i].Level == "system" && n[strings.LastIndex(n, "$")+1:] == r.c.Robot {
				return &list[i], nil
			}
		}
		if len(list) < pageSize {
			return nil, nil
		}
	}
}

// create creates the robot want and sets its ID and full name; it returns
// the login.
func (r *run) create(ctx context.Context, want *robot) (string, error) {
	var out struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Secret string `json:"secret"`
	}
	if err := r.call(ctx, "create the robot "+want.Name, http.MethodPost, r.c.HarborURL+"/api/v2.0/robots", want, &out, http.StatusCreated); err != nil {
		return "", err
	}
	if out.ID == 0 || out.Name == "" || out.Secret == "" {
		return "", fmt.Errorf("create the robot %s: the answer holds no id, name or login", want.Name)
	}
	want.ID, want.Name = out.ID, out.Name
	return out.Secret, nil
}

// update writes the robot want (its ID and full name set).
func (r *run) update(ctx context.Context, want robot) error {
	return r.call(ctx, "update the robot "+want.Name, http.MethodPut, r.c.HarborURL+"/api/v2.0/robots/"+strconv.FormatInt(want.ID, 10), want, nil, http.StatusOK)
}

// rotate gives the robot id a new login and returns it.
func (r *run) rotate(ctx context.Context, id int64) (string, error) {
	var out struct {
		Secret string `json:"secret"`
	}
	if err := r.call(ctx, "rotate the login of the robot "+strconv.FormatInt(id, 10), http.MethodPatch, r.c.HarborURL+"/api/v2.0/robots/"+strconv.FormatInt(id, 10), map[string]string{"secret": ""}, &out, http.StatusOK); err != nil {
		return "", err
	}
	if out.Secret == "" {
		return "", fmt.Errorf("rotate the login of the robot %d: the answer holds no login", id)
	}
	return out.Secret, nil
}

// write writes the docker config.json of the login at the entry and
// returns the version written.
func (r *run) write(ctx context.Context, name, secret string) (int, error) {
	auth := map[string]map[string]map[string]string{"auths": {r.c.Host: {
		"username": name, "password": secret, "auth": base64.StdEncoding.EncodeToString([]byte(name + ":" + secret))}}}
	cfg, _ := json.Marshal(auth) // a map of strings: Marshal cannot fail
	var out struct {
		Data struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	in := map[string]map[string]string{"data": {entryField: string(cfg)}}
	if err := r.call(ctx, "write mounted/"+r.c.BaoPath, http.MethodPost, r.c.BaoAddr+"/v1/mounted/data/"+r.c.BaoPath, in, &out, http.StatusOK); err != nil {
		return 0, err
	}
	if out.Data.Version < 1 {
		return 0, fmt.Errorf("write mounted/%s: the answer holds no version", r.c.BaoPath)
	}
	return out.Data.Version, nil
}

// call sends in as JSON (nil: no body) and decodes the answer into out (nil:
// none) when its status is one of ok, 404 excepted. OpenBao calls carry the OpenBao token
// once logged in, Harbor calls the admin login. An error names the step and
// the status only, never a body.
func (r *run) call(ctx context.Context, what, method, url string, in, out any, ok ...int) error {
	var body io.Reader = http.NoBody
	if in != nil {
		b, _ := json.Marshal(in) // maps of strings and robots: Marshal cannot fail
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(url, r.c.HarborURL+"/") {
		req.SetBasicAuth("admin", r.admin)
	} else if r.baoToken != "" {
		req.Header.Set("X-Vault-Token", r.baoToken)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	for _, c := range ok {
		if resp.StatusCode != c {
			continue
		}
		if out != nil && c != http.StatusNotFound {
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
				return fmt.Errorf("%s: the answer is not the expected JSON", what)
			}
		}
		return nil
	}
	return fmt.Errorf("%s: the answer is status %d", what, resp.StatusCode)
}
