package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// SVC-G07: a product's own notice arrives. The check makes a test Organization
// with two service accounts and one Pod for each. The first is the product: it
// names itself, registers a notice type and sends it to the run's mailbox. The
// mail must arrive with that name, and the same request from the second service
// account must be refused. The Pods call the service from the Organization's
// namespace, so the check also proves the way of the network policies.

const (
	svcNoticeID       = "SVC-G07"
	svcNoticeHost     = "notification.notification.svc.cluster.local"
	svcNoticePort     = 8080
	svcNoticeAudience = "notification"
	svcNoticeType     = "gate-welcome"
	svcNoticeProduct  = "gate-product"
	svcNoticeOther    = "gate-other"
)

// noticeReader tells whether a mail of a sender and subject arrived.
type noticeReader interface {
	Holds(ctx context.Context, address, from, subject string) (bool, error)
}

var errNoNoticeReader = errors.New("the mailbox of the run cannot search by the sender")

type svcNoticeCheck struct {
	kubectl  kubectlFunc
	ensure   func(ctx context.Context, cc *CheckContext, slug string) error
	remove   func(ctx context.Context, cc *CheckContext, slug string) error
	mailbox  func(ctx context.Context, cc *CheckContext, ev Evidence) (codeReader, string, error)
	tag      func() string
	wait     time.Duration // the longest way of a mail
	interval time.Duration
}

func init() {
	o := defaultOnboarding()
	RegisterCheck(svcNoticeCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, remove: RemoveOrganization,
		mailbox: o.runMailbox, tag: o.tag, wait: o.waits.mail, interval: o.waits.every})
}

func (svcNoticeCheck) ID() string { return svcNoticeID }

