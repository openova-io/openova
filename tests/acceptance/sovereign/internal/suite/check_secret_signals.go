package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G29, the three secrets signals equal the objects the secrets area
// publishes (CMP-154), in the first region of the run, where the API runs:
//
//  1. Route R18 answers the three signals of the cluster the posture names.
//  2. Each is counted, and every number of it equals what the check counts: the
//     first two with the census of check SEC-G11, the third from the PushSecret
//     and ExternalSecret objects. The read model follows the cluster through
//     informers, so both sides are read again, also after a read that fails,
//     until they agree or the wait ends. The step records why.
//
// A count over its limit does not fail this check: SEC-G11 fails on that. The
// evidence holds counts only, no name of a Secret.
const (
	secretSignalsID   = "CMP-G29" //nolint:gosec // G101: the id of a gate check, not a credential
	secretSignalsPoll = 5 * time.Second

	pushSecrets     = "pushsecrets.external-secrets.io" //nolint:gosec // G101: a resource name, not a credential
	externalSecrets = "externalsecrets.external-secrets.io"

	// staticSecretPeriod is the rotation period that
	// platform/external-secrets/README.md states for a database password and
	// for a Gitea token. No other kind has one.
	staticSecretPeriod = 90 * 24 * time.Hour
)

// secretSignalNames are the signals in the order of the answer.
var secretSignalNames = []string{"unregistered", "reviewsOverdue", "staticOverAge"}

// staticEpoch is the ending the secrets library gives a PushSecret.
var staticEpoch = regexp.MustCompile(`-e([0-9]+)$`)

// censusLine is a line of the census list: a namespace, a name and a type.
var censusLine = regexp.MustCompile(`^[^\t]+\t[^\t]+\t[^\t]*$`)

// secretSignal is one secrets signal as route R18 answers it, or as the check
// counts it.
type secretSignal struct {
	State         string `json:"state"`
	Count         *int   `json:"count"`
	Limit         *int   `json:"limit"`
	Over          *bool  `json:"over"`
	WithoutPeriod *int   `json:"withoutPeriod"`
	Reason        string `json:"reason"`
}

// String is the signal for a message.
func (s secretSignal) String() string {
	over, _ := json.Marshal(s.Over)
	text := fmt.Sprintf("%s, count %v, limit %v, over %s, without a period %v", s.State, accessValue(s.Count), accessValue(s.Limit), over, accessValue(s.WithoutPeriod))
	if s.Reason != "" {
		text += ": " + s.Reason
	}
	return text
}

// countedSecrets is a signal the check counted.
func countedSecrets(n, limit int) *secretSignal {
	over := n > limit
	return &secretSignal{State: "counted", Count: &n, Limit: &limit, Over: &over}
}

type secretSignalsCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the read model to agree with the objects
	poll    time.Duration // the pause between two reads of the wait
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error // a pause of the wait; a test advances its clock instead
}

func init() {
	RegisterCheck(secretSignalsCheck{kubectl: kube.Region.Run, wait: complianceWait, poll: secretSignalsPoll, now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}})
}

func (secretSignalsCheck) ID() string { return secretSignalsID }

func (c secretSignalsCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no --repo-root, so the register cannot be read")
	}
	region := cc.Regions[0]
	var cluster string
	read := func() (map[string]*secretSignal, error) {
		var a struct {
			Items []struct {
				Cluster string                   `json:"cluster"`
				Secrets map[string]*secretSignal `json:"secrets"`
			} `json:"items"`
		}
		if _, err := cc.API.Get(ctx, base+"/clusters", &a); err != nil {
			return nil, err
		}
		for _, it := range a.Items {
			if it.Cluster != cluster {
				continue
			}
			for _, name := range secretSignalNames {
				if it.Secrets[name] == nil {
					return nil, fmt.Errorf("R18 answers no secrets signal %s for cluster %s", name, cluster)
				}
			}
			return it.Secrets, nil
		}
		return nil, fmt.Errorf("R18 lists no cluster %s", cluster)
	}
	if !checkStep(rec, secretSignalsID, 1, "route R18 answers the three secrets signals of the cluster of region "+region.ID+" (GET .../compliance/posture, GET .../compliance/clusters)", func(ev Evidence) error {
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		signals, err := read()
		ev["cluster"], ev["secrets"] = cluster, signals
		return err
	}) {
		return nil
	}
	// agree reads R18 and the objects once and compares the signals with them.
	agree := func(ev Evidence) error {
		signals, err := read()
		if err != nil {
			return err
		}
		own, err := c.count(ctx, cc.RepoRoot, region)
		if err != nil {
			return err
		}
		ev["secrets"], ev["counts"] = signals, own
		var wrong []string
		for _, name := range secretSignalNames {
			if !equalSecrets(signals[name], own[name]) {
				wrong = append(wrong, fmt.Sprintf("the signal %s answers %s; the objects of region %s give %s", name, signals[name], region.ID, own[name]))
			}
		}
		return errors.Join(errorsOf(wrong)...)
	}
	checkStep(rec, secretSignalsID, 2, "each secrets signal of R18 equals the count of the objects of region "+region.ID+" and of the exception register", func(ev Evidence) error {
		deadline := c.now().Add(c.wait)
		var again []string // the reasons of the reads that were read again
		for reads := 1; ; reads++ {
			err := agree(ev)
			ev["reads"] = reads
			left := deadline.Sub(c.now())
			if err == nil || left <= 0 {
				return err
			}
			again = append(again, err.Error())
			ev["readAgain"] = again
			if serr := c.sleep(ctx, min(left, c.poll)); serr != nil {
				return errors.Join(err, serr)
			}
		}
	})
	return nil
}

