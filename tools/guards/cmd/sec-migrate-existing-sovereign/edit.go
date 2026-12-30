package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// tokenAlphabet is the alphabet of the generated k3s tokens and the Keycloak salt: the
// letters and digits of random_password with special = false.
const tokenAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomToken draws n characters of tokenAlphabet from r, without modulo bias: a byte of
// 248 or more (62 * 4) is thrown away.
func randomToken(r io.Reader, n int) (string, error) {
	out := make([]byte, 0, n)
	buf := make([]byte, 64)
	for len(out) < n {
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", fmt.Errorf("random source: %w", err)
		}
		for _, b := range buf {
			if b < 248 && len(out) < n {
				out = append(out, tokenAlphabet[int(b)%len(tokenAlphabet)])
			}
		}
	}
	return string(out), nil
}

// keyID is the identifier of a seal key: the first 16 hexadecimal characters of the
// SHA-256 of the key's base64 text, as the provisioning hook computes it.
func keyID(key []byte) string {
	sum := sha256.Sum256([]byte(base64.StdEncoding.EncodeToString(key)))
	return hex.EncodeToString(sum[:])[:16]
}

// sealStanza is the seal block of OpenBao for the static key keyID in the node file.
func sealStanza(id string) string {
	return fmt.Sprintf("seal \"static\" {\n  current_key_id = %q\n  current_key    = \"file:///openbao/seal/openbao-seal-%s.key\"\n}\n", id, id)
}

// setTopLevelKey sets key to value (a YAML scalar as written) in the text of a k3s config
// file: a line "key: ..." at column 0 is replaced, otherwise the line is appended. A key
// whose value goes on over indented lines is refused: the edit is line based.
func setTopLevelKey(text, key, value string) (string, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if strings.TrimSpace(text) == "" {
		lines = nil
	}
	want := key + ": " + value
	for i, l := range lines {
		if !strings.HasPrefix(l, key+":") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(l, key+":"))
		if rest == "" || rest == "|" || rest == ">" || (i+1 < len(lines) && strings.HasPrefix(lines[i+1], " ")) {
			return "", fmt.Errorf("key %s has a value over several lines; set it by hand", key)
		}
		lines[i] = want
		return strings.Join(lines, "\n") + "\n", nil
	}
	return strings.Join(append(lines, want), "\n") + "\n", nil
}

// topLevelKey reports whether the config text has the key at column 0.
func topLevelKey(text, key string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, key+":") {
			return true
		}
	}
	return false
}

var envToken = regexp.MustCompile(`(?m)^K3S_TOKEN=.*$`)

// setEnvToken sets K3S_TOKEN in the text of a systemd environment file of k3s, appending
// the line when the file has none.
func setEnvToken(text, token string) string {
	line := "K3S_TOKEN='" + token + "'"
	if envToken.MatchString(text) {
		return envToken.ReplaceAllLiteralString(text, line)
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + line + "\n"
}

var (
	unitFlag      = regexp.MustCompile(`--(token|agent-token)=[^'"\s\\]*`)
	unitSpaceFlag = regexp.MustCompile(`--(token|agent-token)['"]?(\s|\\)`)
)

// setUnitFlags rewrites the values of --token= and --agent-token= in the text of a k3s
// unit file. A flag given in the form "--token value" is refused.
func setUnitFlags(text string, values map[string]string) (string, error) {
	if m := unitSpaceFlag.FindString(text); m != "" {
		return "", fmt.Errorf("the unit gives %s with its value as a separate argument; write it as --flag=value first", strings.TrimRight(m, " \t\n\\'\""))
	}
	var missing error
	out := unitFlag.ReplaceAllStringFunc(text, func(m string) string {
		name := strings.TrimPrefix(m[:strings.Index(m, "=")], "--")
		v, ok := values[name]
		if !ok {
			missing = fmt.Errorf("the unit sets --%s, which this node must not carry", name)
			return m
		}
		return "--" + name + "=" + v
	})
	return out, missing
}

// verifyEtcdSnapshot holds that data is an etcd snapshot whose trailer is the SHA-256 of
// the rest, the rule etcdutl applies before a restore. A snapshot that k3s compressed is
// a zip archive of one such file.
func verifyEtcdSnapshot(name string, data []byte) error {
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return fmt.Errorf("etcd snapshot %s is not a zip archive: %w", name, err)
		}
		if len(zr.File) != 1 {
			return fmt.Errorf("etcd snapshot %s holds %d files, not 1", name, len(zr.File))
		}
		f, err := zr.File[0].Open()
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		var b bytes.Buffer
		if _, err := io.CopyN(&b, f, 1<<34); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("etcd snapshot %s: %w", name, err)
		}
		return verifyEtcdSnapshot(zr.File[0].Name, b.Bytes())
	}
	if len(data) < 512+sha256.Size || len(data)%512 != sha256.Size {
		return fmt.Errorf("etcd snapshot %s (%d bytes) carries no SHA-256 trailer, so it cannot be read back", name, len(data))
	}
	body, trailer := data[:len(data)-sha256.Size], data[len(data)-sha256.Size:]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], trailer) {
		return fmt.Errorf("etcd snapshot %s does not match its SHA-256 trailer", name)
	}
	return nil
}