func (c svcNoticeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region to look at")
	}
	if cc.API == nil {
		return errors.New("the run has no console session: a sovereign-admin creates the test Organization")
	}
	tag := strings.ToLower(c.tag())
	slug, name := "gate-notice-"+tag, "Gate Shop "+tag
	subject := "Notice of " + name
	var mail noticeReader
	var address string
	var region kube.Region
	steps := []string{
		"the run holds a mailbox that can be searched by the sender",
		"a test Organization holds two service accounts, each with a running Pod",
		"the product names itself, registers a notice type and sends a notice of that type",
		"the mail arrives with the display name of the product",
		"the same request from another service account of the Organization is refused as an unknown notice",
		"the notice type and the test Organization are removed",
	}
	skip := func(from, to int, why string) {
		for n := from; n <= to; n++ {
			rec.Skip(fmt.Sprintf("%s.%d", svcNoticeID, n), steps[n-1], why)
		}
	}
	if !checkStep(rec, svcNoticeID, 1, steps[0], func(ev Evidence) error {
		m, template, err := c.mailbox(ctx, cc, ev)
		if err != nil {
			return err
		}
		r, ok := m.(noticeReader)
		if !ok {
			return errNoNoticeReader
		}
		mail, address = r, strings.Replace(template, "{tag}", tag, 1)
		_, err = mail.Holds(ctx, address, name, subject)
		return err
	}) {
		skip(2, 6, "the run has no mailbox to read the notice from")
		return nil
	}

	registered := false
	defer func() {
		checkStep(rec, svcNoticeID, 6, steps[5], func(ev Evidence) error {
			ctx := context.WithoutCancel(ctx)
			var err error
			if registered {
				err = c.want(ctx, region, slug, svcNoticeProduct, "DELETE", "/v1/notice-types/"+svcNoticeType, "", "", 2, "", ev)
			}
			return errors.Join(err, c.remove(ctx, cc, slug))
		})
	}()
	if !checkStep(rec, svcNoticeID, 2, steps[1], func(ev Evidence) error {
		ev["organization"] = slug
		if err := c.ensure(ctx, cc, slug); err != nil {
			return err
		}
		var err error
		if region, err = c.regionOf(ctx, cc, slug); err != nil {
			return err
		}
		ev["region"] = region.ID
		objects, err := svcNoticeObjects(slug)
		if err != nil {
			return err
		}
		if _, err := c.kubectl(region, ctx, strings.NewReader(objects), "apply", "-f", "-"); err != nil {
			return fmt.Errorf("[%s] create the service accounts and Pods: %w", region.ID, err)
		}
		if _, err := c.kubectl(region, ctx, nil, "wait", "-n", slug, "--for=condition=Ready", "--timeout=180s",
			"pod/"+svcNoticeProduct, "pod/"+svcNoticeOther); err != nil {
			return fmt.Errorf("[%s] the Pods do not run: %w", region.ID, err)
		}
		return nil
	}) {
		skip(3, 5, "the test Organization has no Pods to send from")
		return nil
	}

	notice := fmt.Sprintf(`{"notice":%q,"to":{"mail":%q},"language":"en","values":{"name":"Ann"}}`, svcNoticeType, address)
	if !checkStep(rec, svcNoticeID, 3, steps[2], func(ev Evidence) error {
		if err := c.want(ctx, region, slug, svcNoticeProduct, "PUT", "/v1/caller", "",
			fmt.Sprintf(`{"displayName":%q}`, name), 2, "", ev); err != nil {
			return err
		}
		registered = true
		if err := c.want(ctx, region, slug, svcNoticeProduct, "PUT", "/v1/notice-types/"+svcNoticeType, "",
			`{"defaultLanguage":"en","values":{"name":{"type":"string","pattern":"[A-Za-z]+"}},`+
				`"texts":{"en":{"subject":"Notice of {{caller}}","text":"Hello {{name}}, this is a test of the gate."}}}`, 2, "", ev); err != nil {
			return err
		}
		return c.want(ctx, region, slug, svcNoticeProduct, "POST", "/v1/notices", cldG04ChangeID(time.Now()), notice, 2, "", ev)
	}) {
		skip(4, 5, "the product sent no notice")
		return nil
	}
	checkStep(rec, svcNoticeID, 4, steps[3], func(ev Evidence) error {
		ev["from"], ev["subject"], ev["to"] = name, subject, address
		last, err := poll(ctx, c.wait, c.interval, func() (bool, string, error) {
			held, err := mail.Holds(ctx, address, name, subject)
			return held, "no mail of this sender and subject yet", err
		})
		if err != nil {
			return fmt.Errorf("the notice did not arrive (%s): %w", last, err)
		}
		return nil
	})
	checkStep(rec, svcNoticeID, 5, steps[4], func(ev Evidence) error {
		return c.want(ctx, region, slug, svcNoticeOther, "POST", "/v1/notices", cldG04ChangeID(time.Now()), notice, 4, "unknown-notice", ev)
	})
	return nil
}

// regionOf is the first region that holds the namespace of the Organization.
func (c svcNoticeCheck) regionOf(ctx context.Context, cc *CheckContext, slug string) (kube.Region, error) {
	for _, r := range cc.Regions {
		out, err := c.kubectl(r, ctx, nil, "get", "namespace", slug, "--ignore-not-found", "-o", "name")
		if err != nil {
			return kube.Region{}, fmt.Errorf("[%s] read the namespace %s: %w", r.ID, slug, err)
		}
		if strings.TrimSpace(string(out)) != "" {
			return r, nil
		}
	}
	return kube.Region{}, fmt.Errorf("no region holds the namespace %s of the test Organization", slug)
}