// equalSecrets reports whether the answer is counted and holds every number of
// own, which the check counted.
func equalSecrets(answer, own *secretSignal) bool {
	same := func(a, b *int) bool { return b == nil || a != nil && *a == *b }
	return answer.State == own.State && same(answer.Count, own.Count) && same(answer.Limit, own.Limit) &&
		answer.Over != nil && *answer.Over == *own.Over && same(answer.WithoutPeriod, own.WithoutPeriod)
}

// count counts the three signals from the objects of region r and from the
// register of the checkout at root.
func (c secretSignalsCheck) count(ctx context.Context, root string, r kube.Region) (map[string]*secretSignal, error) {
	// The evidence of the census holds the names of the unmatched Secrets: it
	// stays here. A census that judged a Secret fails only on more unmatched
	// Secrets than the register allows, which is a count like any other.
	census := Evidence{}
	err := secCensusCheck{kubectl: c.censusList}.region(ctx, root, r, census)
	if judged, _ := census["judged"].(int); judged == 0 {
		return nil, err
	}
	unmatched, _ := census["unmatched_count"].(int)
	allowed, _ := census["allowed_unmatched"].(int)
	overdue, _ := census["past_review"].([]string)

	pushed, err := c.list(ctx, r, pushSecrets, "-l", "secrets.openova.io/library=secrets-lib")
	if err != nil {
		return nil, err
	}
	external, err := c.list(ctx, r, externalSecrets)
	if err != nil {
		return nil, err
	}
	return map[string]*secretSignal{
		"unregistered":   countedSecrets(unmatched, allowed),
		"reviewsOverdue": countedSecrets(len(overdue), 0),
		"staticOverAge":  staticOverAge(pushed, external, c.now()),
	}, nil
}

// censusList is kubectl for the census. It refuses a list of Secrets that has a
// line the census cannot read, because the census quotes such a line.
func (c secretSignalsCheck) censusList(r kube.Region, ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
	out, err := c.kubectl(r, ctx, in, args...)
	if err != nil || args[1] != "secrets" {
		return out, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" && !censusLine.MatchString(line) {
			return nil, fmt.Errorf("[%s] a line of the list of Secrets is not a namespace, a name and a type", r.ID)
		}
	}
	return out, nil
}

// list reads every object of a resource of region r.
func (c secretSignalsCheck) list(ctx context.Context, r kube.Region, resource string, args ...string) ([]kube.Object, error) {
	out, err := c.kubectl(r, ctx, nil, append([]string{"get", resource, "-A", "-o", "json"}, args...)...)
	if err != nil {
		if strings.Contains(err.Error(), notServed) {
			return nil, fmt.Errorf("region %s does not serve %s", r.ID, resource)
		}
		return nil, fmt.Errorf("[%s] the %s: %v", r.ID, resource, err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("[%s] the %s are not JSON: %v", r.ID, resource, err)
	}
	return l.Items, nil
}

// staticOverAge counts the static secrets older than their period at now. The
// PushSecrets of one namespace that differ only in the epoch are one static
// secret, as old as the object of its highest epoch. The kind follows from the
// namespace and the name, and from the ExternalSecret of that name, never from
// the Secret the PushSecret selects: one pushed from a generator selects none.
func staticOverAge(pushed, external []kube.Object, now time.Time) *secretSignal {
	hasPeriod := map[string]bool{"flux-system/gitea-webhook-token": true}
	for _, o := range external {
		if o.Str("spec", "target", "template", "type") == "kubernetes.io/basic-auth" {
			hasPeriod[o.Namespace()+"/"+o.Name()] = true
		}
	}
	newest, epochs := map[string]kube.Object{}, map[string]uint64{}
	for _, o := range pushed {
		name, epoch := o.Name(), uint64(0)
		if m := staticEpoch.FindStringSubmatch(name); m != nil {
			if n, err := strconv.ParseUint(m[1], 10, 64); err == nil {
				name, epoch = strings.TrimSuffix(name, m[0]), n
			}
		}
		key := o.Namespace() + "/" + name
		if _, held := newest[key]; !held || epoch > epochs[key] {
			newest[key], epochs[key] = o, epoch
		}
	}
	over, withoutPeriod := 0, 0
	for key, o := range newest {
		created, err := time.Parse(time.RFC3339, o.Str("metadata", "creationTimestamp"))
		switch {
		case !hasPeriod[key]:
			withoutPeriod++
		case err != nil || now.Sub(created) > staticSecretPeriod:
			over++
		}
	}
	s := countedSecrets(over, 0)
	s.WithoutPeriod = &withoutPeriod
	return s
}
