package parentaccess

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	accountNS   = "kube-system"
	accountName = "parent-bootstrap"
	// peerToken is the first login of the account handover-peer, made at the
	// first boot of a further region. It is good for as long as it is there.
	peerToken = "handover-peer-token" // #nosec G101 -- the name of a Secret

	varsNS   = "flux-system"
	varsName = "sovereign-variables"

	unitNS   = "catalyst-infra"
	unitKey  = "inputs.auto.tfvars.json"
	unitsKey = "pivot.bootstrapUnits" // the cutover's record of the first boot's units

	apiNS       = "catalyst-system"
	apiSelector = "app.kubernetes.io/name=catalyst-api"
	apiName     = "catalyst-api"

	releaseStep = "step.parent-release."

	// DroppedAnnotation is written on the pull Secret by the cutover's last
	// test in the write that leaves it without a login of the origin registry
	// (core/cmd/sovereign-ops/internal/proof/drop.go): the time of it.
	DroppedAnnotation = "catalyst.openova.io/origin-login-dropped-at"
	// dropSlack is the clock difference between the writer of the annotation
	// and the API server that dates the write.
	dropSlack = 2 * time.Minute
	// logMargin is how much of the log before the release is asked for. The
	// API is asked for its health several times a minute, so that each stretch
	// of this length holds a line.
	logMargin = 10 * time.Minute
)

// unitInputs names, for each unit of the first boot, the input that lists the
// addresses the parent reaches the installation's cloud from.
var unitInputs = map[string]string{"provisioner-access": "provisioner_cidrs"}

// Routes are the routes of the API that only the parent calls (parentcall). The
// hand-over sign-in is not one of them: a person's browser opens it with a
// token that the parent signed, and from the release on it answers 401.
var Routes = []string{
	"/api/v1/internal/deployments/import",
	"/api/v1/internal/jobs/import",
	"/api/v1/handover/tofu-archive",
	"/api/v1/sovereign/secondary-kubeconfig",
}

// accessLine is a line of the API's access log (cmd/api, pathOnlyLogEntry) as
// the kubelet gives it with timestamps.
var accessLine = regexp.MustCompile(`^(\S+) .*\bINFO http method=\S+ path=(\S+) .*\bstatus=(\d+)`)

// record is the part of the cutover's record that the facts rest on.
type record struct {
	units    string
	since    time.Time // the release of the parent, or before it the start of the cutover
	released bool
	status   map[string]string
}

func recordOf(status map[string]string) record {
	r := record{units: status[unitsKey], status: status}
	if at, err := time.Parse(time.RFC3339, status[releaseStep+"finishedAt"]); err == nil && status[releaseStep+"result"] == "success" {
		r.since, r.released = at, true
	} else if at, err := time.Parse(time.RFC3339, status["cutoverStartedAt"]); err == nil {
		r.since = at
	}
	return r
}

type reader struct {
	core kubernetes.Interface
	rec  record
	seen map[types.UID]time.Time
	at   time.Time
}

func (r reader) fact(state, why string) Fact {
	return Fact{State: state, ReadAt: stamp(r.at), Why: why}
}

// notRead is the fact of a read that failed. The text of the error stays here:
// it may hold the address of a region.
func (r reader) notRead(what string, err error) Fact {
	reason := "the region did not answer"
	switch {
	case apierrors.IsNotFound(err):
		reason = "it is not there"
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		reason = "the region refused the read"
	case errors.Is(err, errContent):
		reason = "its content is not the expected one"
	}
	return r.fact(NotRead, what+" could not be read: "+reason)
}

var errContent = errors.New("unexpected content")

