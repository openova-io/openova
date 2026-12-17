// Command opentofu-runtime holds the runtime config of provider-opentofu
// (container package-runtime of its DeploymentRuntimeConfig) to what the
// Sovereign measured on 27 Nov 2026 (CLD-068): the only worker of the
// Workspace controller held one reconcile for 208099 s after a tofu timeout
// kill, and at 500m the container was throttled in a third of its periods.
// It fails on
//
//	workers   no single --max-reconcile-rate=N with N >= minWorkers()
//	timeout   no single --timeout=D (the liveness probe is bound to it)
//	liveness  not exec /bin/sh -c <script>, or the script, run with a stand-in
//	          curl that serves only metricsURL, fails a reconcile at its
//	          deadline D + 30 s or passes a hold past 2 x D on either Workspace
//	          queue, the measured hold, no Workspace queue or no answer
//	cpu       limits.cpu below N x peakMilli() / maxStretch
//	memory    limits.memory below the resident provider + N x one plan
//	read      the runtime config or its container is not found
//	environment  the container takes environment from a Secret or ConfigMap
//	          (envFrom): CLD-171 removed the one it had, cloud-credentials,
//	          which read nothing (no such Secret in its namespace)
//	encryption   no single TF_ENCRYPTION env of the container as a literal
//	          block (CLD-171, contract C6: state and plan encrypted, set once
//	          for the whole pod), or its token is not read with file() from
//	          the key token of a volume of the Secret tokenSecret, or it
//	          declares the unencrypted method or a fallback, or its state and
//	          plan are not each one block with enforced = true (SOV-450: an
//	          unencrypted state is refused, never read); what that
//	          configuration does is held by encryption_test.go, which runs
//	          OpenTofu against a stand-in OpenBao
//
// Known limits: it reads a subset of YAML as text (block mappings and
// sequences, plain or double-quoted scalars, literal block scalars; comment
// and blank lines are dropped, except in the value of TF_ENCRYPTION, which is
// read as written). It runs the script with the host's sh and awk,
// not the image's busybox. Whether the throttling and the queue fall with these
// settings only the Sovereign can show.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const manifest = "clusters/_template/infrastructure/providers/base/provider-opentofu.yaml"

// Measured on the Sovereign on 27 Nov 2026: provider-opentofu v1.1.11, default
// flags, limits cpu 500m and memory 512Mi.
const (
	workspaces      = 24
	pollSeconds     = 600
	reconcilesDone  = 3452   // reconcile_total requeue_after 3449 + requeue 3
	workedSeconds   = 106491 // container start 24 Nov 01:37:32 to the hold 25 Nov 07:12:23
	heldSeconds     = "208099.401290885"
	periodUsec      = 100000
	oldQuotaUsec    = 50000
	nrThrottled     = 230349
	throttledUsec   = 55872664968
	providerRSSKiB  = 155356
	oldMemLimitKiB  = 512 * 1024 // memory.events max 0 and oom 0 with one plan
	graceSeconds    = 30         // crossplane-runtime v2.0.0 reconcileGracePeriod
	maxStretch      = 2          // the most two plans at the peak may be slowed
	metricsURL      = "http://127.0.0.1:8080/metrics"
	workspaceQueue  = "managed/workspace.opentofu.upbound.io"
	namespacedQueue = "managed/workspace.opentofu.m.upbound.io"
)

// minWorkers: 144 reconciles are due an hour and one worker did 116.7.
func minWorkers() int {
	return int(math.Ceil(float64(workspaces) * 3600 / pollSeconds / (float64(reconcilesDone) * 3600 / workedSeconds)))
}

// peakMilli is what the container asked for in a throttled period: the quota
// it used plus the time it was held back, in millicores.
func peakMilli() float64 {
	return (oldQuotaUsec + float64(throttledUsec)/nrThrottled) * 1000 / periodUsec
}

type line struct {
	ind  int
	text string
}

func linesOf(doc string) []line {
	var out []line
	for _, s := range strings.Split(doc, "\n") {
		if t := strings.TrimSpace(s); t != "" && !strings.HasPrefix(t, "#") {
			out = append(out, line{len(s) - len(strings.TrimLeft(s, " ")), t})
		}
	}
	return out
}