// want sends one request from the Pod of a service account and compares the
// class of the status (2 = 2xx) and, when code is given, the error code. The
// evidence holds the status and the error code only.
func (c svcNoticeCheck) want(ctx context.Context, region kube.Region, ns, pod, method, path, key, body string, class int, code string, ev Evidence) error {
	script, err := svcNoticeRequest(method, path, key, body)
	if err != nil {
		return err
	}
	out, err := c.kubectl(region, ctx, strings.NewReader(script), "exec", "-i", "-n", ns, pod, "--", "sh", "-s")
	if err != nil {
		return fmt.Errorf("[%s] %s %s from %s: %w", region.ID, method, path, pod, err)
	}
	status, got, err := svcNoticeReply(string(out))
	if err != nil {
		return fmt.Errorf("[%s] %s %s from %s: %w", region.ID, method, path, pod, err)
	}
	ev[method+" "+path+" from "+pod] = strings.TrimSpace(fmt.Sprintf("%d %s", status, got))
	if status/100 != class || (code != "" && got != code) {
		return fmt.Errorf("[%s] %s %s from %s gave HTTP %d %s, want %dxx %s", region.ID, method, path, pod, status, got, class, code)
	}
	return nil
}

// svcNoticeRequest is a script for busybox sh that sends one HTTP/1.0 request
// with the token of the Pod. The token is read inside the Pod and goes to nc
// only. The input stays open after the request, because a server takes the end
// of the input for a caller that has left and cancels the work.
func svcNoticeRequest(method, path, key, body string) (string, error) {
	if strings.ContainsAny(method+path+key+body, "'\r\n") {
		return "", errors.New("the request holds a quote or a line break")
	}
	lines := []string{method + " " + path + " HTTP/1.0", "Host: " + svcNoticeHost,
		"Content-Type: application/json", "Content-Length: " + strconv.Itoa(len(body))}
	if key != "" {
		lines = append(lines, "Idempotency-Key: "+key)
	}
	return "{ printf '%s\\r\\n' '" + strings.Join(lines, "' '") + "'\n" +
		"printf 'Authorization: Bearer %s\\r\\n\\r\\n' \"$(cat /var/run/notification/token)\"\n" +
		"printf '%s' '" + body + "'\n" +
		"sleep 10; } | nc -w 15 " + svcNoticeHost + " " + strconv.Itoa(svcNoticePort) + "\n", nil
}

var svcNoticeStatus = regexp.MustCompile(`^HTTP/1\.[01] (\d{3})`)

// svcNoticeReply reads the status and the error code of an answer.
func svcNoticeReply(out string) (int, string, error) {
	m := svcNoticeStatus.FindStringSubmatch(out)
	if m == nil {
		return 0, "", errors.New("the notification service gave no HTTP answer")
	}
	status, _ := strconv.Atoi(m[1])
	_, body, _ := strings.Cut(out, "\r\n\r\n")
	var v struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &v) // an answer without an error code has none to report
	return status, v.Error, nil
}

// svcNoticeObjects are the two service accounts and their Pods.
func svcNoticeObjects(ns string) (string, error) {
	items := []any{}
	for _, name := range []string{svcNoticeProduct, svcNoticeOther} {
		meta := map[string]any{"name": name, "namespace": ns}
		items = append(items,
			map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta},
			map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": map[string]any{
				"serviceAccountName": name, "automountServiceAccountToken": false, "restartPolicy": "Never",
				"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65534, "runAsGroup": 65534, "fsGroup": 65534,
					"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
				"containers": []any{map[string]any{"name": "main", "image": secProbeImage, "command": []string{"sleep", "900"},
					"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"},
						"limits": map[string]any{"cpu": "100m", "memory": "64Mi"}},
					"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
						"capabilities": map[string]any{"drop": []string{"ALL"}}},
					"volumeMounts": []any{map[string]any{"name": "token", "mountPath": "/var/run/notification", "readOnly": true}}}},
				"volumes": []any{map[string]any{"name": "token", "projected": map[string]any{"sources": []any{
					map[string]any{"serviceAccountToken": map[string]any{"audience": svcNoticeAudience, "expirationSeconds": 900, "path": "token"}}}}}},
			}})
	}
	b, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	return string(b), err
}