// region also gives the silence that this reading proves and that is not on
// record yet, or nil.
func (r reader) region(ctx context.Context, name string, primary bool) (Region, Hold, *Silence) {
	out := Region{Region: name, Primary: primary, Account: r.account(ctx), Rows: r.rows(ctx)}
	q, fresh := r.requests(ctx)
	out.Requests = q
	hold := Hold{ReadAt: stamp(r.at)}
	vars, err := r.configMap(ctx, varsNS, varsName)
	if err != nil {
		f := r.notRead("the installation's variables", err)
		out.PullSecrets = PullSecrets{Fact: f, Names: []string{}}
		hold.NotRead = f.Why
		fresh = nil // nothing says whose silence it is
	} else {
		if key := vars["SOVEREIGN_REGION_KEY"]; key != "" {
			out.Region = key
			if s := r.rec.silence(key, r.at); s != nil {
				fresh = nil // it is written once
				out.Requests.stand(s, r.at)
			}
		} else {
			fresh = nil
		}
		out.PullSecrets = r.pullSecrets(ctx, vars)
		if v := vars["HANDOVER_HOLD_SECONDS"]; v != "" {
			if hold.Seconds, err = strconv.Atoi(v); err != nil || hold.Seconds <= 0 {
				hold.Seconds, hold.NotRead = 0, "HANDOVER_HOLD_SECONDS is not a number of seconds"
			}
		}
	}
	if primary {
		a := r.addresses(ctx)
		out.Addresses = &a
	} else {
		f := r.handoverAccount(ctx)
		out.HandoverAccount = &f
	}
	return out, hold, fresh
}

func (r reader) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	cm, err := r.core.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return cm.Data, nil
}

func (r reader) account(ctx context.Context) Fact {
	_, err := r.core.CoreV1().ServiceAccounts(accountNS).Get(ctx, accountName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return r.fact(Out, "")
	case err != nil:
		return r.notRead("the account that the parent signs in with", err)
	}
	return r.fact(In, "the account that the parent signs in with is still there")
}

// handoverAccount asks whether the first login of the region's hand-over
// account is still there: its name and metadata, never the login itself.
func (r reader) handoverAccount(ctx context.Context) Fact {
	_, err := r.secretMeta(ctx, accountNS, peerToken)
	switch {
	case apierrors.IsNotFound(err):
		return r.fact(Out, "")
	case err != nil:
		return r.notRead("the hand-over account of this region", err)
	}
	return r.fact(In, "the first login of this region's hand-over account, which the parent was given too, is still good")
}

func (r reader) addresses(ctx context.Context) Addresses {
	var units []string
	if json.Unmarshal([]byte(r.rec.units), &units) != nil || units == nil {
		return Addresses{Fact: r.fact(NotRead, "the cutover has not recorded the units of the first boot")}
	}
	counts := map[string]int{}
	open := 0
	var set time.Time
	for _, u := range units {
		input, known := unitInputs[u]
		if !known {
			return Addresses{Fact: r.fact(NotRead, "nothing says where the unit "+u+" lists its addresses")}
		}
		cm, err := r.core.CoreV1().ConfigMaps(unitNS).Get(ctx, u+"-inputs", metav1.GetOptions{})
		if err != nil {
			return Addresses{Fact: r.notRead("the settings of the unit "+u, err)}
		}
		var inputs map[string]json.RawMessage
		var list []any
		if json.Unmarshal([]byte(cm.Data[unitKey]), &inputs) != nil || json.Unmarshal(inputs[input], &list) != nil || list == nil {
			return Addresses{Fact: r.notRead("the address list of the unit "+u, errContent)}
		}
		counts[u] = len(list)
		open += len(list)
		for _, m := range cm.ManagedFields {
			if m.Time != nil && m.Time.After(set) && m.FieldsV1 != nil && bytes.Contains(m.FieldsV1.GetRawBytes(), []byte(`"f:data"`)) {
				set = m.Time.Time
			}
		}
	}
	out := Addresses{Fact: r.fact(Out, ""), Units: counts}
	if !set.IsZero() {
		out.SetAt = stamp(set)
	}
	if open > 0 {
		out.Fact = r.fact(In, fmt.Sprintf("the settings still let in %d address(es) of the parent", open))
	}
	return out
}