// verifyRaftSnapshot holds that r is a snapshot of the OpenBao raft store: a gzip tar
// archive whose SHA256SUMS lists meta.json and state.bin with their hashes.
func verifyRaftSnapshot(r io.Reader) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("raft snapshot is not gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	got := map[string]string{}
	var sums []byte
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("raft snapshot is not a tar archive: %w", err)
		}
		hash := sha256.New()
		var b bytes.Buffer
		w := io.Writer(hash)
		if h.Name == "SHA256SUMS" {
			w = &b
		}
		if _, err := io.CopyN(w, tr, 1<<36); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("raft snapshot %s: %w", h.Name, err)
		}
		if h.Name == "SHA256SUMS" {
			sums = b.Bytes()
			continue
		}
		got[h.Name] = hex.EncodeToString(hash.Sum(nil))
	}
	if sums == nil {
		return errors.New("raft snapshot has no SHA256SUMS")
	}
	listed := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		name := strings.TrimPrefix(f[1], "*")
		if got[name] != f[0] {
			return fmt.Errorf("raft snapshot file %s does not match SHA256SUMS", name)
		}
		listed[name] = true
	}
	for _, need := range []string{"meta.json", "state.bin"} {
		if !listed[need] {
			return fmt.Errorf("raft snapshot SHA256SUMS does not list %s", need)
		}
	}
	return nil
}

var policyAssign = regexp.MustCompile(`policy\s*=\s*"`)

// extractPolicy reads the text of policy openbao-config-admin from file data: the
// ConfigMap openbao-seal-config as helm template renders it (the policy is the JSON
// string of `policy = "..."` in initialize.hcl), or the policy's HCL itself.
func extractPolicy(data []byte) (string, error) {
	text := string(data)
	if loc := policyAssign.FindStringIndex(text); loc != nil {
		var p string
		if err := json.NewDecoder(strings.NewReader(text[loc[1]-1:])).Decode(&p); err != nil {
			return "", fmt.Errorf("the policy string of the rendered ConfigMap is not readable: %w", err)
		}
		text = p
	}
	if !strings.Contains(text, `path "`) {
		return "", errors.New("the policy file holds no path rule: give the ConfigMap openbao-seal-config as helm template renders it, or the policy's HCL")
	}
	return text, nil
}

// versionAtLeast compares the version in text ("k3s version v1.33.13+k3s2 (...)") with
// major.minor.patch.
func versionAtLeast(text string, want [3]int) (bool, string, error) {
	m := regexp.MustCompile(`v(\d+)\.(\d+)\.(\d+)`).FindStringSubmatch(text)
	if m == nil {
		return false, "", fmt.Errorf("no version in %q", strings.TrimSpace(text))
	}
	for i := 0; i < 3; i++ {
		n, _ := strconv.Atoi(m[i+1])
		if n != want[i] {
			return n > want[i], m[0], nil
		}
	}
	return true, m[0], nil
}

var tofuAddress = regexp.MustCompile(`^((?:module\.[A-Za-z0-9_-]+\.)*)([A-Za-z0-9_]+)\.([A-Za-z0-9_-]+)(?:\["([^"]*)"\])?$`)

// address is a resource address of OpenTofu.
type address struct {
	Module, Type, Name string
	Key                *string
}

func parseAddress(s string) (address, error) {
	m := tofuAddress.FindStringSubmatch(s)
	if m == nil {
		return address{}, fmt.Errorf("%q is not a resource address", s)
	}
	a := address{Module: strings.TrimSuffix(m[1], "."), Type: m[2], Name: m[3]}
	if strings.HasSuffix(s, "]") {
		k := m[4]
		a.Key = &k
	}
	return a, nil
}

// patchState sets attrs on the resource at addr in the state JSON and raises its serial.
// The import put a placeholder of the value's length into the state, so that no value is
// ever an argument of tofu; attrs carry the real value and the attributes the import leaves
// at the provider's defaults (special = true, no keepers), without which the next plan
// replaces the value. It refuses when a top-level string attribute still holds a value of
// gone, a placeholder the patch was to replace.
func patchState(state []byte, addr string, attrs map[string]any, gone []string) ([]byte, error) {
	a, err := parseAddress(addr)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(state))
	dec.UseNumber()
	var st map[string]any
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("state is not JSON: %w", err)
	}
	serial, ok := st["serial"].(json.Number)
	if !ok {
		return nil, errors.New("state has no serial")
	}
	n, err := serial.Int64()
	if err != nil {
		return nil, fmt.Errorf("state serial %s: %w", serial, err)
	}
	st["serial"] = n + 1
	found := 0
	resources, _ := st["resources"].([]any)
	for _, r := range resources {
		res, _ := r.(map[string]any)
		mod, _ := res["module"].(string)
		if res["mode"] != "managed" || mod != a.Module || res["type"] != a.Type || res["name"] != a.Name {
			continue
		}
		insts, _ := res["instances"].([]any)
		for _, i := range insts {
			inst, _ := i.(map[string]any)
			key, hasKey := inst["index_key"].(string)
			if (a.Key == nil) == hasKey || (a.Key != nil && *a.Key != key) {
				continue
			}
			at, ok := inst["attributes"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s has no attributes in the state", addr)
			}
			for k, v := range attrs {
				at[k] = v
			}
			for k, v := range at {
				if s, ok := v.(string); ok && slices.Contains(gone, s) {
					return nil, fmt.Errorf("%s keeps the placeholder of its import in attribute %s", addr, k)
				}
			}
			found++
		}
	}
	if found != 1 {
		return nil, fmt.Errorf("%s is in the state %d times, not once", addr, found)
	}
	return json.MarshalIndent(st, "", "  ")
}

// kvKeySet returns the sorted key set of a kv listing.
func kvKeySet(keys map[string]bool) []string {
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
