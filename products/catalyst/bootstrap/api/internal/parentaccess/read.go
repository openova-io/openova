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
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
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
	// startSlack: a log whose first line is this near to the start of its
	// container has not been cut since.
	startSlack = time.Minute
)

// unitInputs names, for each unit of the first boot, the input that lists the
// addresses the parent reaches the installation's cloud from.
var unitInputs = map[string]string{"provisioner-access": "provisioner_cidrs"}

// accessLine is a line of the API's access log (cmd/api, pathOnlyLogEntry) as
// the kubelet gives it with timestamps. It says how long the log covers and
// nothing about the parent: the routes that the parent calls stand on a public
// address, and their access lines may be anybody's.
var accessLine = regexp.MustCompile(`^(\S+) .*\bINFO http method=\S+ path=\S+ .*\bstatus=\d+`)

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

// region also gives what this reading of the log shows, and whether the region
// says its own name: only then can the record speak of it.
func (r reader) region(ctx context.Context, name string, primary bool) (Region, Hold, shown, bool) {
	out := Region{Region: name, Primary: primary, Account: r.account(ctx), Rows: r.rows(ctx)}
	q, fresh := r.requests(ctx)
	out.Requests = q
	hold := Hold{ReadAt: stamp(r.at)}
	vars, err := r.configMap(ctx, varsNS, varsName)
	if err != nil {
		f := r.notRead("the installation's variables", err)
		out.PullSecrets = PullSecrets{Fact: f, Names: []string{}}
		hold.NotRead = f.Why
	} else {
		if key := vars["SOVEREIGN_REGION_KEY"]; key != "" {
			out.Region = key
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
	return out, hold, fresh, vars["SOVEREIGN_REGION_KEY"] != ""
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

// requests counts the parent's calls in the log: the calls that carried its
// signature (parentcall.ReadLine), and no others. Where the log goes back to the
// release and shows its silence for Window, it also gives that silence.
//
// A region without an API of its own has no log: the kit runs the API in the
// first region alone, and it answers for the others. Such a region is told by
// its Deployment, which is not there. One whose API is there and gives no log is
// not read.
func (r reader) requests(ctx context.Context) (Requests, shown) {
	if r.rec.since.IsZero() {
		return Requests{Fact: r.fact(NotRead, "the cutover's record does not say when it began")}, shown{}
	}
	out := Requests{Since: stamp(r.rec.since), Released: r.rec.released}
	const what = "the log of the API"
	pods, err := r.core.CoreV1().Pods(apiNS).List(ctx, metav1.ListOptions{LabelSelector: apiSelector})
	if err != nil {
		out.Fact = r.notRead(what, err)
		return out, shown{}
	}
	var pod *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodRunning && (pod == nil || p.CreationTimestamp.After(pod.CreationTimestamp.Time)) {
			pod = p
		}
	}
	if pod == nil {
		switch _, err := r.core.AppsV1().Deployments(apiNS).Get(ctx, apiName, metav1.GetOptions{}); {
		case apierrors.IsNotFound(err):
			out.Fact = r.fact(NoAPI, "this region runs no API of its own, another region's API answers its requests: there is no log to read here")
		case err != nil:
			out.Fact = r.notRead("whether this region runs an API of its own", err)
		default:
			out.Fact = r.fact(NotRead, what+" could not be read: the API of this region does not run")
		}
		return out, shown{}
	}
	log, err := r.log(ctx, pod.Name, false)
	if began := startedAgain(pod); err == nil && r.rec.released && began.After(r.rec.since) && !log.reaches(r.rec.since) {
		before, err := r.log(ctx, pod.Name, true)
		// The two are one log only when nothing is missing between them.
		log = log.after(before, err == nil && !log.began.IsZero() && log.began.Before(began.Add(startSlack)))
	}
	out.Count, out.Accepted = log.calls, log.accepted
	if log.calls > 0 {
		out.Last = stamp(log.lastCall)
	}
	saw := shown{unknown: r.rec.released && log.unknown > 0}
	if err != nil && log.accepted == 0 {
		out.Fact = r.notRead(what, err)
		return out, saw
	}
	if !log.first.IsZero() {
		out.CoveredFrom = stamp(log.first.Add(time.Second - 1)) // never earlier than the log began
		out.CoveredTo = stamp(log.last)
	}
	switch covered := log.last.Sub(r.rec.since); {
	case out.Accepted > 0:
		out.Fact = r.fact(In, fmt.Sprintf("the parent was let in %d time(s), its last call was at %s", out.Accepted, out.Last))
	case !r.rec.released:
		out.Fact = r.fact(In, "the parent has not been released yet")
	case saw.unknown:
		out.Fact = r.fact(NotRead, fmt.Sprintf("%d call(s) came while the parent's key could not be read, the last at %s: whose they were is not known", log.unknown, stamp(log.lastUnknown)))
	case log.first.IsZero():
		out.Fact = r.fact(NotRead, what+" holds no line since the release")
	case !log.reaches(r.rec.since):
		out.Fact = r.fact(NotRead, fmt.Sprintf("%s begins at %s, after the release at %s: what came between is not known", what, out.CoveredFrom, out.Since))
	case covered < Window:
		out.Fact = r.fact(NotRead, fmt.Sprintf("the log covers %s since the release, less than %s", covered.Truncate(time.Second), Window))
	default:
		out.Fact = r.fact(Out, "")
		saw.silence = &Silence{Since: out.Since, Until: out.CoveredTo, Count: out.Count}
	}
	return out, saw
}

// startedAgain is when the API's present container was started, when it is not
// the first one of its Pod.
func startedAgain(pod *corev1.Pod) time.Time {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == apiName && c.RestartCount > 0 && c.State.Running != nil {
			return c.State.Running.StartedAt.Time
		}
	}
	return time.Time{}
}

// span is what a log held: its first line of any kind, its first and last
// request, the parent's calls since the release among them, and the calls since
// then of which nobody can tell whose they were (parentcall.ReadUnknown).
type span struct {
	began, first, last time.Time
	calls, accepted    int
	lastCall           time.Time
	unknown            int
	lastUnknown        time.Time
}

func (s span) reaches(t time.Time) bool { return !s.first.IsZero() && !s.first.After(t) }

// after adds what the log before s held: its calls always, for a call seen is a
// call, and its time only when the two are whole together.
func (s span) after(before span, whole bool) span {
	s.calls += before.calls
	s.accepted += before.accepted
	if s.lastCall.IsZero() {
		s.lastCall = before.lastCall
	}
	s.unknown += before.unknown
	if s.lastUnknown.IsZero() {
		s.lastUnknown = before.lastUnknown
	}
	if whole && !before.first.IsZero() {
		s.first = before.first
		if s.last.IsZero() {
			s.last = before.last
		}
	}
	return s
}

// log reads the log of the API's container, or of the one that ran before it in
// the same Pod.
func (r reader) log(ctx context.Context, pod string, previous bool) (span, error) {
	// A line from before the release shows that the log goes back to it.
	since := metav1.NewTime(r.rec.since.Add(-logMargin))
	log, err := r.core.CoreV1().Pods(apiNS).GetLogs(pod, &corev1.PodLogOptions{Container: apiName, Timestamps: true, SinceTime: &since, Previous: previous}).Stream(ctx)
	if err != nil {
		return span{}, err
	}
	defer func() { _ = log.Close() }()
	return count(log, r.rec.since)
}

// count reads the log line by line; it never holds the whole of it. The parent's
// signed calls count from since on; the times are of the whole of what was read.
func count(log io.Reader, since time.Time) (span, error) {
	var s span
	in := bufio.NewReaderSize(log, 64*1024)
	for {
		line, long, err := in.ReadLine()
		if errors.Is(err, io.EOF) {
			return s, nil
		}
		if err != nil {
			return s, err
		}
		if s.began.IsZero() {
			word, _, _ := bytes.Cut(line, []byte(" "))
			s.began, _ = time.Parse(time.RFC3339Nano, string(word))
		}
		if c, ok := parentcall.ReadLine(line); ok && !long && !c.At.Before(since) {
			s.calls++
			s.lastCall = c.At
			if c.Outcome == parentcall.LetIn {
				s.accepted++
			}
		}
		if at, ok := parentcall.ReadUnknown(line); ok && !long && !at.Before(since) {
			s.unknown++
			s.lastUnknown = at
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
		if s.first.IsZero() {
			s.first = at
		}
		s.last = at
	}
}