// under is the block of ls[i]: the lines after it that are indented deeper.
func under(ls []line, i int) []line {
	if i < 0 {
		return nil
	}
	j := i + 1
	for j < len(ls) && ls[j].ind > ls[i].ind {
		j++
	}
	return ls[i+1 : j]
}

// entry is the index of `k:`, `k: v` or the item `k` at the shallowest
// indentation of ls, or -1.
func entry(ls []line, k string) int {
	top := math.MaxInt
	for _, l := range ls {
		top = min(top, l.ind)
	}
	for i, l := range ls {
		if l.ind == top && (l.text == k+":" || strings.HasPrefix(l.text, k+": ") || l.text == k) {
			return i
		}
	}
	return -1
}

func path(ls []line, keys ...string) []line {
	for _, k := range keys {
		ls = under(ls, entry(ls, k))
	}
	return ls
}

// items are the entries of a block sequence, the `- ` taken off.
func items(ls []line) []string {
	var out []string
	for _, l := range ls {
		if l.ind == ls[0].ind && strings.HasPrefix(l.text, "- ") {
			out = append(out, strings.TrimPrefix(l.text, "- "))
		}
	}
	return out
}

func scalar(ls []line, k string) string {
	i := entry(ls, k)
	if i < 0 {
		return ""
	}
	v, _, _ := strings.Cut(strings.TrimPrefix(ls[i].text, k+":"), " #")
	return strings.Trim(strings.TrimSpace(v), `"`)
}

// settings are the fields of container package-runtime the rules judge.
type settings struct {
	args                                  []string
	cpu, memory, handler, command, script string
	envFrom                               bool              // the container takes envFrom
	encryptionEnvs                        int               // TF_ENCRYPTION entries of its env
	encryption                            string            // the literal value of TF_ENCRYPTION, as written
	mounts                                map[string]string // volumeMounts: mountPath => volume name
	secretVolumes                         map[string]string // volumes of a Secret: volume name => secretName
}

// The state encryption of the pod (CLD-171): the env that holds the
// configuration, and the Secret and key whose file holds the OpenBao token.
const (
	encryptionEnv = "TF_ENCRYPTION"
	tokenSecret   = "tofu-state-token"
	tokenKey      = "token"
)

// tokenFile is the file the key provider reads its token from.
var tokenFile = regexp.MustCompile(`(?m)^\s*token\s*=.*\bfile\("([^"]+)"\)`)

// The enforcement of the encryption (SOV-450): the unencrypted method, a
// fallback block, a state or plan block (its body ends at the first line that
// holds only a closing brace) and the line that enforces it.
var (
	unencryptedMethod = regexp.MustCompile(`\bmethod\s+"unencrypted"`)
	fallbackBlock     = regexp.MustCompile(`(?m)^\s*fallback\s*\{`)
	encryptionTarget  = regexp.MustCompile(`(?ms)^[ \t]*(state|plan)[ \t]*\{(.*?)^[ \t]*\}[ \t]*$`)
	enforcedTrue      = regexp.MustCompile(`(?m)^\s*enforced\s*=\s*true\s*$`)
)

// elements are the entries of a block sequence, each with its lines; the
// `- ` is taken off the first and it is indented as the lines below it.
func elements(ls []line) [][]line {
	var out [][]line
	if len(ls) == 0 {
		return nil
	}
	for i, l := range ls {
		if l.ind == ls[0].ind && strings.HasPrefix(l.text, "- ") {
			out = append(out, append([]line{{l.ind + 2, strings.TrimPrefix(l.text, "- ")}}, under(ls, i)...))
		}
	}
	return out
}