// secretMeta is what is asked of a Secret: its metadata. Of the annotations
// only the one below is kept, and of managedFields who wrote data and when.
type secretMeta struct {
	Metadata struct {
		Annotations struct {
			DroppedAt string `json:"catalyst.openova.io/origin-login-dropped-at"`
		} `json:"annotations"`
		ManagedFields []struct {
			Time   *metav1.Time               `json:"time"`
			Fields map[string]json.RawMessage `json:"fieldsV1"`
		} `json:"managedFields"`
	} `json:"metadata"`
}

const metadataOnly = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"

func (r reader) secretMeta(ctx context.Context, ns, name string) (secretMeta, error) {
	var out secretMeta
	client, ok := r.core.CoreV1().RESTClient().(*rest.RESTClient)
	if !ok || client == nil {
		return out, errors.New("the client gives no metadata")
	}
	raw, err := client.Get().SetHeader("Accept", metadataOnly).Namespace(ns).Resource("secrets").Name(name).Do(ctx).Raw()
	if err != nil {
		return out, err
	}
	if json.Unmarshal(raw, &out) != nil {
		return out, errContent
	}
	return out, nil
}

// pullSecrets judges the pull Secret of the region by its metadata: the drop
// of the origin's login is recorded on it, and nobody has written its data
// since. The login itself is not looked at.
func (r reader) pullSecrets(ctx context.Context, vars map[string]string) PullSecrets {
	none := []string{}
	origin, named := vars["ORIGIN_REGISTRY_HOST"]
	switch {
	case origin == "" && named && vars["SOVEREIGN_CONSUME"] == "local":
		return PullSecrets{Fact: r.fact(Out, ""), Names: none} // it never had a parent's registry
	case origin == "":
		return PullSecrets{Fact: r.fact(NotRead, "nothing names the parent's registry"), Names: none}
	}
	name := vars["REGISTRY_PULL_SECRET"]
	if name == "" {
		name = "ghcr-pull"
	}
	out := PullSecrets{Secret: varsNS + "/" + name, Names: none}
	meta, err := r.secretMeta(ctx, varsNS, name)
	if apierrors.IsNotFound(err) {
		out.Fact = r.fact(Out, "")
		return out
	}
	if err != nil {
		out.Fact = r.notRead("the pull Secret "+name, err)
		return out
	}
	dropped := meta.Metadata.Annotations.DroppedAt
	if dropped == "" {
		out.Fact, out.Count, out.Names = r.fact(In, "no removal of the login of the parent's registry is recorded on it"), 1, []string{name}
		return out
	}
	at, err := time.Parse(time.RFC3339, dropped)
	written := time.Time{}
	for _, m := range meta.Metadata.ManagedFields {
		if _, data := m.Fields["f:data"]; data && m.Time != nil && m.Time.After(written) {
			written = m.Time.Time
		}
	}
	switch {
	case err != nil || written.IsZero():
		out.Fact = r.fact(NotRead, "nothing shows when the pull Secret "+name+" was last written")
	case written.After(at.Add(dropSlack)):
		out.Fact = r.fact(NotRead, "the pull Secret "+name+" was written again at "+stamp(written)+", after the login of the parent's registry was removed")
	default:
		out.Fact = r.fact(Out, "")
	}
	return out
}

// rows holds the API's copy of the region's nodes against the region.
func (r reader) rows(ctx context.Context) Rows {
	list, err := r.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return Rows{Fact: r.notRead("the nodes", err)}
	}
	var out Rows
	var behind time.Duration
	var newest time.Time
	for _, n := range list.Items {
		dated := time.Time{}
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady {
				dated = c.LastHeartbeatTime.Time
			}
		}
		copied, held := r.seen[n.UID]
		if !held {
			// The copy may lack a node that has just joined.
			copied = n.CreationTimestamp.Time
		} else if copied.After(newest) {
			newest = copied
			out.Newest = stamp(copied)
		}
		behind = max(behind, dated.Sub(copied))
	}
	switch {
	case newest.IsZero():
		out.Fact = r.fact(NotRead, "the console keeps no list of this region's nodes")
	case behind > behindLimit:
		out.Fact = r.fact(Behind, fmt.Sprintf("the console's lists of this region are %s behind it", behind.Truncate(time.Minute)))
	default:
		out.Fact = r.fact(Current, "")
	}
	return out
}

