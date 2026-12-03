package evaluators

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// statusPod is the Pod acme/web-abc with the container statuses of the group.
func statusPod(group string, statuses ...map[string]any) *unstructured.Unstructured {
	p := uPod("acme", "web-abc")
	list := make([]any, len(statuses))
	for i, s := range statuses {
		list[i] = s
	}
	_ = unstructured.SetNestedSlice(p.Object, list, "status", group)
	return p
}

// container is a container status: name, then field/reason/finishedAt, field
// one of state.waiting, state.terminated, lastState.terminated; finishedAt "" leaves it out.
func container(name, field, reason, finished string) map[string]any {
	end := map[string]any{"reason": reason}
	if finished != "" {
		end["finishedAt"] = finished
	}
	f := strings.Split(field, ".")
	return map[string]any{"name": name, f[0]: map[string]any{f[1]: end}}
}

// TestStability: stable-7d fails on a crash loop and on an out-of-memory kill
// less than 7 days old, in lastState or in state, of any container; at 7 days
// the kill no longer counts. NextChange is 7 days after the last kill when
// kills alone fail it. A kill without a time is not measured; a Pod without
// container statuses is na.
func TestStability(t *testing.T) {
	ago := func(d time.Duration) string { return backupNow.Add(-d).Format(time.RFC3339) }
	day := 24 * time.Hour
	loop := container("main", "state.waiting", "CrashLoopBackOff", "")
	for _, c := range []struct {
		name string
		pod  *unstructured.Unstructured
		want Result
		next time.Time // zero: no NextChange
		says string
	}{
		{"crash loop", statusPod("containerStatuses", loop), ResultFail, time.Time{}, "in a crash loop: main"},
		{"killed 2 days ago, restarted", statusPod("containerStatuses", container("main", "lastState.terminated", "OOMKilled", ago(2*day))),
			ResultFail, backupNow.Add(5 * day), "killed for memory in the last 7 days: main at " + ago(2*day)},
		{"killed a day ago, not restarted", statusPod("containerStatuses", container("job", "state.terminated", "OOMKilled", ago(day))),
			ResultFail, backupNow.Add(6 * day), "job at " + ago(day)},
		{"init container killed", statusPod("initContainerStatuses", container("init", "lastState.terminated", "OOMKilled", ago(time.Hour))),
			ResultFail, backupNow.Add(7*day - time.Hour), "init at"},
		{"two kills: the later one sets NextChange", statusPod("containerStatuses",
			container("a", "lastState.terminated", "OOMKilled", ago(3*day)), container("b", "lastState.terminated", "OOMKilled", ago(day))),
			ResultFail, backupNow.Add(6 * day), "a at " + ago(3*day) + ", b at " + ago(day)},
		{"crash loop and a kill: no NextChange", statusPod("containerStatuses", loop, container("side", "lastState.terminated", "OOMKilled", ago(day))),
			ResultFail, time.Time{}, "in a crash loop: main; killed for memory"},
		{"killed 1 second short of 7 days", statusPod("containerStatuses", container("main", "lastState.terminated", "OOMKilled", ago(7*day-time.Second))),
			ResultFail, backupNow.Add(time.Second), "main at"},
		{"killed 7 days ago", statusPod("containerStatuses", container("main", "lastState.terminated", "OOMKilled", ago(7*day))),
			ResultPass, time.Time{}, "no container"},
		{"crashed with an error, not for memory", statusPod("containerStatuses", container("main", "lastState.terminated", "Error", ago(day))),
			ResultPass, time.Time{}, "no container"},
		{"killed at no time", statusPod("containerStatuses", container("main", "lastState.terminated", "OOMKilled", "")),
			ResultError, time.Time{}, "does not give: main"},
		{"no container status yet", uPod("acme", "web-abc"), ResultSkip, time.Time{}, "no container of the Pod has a status"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows := NewStabilityEvaluator(Config{Now: fixedNow}).Evaluate(context.Background(), nil, c.pod)
			if len(rows) != 1 {
				t.Fatalf("%d rows, want 1", len(rows))
			}
			r := rows[0]
			if r.Policy != CheckStable || r.Result != c.want || !r.NextChange.Time.Equal(c.next) || !strings.Contains(r.Message, c.says) ||
				r.Resource.Kind != "Pod" || r.Resource.Name != "web-abc" || r.Namespace != "acme" {
				t.Fatalf("row %s %s on %s %s/%s, NextChange %v, message %q; want %s %s on Pod acme/web-abc, NextChange %v, a message with %q",
					r.Policy, r.Result, r.Resource.Kind, r.Namespace, r.Resource.Name, r.NextChange.Time, r.Message, CheckStable, c.want, c.next, c.says)
			}
		})
	}
	if rows := NewStabilityEvaluator(Config{Now: fixedNow}).Evaluate(context.Background(), nil, deployment("acme", "web", false)); rows != nil {
		t.Fatalf("a Deployment gave %d rows, want none: the rows are of its Pods", len(rows))
	}
}