// literalEnv is the value of the env entry name of doc when it is a literal
// block scalar (`value: |`), read from the raw text: comment lines inside it
// stay, the indentation of the block is taken off, trailing blank lines are
// clipped. ok is false when no entry has that name or its value is not a
// literal block.
func literalEnv(doc, name string) (string, bool) {
	ls := strings.Split(doc, "\n")
	for i := 0; i+1 < len(ls); i++ {
		if strings.TrimSpace(ls[i]) != "- name: "+name {
			continue
		}
		head := ls[i+1]
		if strings.TrimSpace(head) != "value: |" {
			return "", false
		}
		ind := len(head) - len(strings.TrimLeft(head, " "))
		var body []string
		left := math.MaxInt
		for _, b := range ls[i+2:] {
			if strings.TrimSpace(b) == "" {
				body = append(body, "")
				continue
			}
			bi := len(b) - len(strings.TrimLeft(b, " "))
			if bi <= ind {
				break
			}
			left = min(left, bi)
			body = append(body, b)
		}
		for len(body) > 0 && body[len(body)-1] == "" {
			body = body[:len(body)-1]
		}
		var out strings.Builder
		for _, b := range body {
			if b != "" {
				b = b[left:]
			}
			out.WriteString(b + "\n")
		}
		return out.String(), out.Len() > 0
	}
	return "", false
}

func read(text string) (settings, []string) {
	var s settings
	var drc []line
	var raw string
	for _, doc := range strings.Split(text, "\n---\n") {
		if ls := linesOf(doc); entry(ls, "kind: DeploymentRuntimeConfig") >= 0 && scalar(path(ls, "metadata"), "name") == "provider-opentofu" {
			drc, raw = ls, doc
		}
	}
	pod := path(drc, "spec", "deploymentTemplate", "spec", "template", "spec")
	cs := path(pod, "containers")
	c := under(cs, entry(cs, "- name: package-runtime"))
	if len(c) == 0 {
		return s, []string{"read: no container package-runtime of a DeploymentRuntimeConfig provider-opentofu in " + manifest}
	}
	s.args = items(path(c, "args"))
	lim := path(c, "resources", "limits")
	s.cpu, s.memory = scalar(lim, "cpu"), scalar(lim, "memory")
	probe := path(c, "livenessProbe")
	for _, h := range []string{"exec", "httpGet", "tcpSocket", "grpc"} {
		if entry(probe, h) >= 0 {
			s.handler += h
		}
	}
	cmd := path(probe, "exec", "command")
	var words []string
	for i, it := range items(cmd) {
		if it != "|" || i != 2 {
			words = append(words, it)
			continue
		}
		block := under(cmd, entry(cmd, "- |"))
		left := math.MaxInt
		for _, l := range block {
			left = min(left, l.ind)
		}
		for _, l := range block {
			s.script += strings.Repeat(" ", l.ind-left) + l.text + "\n"
		}
	}
	s.command = strings.Join(words, " ")
	s.envFrom = entry(c, "envFrom") >= 0
	for _, it := range items(path(c, "env")) {
		if it == "name: "+encryptionEnv {
			s.encryptionEnvs++
		}
	}
	s.encryption, _ = literalEnv(raw, encryptionEnv)
	s.mounts, s.secretVolumes = map[string]string{}, map[string]string{}
	for _, m := range elements(path(c, "volumeMounts")) {
		s.mounts[scalar(m, "mountPath")] = scalar(m, "name")
	}
	for _, v := range elements(path(pod, "volumes")) {
		if n := scalar(path(v, "secret"), "secretName"); n != "" {
			s.secretVolumes[scalar(v, "name")] = n
		}
	}
	return s, nil
}

func flag(args []string, name string) (string, int) {
	v, n := "", 0
	for _, a := range args {
		if rest, ok := strings.CutPrefix(a, name+"="); ok {
			v, n = rest, n+1
		}
	}
	return v, n
}

// quantity reads a quantity with the first of the suffixes it ends in (in
// order) and multiplies it by that suffix's factor.
func quantity(q string, suffixes []string, factors ...float64) (float64, bool) {
	for i, suffix := range suffixes {
		if rest, ok := strings.CutSuffix(q, suffix); ok {
			v, err := strconv.ParseFloat(rest, 64)
			return v * factors[i], err == nil
		}
	}
	return 0, false
}

// probeRun runs the script as the kubelet does, with a curl that answers only
// metricsURL; metrics "" means /metrics does not answer. It returns the status.
func probeRun(script, metrics string) (int, error) {
	dir, err := os.MkdirTemp("", "opentofu-runtime-")
	if err != nil {
		return -1, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	stub := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = '" + metricsURL + "' ] && ok=1; done\n" +
		"[ -n \"$ok\" ] && [ -f \"$STUB_METRICS\" ] || exit 7\ncat \"$STUB_METRICS\"\n"
	// #nosec G306 -- the stand-in curl must be executable; it lives in a temporary folder of this run
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(stub), 0o755); err != nil {
		return -1, err
	}
	if metrics != "" {
		if err := os.WriteFile(filepath.Join(dir, "metrics"), []byte(metrics), 0o600); err != nil {
			return -1, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "STUB_METRICS="+filepath.Join(dir, "metrics"))
	var ee *exec.ExitError
	if err = cmd.Run(); errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}