// requests counts the parent's calls in the present log. Where that log goes
// back to the release and shows its silence for Window, it also gives the
// silence to be put on record.
func (r reader) requests(ctx context.Context) (Requests, *Silence) {
	if r.rec.since.IsZero() {
		return Requests{Fact: r.fact(NotRead, "the cutover's record does not say when it began")}, nil
	}
	out := Requests{Since: stamp(r.rec.since), Released: r.rec.released}
	const what = "the access log of the API"
	pods, err := r.core.CoreV1().Pods(apiNS).List(ctx, metav1.ListOptions{LabelSelector: apiSelector})
	if err != nil {
		out.Fact = r.notRead(what, err)
		return out, nil
	}
	var pod *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodRunning && (pod == nil || p.CreationTimestamp.After(pod.CreationTimestamp.Time)) {
			pod = p
		}
	}
	if pod == nil {
		out.Fact = r.fact(NotRead, what+" could not be read: no API runs in this region")
		return out, nil
	}
	// A line from before the release shows that the log goes back to it.
	since := metav1.NewTime(r.rec.since.Add(-logMargin))
	log, err := r.core.CoreV1().Pods(apiNS).GetLogs(pod.Name, &corev1.PodLogOptions{Container: apiName, Timestamps: true, SinceTime: &since}).Stream(ctx)
	if err != nil {
		out.Fact = r.notRead(what, err)
		return out, nil
	}
	defer func() { _ = log.Close() }()
	first, last, err := out.count(log, r.rec.since)
	if err != nil && out.Accepted == 0 {
		out.CoveredFrom, out.CoveredTo = "", ""
		out.Fact = r.notRead(what, err)
		return out, nil
	}
	switch covered := last.Sub(r.rec.since); {
	case out.Accepted > 0:
		out.Fact = r.fact(In, fmt.Sprintf("the parent called %d time(s), last at %s", out.Accepted, out.Last))
	case !r.rec.released:
		out.Fact = r.fact(In, "the parent has not been released yet")
	case first.IsZero():
		out.Fact = r.fact(NotRead, what+" holds no line since the release")
	case first.After(r.rec.since):
		out.Fact = r.fact(NotRead, fmt.Sprintf("%s begins at %s, after the release at %s: what came between is not known", what, out.CoveredFrom, out.Since))
	case covered < Window:
		out.Fact = r.fact(NotRead, fmt.Sprintf("the log covers %s since the release, less than %s", covered.Truncate(time.Second), Window))
	default:
		out.Fact = r.fact(Out, "")
		return out, &Silence{Since: out.Since, Until: out.CoveredTo, Count: out.Count}
	}
	return out, nil
}

// count reads the log line by line; it never holds the whole of it. The parent's
// requests count from since on; first and last are of the whole of what was read.
func (q *Requests) count(log io.Reader, since time.Time) (first, last time.Time, err error) {
	in := bufio.NewReaderSize(log, 64*1024)
	for {
		line, long, err := in.ReadLine()
		if errors.Is(err, io.EOF) {
			return first, last, nil
		}
		if err != nil {
			return first, last, err
		}
		m := accessLine.FindSubmatch(line)
		for long && err == nil { // the rest of a line longer than the buffer
			_, long, err = in.ReadLine()
		}
		if m == nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, string(m[1]))
		if err != nil {
			continue
		}
		if first.IsZero() {
			first = at
			q.CoveredFrom = stamp(at.Add(time.Second - 1)) // never earlier than the log began
		}
		last = at
		q.CoveredTo = stamp(at)
		if at.Before(since) || !slices.Contains(Routes, string(m[2])) {
			continue
		}
		q.Count++
		q.Last = stamp(at)
		if code := string(m[3]); code != "401" && code != "403" {
			q.Accepted++
		}
	}
}
