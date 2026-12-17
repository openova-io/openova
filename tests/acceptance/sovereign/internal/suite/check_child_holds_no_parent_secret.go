package suite

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G06, Child holds no parent secret: after the parent release no
// region of the Sovereign keeps a Secret of the parent's. Each region lists
// its Secrets by name, type and data key, never by value (the go-template
// below prints no value), and fails on a Secret whose name, type or keys
// carry a mark of a parent secret (parentSecretMarks). A region that lists
// no Secret at all fails: a list that was not made shows nothing.
//
// The check changes nothing.
const childNoParentSecretID = "SOV-G06"

// childListTemplate prints one line per Secret: namespace/name, type, keys.
const childListTemplate = `{{range .items}}{{.metadata.namespace}}/{{.metadata.name}} {{.type}}{{range $k, $v := .data}} {{$k}}{{end}}{{"\n"}}{{end}}`

// parentSecretMarks are the marks, lower case, of the parent's secrets, the
// same marks as the custody-proof of sovereign-ops parent-release (steps.go):
// the central DNS key, the pool-manager credential, a parent mailbox
// credential, the parent's TLS and PowerDNS keys, its registry token and its
// bootstrap token. The Sovereign's own PowerDNS, mail and Harbor credentials
// hold none, and the pull secret flux-system/ghcr-pull is allowed.
var parentSecretMarks = []struct{ mark, what string }{
	{"dynadot", "the central DNS key"},
	{"pdm-basic-auth", "a pool-manager credential"},
	{"pdm-basicauth", "a pool-manager credential"},
	{"pdm_basic_auth", "a pool-manager credential"},
	{"pool-domain-manager", "a pool-manager credential"},
	{"parent-mail", "a parent mailbox credential"},
	{"parent-smtp", "a parent mailbox credential"},
	{"sovereign-tls-secrets", "the parent's TLS keys"},
	{"powerdns_api_key", "the parent's PowerDNS key"},
	{"ghcr_pull_token", "the parent's registry token"},
	{"parent-bootstrap", "the parent's bootstrap token"},
}

// allowedChildSecrets are the Secrets that carry a mark but are the
// Sovereign's own.
var allowedChildSecrets = map[string]bool{"flux-system/ghcr-pull": true}

type childNoParentSecretCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(childNoParentSecretCheck{kubectl: kube.Region.Run}) }

func (childNoParentSecretCheck) ID() string { return childNoParentSecretID }

func (c childNoParentSecretCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	for i, region := range cc.Regions {
		rec.Step(childNoParentSecretID+"."+strconv.Itoa(i+1), "region "+region.ID+" holds no Secret of the parent's", func(ev Evidence) error {
			return c.region(ctx, region, ev)
		})
	}
	return nil
}

func (c childNoParentSecretCheck) region(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "get", "secrets", "-A", "-o", "go-template="+childListTemplate)
	if err != nil {
		return fmt.Errorf("the Secrets cannot be listed: %w", err)
	}
	listed, found := 0, []string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		listed++
		if allowedChildSecrets[strings.Fields(line)[0]] {
			continue
		}
		low := strings.ToLower(line)
		for _, m := range parentSecretMarks {
			if strings.Contains(low, m.mark) {
				found = append(found, strings.Fields(line)[0]+" ("+m.what+")")
				break
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("the Secrets cannot be listed: %w", err)
	}
	ev["listed"], ev["parent_secrets"] = listed, found
	if listed == 0 {
		return fmt.Errorf("region %s lists no Secret, so nothing was observed", region.ID)
	}
	if len(found) > 0 {
		return fmt.Errorf("region %s holds %d Secret(s) of the parent's, the first: %s", region.ID, len(found), found[0])
	}
	return nil
}