func metricsText(workspace, namespaced string) string {
	gauge := "workqueue_longest_running_processor_seconds{controller=%q,name=%q} %s\n"
	m := "# TYPE workqueue_longest_running_processor_seconds gauge\n" + fmt.Sprintf(gauge, namespacedQueue, namespacedQueue, namespaced)
	if workspace != "" {
		m += fmt.Sprintf(gauge, workspaceQueue, workspaceQueue, workspace)
	}
	return m + fmt.Sprintf("workqueue_depth{controller=%q,name=%q} 23\n", workspaceQueue, workspaceQueue)
}

func check(s settings) []string {
	var out []string
	n := minWorkers()
	if v, c := flag(s.args, "--max-reconcile-rate"); c != 1 {
		out = append(out, fmt.Sprintf("workers: %d --max-reconcile-rate arguments; one of at least %d is needed", c, n))
	} else if w, err := strconv.Atoi(v); err != nil || w < n {
		out = append(out, fmt.Sprintf("workers: --max-reconcile-rate=%s; %d reconciles are due an hour, at least %d workers are needed", v, workspaces*3600/pollSeconds, n))
	} else {
		n = w
	}
	var timeout time.Duration
	if v, c := flag(s.args, "--timeout"); c != 1 {
		out = append(out, fmt.Sprintf("timeout: %d --timeout arguments; one is needed, the liveness probe is bound to it", c))
	} else if d, err := time.ParseDuration(v); err != nil || d <= 0 {
		out = append(out, "timeout: --timeout="+v+" is not a positive duration")
	} else {
		timeout = d
	}
	out = append(out, checkProbe(s, timeout)...)
	if v, ok := quantity(s.cpu, []string{"m", ""}, 1, 1000); !ok || v < float64(n)*peakMilli()/maxStretch {
		out = append(out, fmt.Sprintf("cpu: limits.cpu %q; %d workers at the measured peak of %.0fm need at least %.0fm", s.cpu, n, peakMilli(), float64(n)*peakMilli()/maxStretch))
	}
	need := providerRSSKiB + float64(n)*(oldMemLimitKiB-providerRSSKiB)
	if v, ok := quantity(s.memory, []string{"Ki", "Mi", "Gi"}, 1, 1024, 1024*1024); !ok || v < need {
		out = append(out, fmt.Sprintf("memory: limits.memory %q (Ki, Mi or Gi); %d workers need at least %.0f MiB", s.memory, n, need/1024))
	}
	return append(out, checkEncryption(s)...)
}

func checkProbe(s settings, timeout time.Duration) []string {
	if s.handler != "exec" || s.command != "/bin/sh -c" || s.script == "" {
		return []string{fmt.Sprintf("liveness: handler %q, command %q; an exec probe /bin/sh -c with a literal script is needed, an HTTP probe cannot see a held worker", s.handler, s.command)}
	}
	if timeout == 0 {
		return []string{"liveness: no --timeout to judge the probe against"}
	}
	deadline := strconv.FormatFloat(timeout.Seconds()+graceSeconds, 'f', 1, 64)
	past := strconv.FormatFloat(2*timeout.Seconds()+1, 'f', 1, 64)
	cases := []struct {
		name, metrics string
		pass          bool
	}{
		{"a reconcile of 12.5 s", metricsText("12.5", "0"), true},
		{"a reconcile at its deadline of " + deadline + " s", metricsText(deadline, deadline), true},
		{"the Workspace queue held " + past + " s", metricsText(past, "0"), false},
		{"the namespaced Workspace queue held " + past + " s", metricsText("0", past), false},
		{"the measured hold of " + heldSeconds + " s", metricsText(heldSeconds, "0"), false},
		{"no Workspace queue listed", metricsText("", "0"), false},
		{"/metrics not answering", "", false},
	}
	var out []string
	for _, c := range cases {
		if code, err := probeRun(s.script, c.metrics); err != nil {
			out = append(out, "liveness: "+c.name+": the script did not run: "+err.Error())
		} else if (code == 0) != c.pass {
			out = append(out, fmt.Sprintf("liveness: %s: the probe exits %d, it must %s", c.name, code, map[bool]string{true: "pass", false: "fail"}[c.pass]))
		}
	}
	return out
}

func run(root string, stdout io.Writer) int {
	b, err := os.ReadFile(filepath.Join(root, manifest)) // #nosec G304 -- a file of the tree under judgement
	if err != nil {
		_, _ = fmt.Fprintln(stdout, "opentofu-runtime: "+err.Error())
		return 2
	}
	s, findings := read(string(b))
	if findings == nil {
		findings = check(s)
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stdout, "opentofu-runtime: "+f)
	}
	if len(findings) > 0 {
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "opentofu-runtime: PASS %s: %s, limits cpu %s memory %s, the liveness probe ends a held reconcile, %s reads its token from Secret %s and is enforced with no fallback\n", manifest, strings.Join(s.args, " "), s.cpu, s.memory, encryptionEnv, tokenSecret)
	return 0
}

func main() {
	wd, err := os.Getwd() // tools/guards, where go run starts
	if err != nil {
		wd = "."
	}
	os.Exit(run(filepath.Join(wd, "..", ".."), os.Stdout))
}

// checkEncryption holds the wiring of the state encryption: no environment
// from an object, one TF_ENCRYPTION as written, and its token read from the
// key token of a volume of the Secret tokenSecret.
func checkEncryption(s settings) []string {
	var out []string
	if s.envFrom {
		out = append(out, "environment: container package-runtime takes envFrom; the pod reads no Secret or ConfigMap as environment (CLD-171 removed cloud-credentials, which named no object of its namespace)")
	}
	if s.encryptionEnvs != 1 || s.encryption == "" {
		return append(out, fmt.Sprintf("encryption: %d env entries %s, literal block %t; one literal block is needed, set once for every Workspace of the pod", s.encryptionEnvs, encryptionEnv, s.encryption != ""))
	}
	files := tokenFile.FindAllStringSubmatch(s.encryption, -1)
	if len(files) != 1 {
		return append(out, fmt.Sprintf("encryption: %s reads its token from %d files with file(); one is needed", encryptionEnv, len(files)))
	}
	p := files[0][1]
	cut := strings.LastIndex(p, "/")
	if cut <= 0 || p[cut+1:] != tokenKey || s.secretVolumes[s.mounts[p[:cut]]] != tokenSecret {
		out = append(out, fmt.Sprintf("encryption: %s reads its token from %q, which is not the key %s of a volume of the Secret %s mounted at its folder", encryptionEnv, p, tokenKey, tokenSecret))
	}
	return append(out, checkEnforced(s.encryption)...)
}

// checkEnforced holds the encryption to enforced with no fallback (SOV-450):
// no unencrypted method, no fallback block, and one state and one plan block,
// each with enforced = true, so an unencrypted state or plan is refused.
func checkEnforced(conf string) []string {
	var out []string
	if unencryptedMethod.MatchString(conf) {
		out = append(out, fmt.Sprintf("encryption: %s declares the unencrypted method; an unencrypted state would be read, and none is left to read (SOV-450)", encryptionEnv))
	}
	if fallbackBlock.MatchString(conf) {
		out = append(out, fmt.Sprintf("encryption: %s has a fallback block; a state that is not ciphertext of the key provider is refused, never read (SOV-450)", encryptionEnv))
	}
	blocks := map[string]int{}
	enforced := map[string]bool{}
	for _, b := range encryptionTarget.FindAllStringSubmatch(conf, -1) {
		blocks[b[1]]++
		enforced[b[1]] = enforcedTrue.MatchString(b[2])
	}
	for _, target := range []string{"state", "plan"} {
		if blocks[target] != 1 || !enforced[target] {
			out = append(out, fmt.Sprintf("encryption: %s has %d %s block(s), enforced %t; one, with enforced = true, is needed, or an unencrypted %s is written (SOV-450)", encryptionEnv, blocks[target], target, enforced[target], target))
		}
	}
	return out
}
