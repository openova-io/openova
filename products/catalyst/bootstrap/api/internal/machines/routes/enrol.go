package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

// The limits of the one-time credential of an enrolment.
const (
	maxEnrolUser     = 64
	maxEnrolPassword = 1024
)

// eraseBound bounds the erasure of a credential whose run was not made. It runs on
// its own context, so a client that leaves mid-request does not stop it.
var eraseBound = 10 * time.Second

// EnrolVault is the key-value store of OpenBao as the enrolment route uses it: each
// write of a machine's credential is a new version of one entry, and a version is
// destroyed on its own (modelkeys.Bao is one).
type EnrolVault interface {
	// Current answers the newest version of the entry at path and whether it still
	// holds a credential; version 0 when the entry was never written.
	Current(ctx context.Context, path string) (int64, bool, error)
	// Write makes version cas+1 of the entry, or answers modelkeys.ErrExists when
	// the newest version is no longer cas.
	Write(ctx context.Context, path string, cas int64, data map[string]string) error
	// Destroy destroys one version; a version already gone is not an error.
	Destroy(ctx context.Context, path string, version int64) error
}

// Enrol serves the route that enrols a machine that was discovered, not
// provisioned: a sovereign-admin gives an account and its password once, the
// route stores them in OpenBao only and makes a MachineRun of kind enrol, and
// the run configures the account catalyst-ops so every later run logs in with
// a certificate. The run names the version of the credential it was made with,
// and the controller destroys that version when the run is over.
type Enrol struct {
	*Runs
	// Vault is where the credential is stored; nil refuses every enrolment.
	Vault EnrolVault
}

// RegisterEnrol mounts the enrolment route on r with the gate, cache and
// cluster access of rt, storing the credential in vault.
func RegisterEnrol(r chi.Router, rt *Runs, vault EnrolVault) *Enrol {
	e := &Enrol{Runs: rt, Vault: vault}
	r.Post("/api/v1/sovereigns/{id}/machines/{namespace}/{name}/enrolment", e.Enrol)
	return e
}

// EnrolRequest is the body of an enrolment: the ScanPolicy that selects the
// machine (in the namespace the run is made in) and the account and password
// of the one-time login. Neither is ever answered, logged or written to the
// cluster.
type EnrolRequest struct {
	Namespace string `json:"namespace"`
	Policy    string `json:"policy"`
	Username  string `json:"username"`
	Password  string `json:"password"`
}

// check refuses a policy the MachineRun definition would refuse and a
// credential the login cannot use. A newline would end the password sudo reads.
func (in *EnrolRequest) check() string {
	if errs := validation.IsDNS1123Label(in.Namespace); len(errs) > 0 {
		return "namespace: " + strings.Join(errs, "; ")
	}
	if errs := validation.IsDNS1123Subdomain(in.Policy); len(errs) > 0 {
		return "policy: " + strings.Join(errs, "; ")
	}
	if in.Username == "" || len(in.Username) > maxEnrolUser || strings.ContainsFunc(in.Username, func(r rune) bool { return r <= ' ' || r == 0x7f || r == ':' }) {
		return fmt.Sprintf("username: 1 to %d characters, none of them a space, a control character or a colon", maxEnrolUser)
	}
	if in.Password == "" || len(in.Password) > maxEnrolPassword || strings.ContainsAny(in.Password, "\x00\r\n") {
		return fmt.Sprintf("password: 1 to %d bytes, no line break and no NUL", maxEnrolPassword)
	}
	return ""
}

// EnrolAnswer is the answer of the enrolment route: the run it made.
type EnrolAnswer struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Machine   string `json:"machine"`
}

// Enrol stores the credential and makes the run. The intent is recorded in the
// audit stream before anything is written. Once the write was tried, every path
// that does not end with the run made destroys the version it wrote, on its own
// bounded context, also when the answer of the write was lost; a credential no
// live enrol run of the machine holds is destroyed by the next enrolment, which
// then proceeds.
//
// One race is left: an enrolment that reads the entry after another wrote it and
// before that other made its run takes the credential for one left behind and
// destroys it. The other run then fails to read its credential and ends; nothing
// is left behind and no newer version is destroyed.
func (e *Enrol) Enrol(w http.ResponseWriter, r *http.Request) {
	c, ok := e.begin(w, r, k8scache.KindMachine)
	if !ok {
		return
	}
	var in EnrolRequest
	if err := decodeStrict(w, r, &in); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not an enrolment request")
		return
	}
	if msg := in.check(); msg != "" {
		refuse(w, http.StatusBadRequest, "invalid-body", msg)
		return
	}
	namespace, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	target := namespace + "/" + name
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 || !targetPattern.MatchString(target) {
		refuse(w, http.StatusNotFound, "machine-not-found", "no machine "+target)
		return
	}
	u := find(c.items[k8scache.KindMachine], namespace, name)
	if u == nil {
		refuse(w, http.StatusNotFound, "machine-not-found", "no machine "+target)
		return
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, "machine-invalid", fmt.Sprintf("the machine %s is not readable: %v", target, err))
		return
	}
	switch {
	case operations.Enrolled(m):
		refuse(w, http.StatusConflict, "already-enrolled", "the machine "+target+" has its host key pinned: it is enrolled")
		return
	case !operations.SSHEligible(u, m, false):
		refuse(w, http.StatusConflict, "not-eligible", "the machine "+target+" is not an active virtual machine or host with an address that a run reaches over SSH")
		return
	case in.Namespace != namespace && in.Namespace != operations.PlatformNamespace:
		refuse(w, http.StatusUnprocessableEntity, "policy-out-of-reach", fmt.Sprintf("a ScanPolicy in %s never reaches a machine in %s: name one in %s or %s", in.Namespace, namespace, namespace, operations.PlatformNamespace))
		return
	case e.Vault == nil:
		refuse(w, http.StatusServiceUnavailable, "openbao-unavailable", "no OpenBao is configured to hold the enrolment credential")
		return
	}
	ctx := r.Context()
	path := runner.EnrolSecret(runner.Ref{Namespace: namespace, Name: name})
	// The entry is read before the runs are listed: a run made after this read
	// is seen by the list, and a write made after it fails the check-and-set.
	current, held, err := e.Vault.Current(ctx, path)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "openbao-unavailable", "the enrolment credential of the machine "+target+" is not readable: "+err.Error())
		return
	}
	if live, ok := e.liveEnrol(ctx, w, c, []string{namespace, operations.PlatformNamespace}, target); !ok || live != "" {
		if ok {
			refuse(w, http.StatusConflict, "enrolment-in-progress", "the enrolment run "+live+" of the machine "+target+" holds its credential until it is over")
		}
		return
	}
	run := &v1alpha1.MachineRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: in.Namespace, Name: enrolName(&in, target, c.actor, e.now())},
		Spec: v1alpha1.MachineRunSpec{
			Kind:              v1alpha1.RunKindEnrol,
			PolicyRef:         v1alpha1.PolicyRef{Kind: v1alpha1.ScanPolicyKind.Kind, Name: in.Policy},
			Targets:           []string{target},
			RequestedBy:       c.actor,
			CredentialVersion: current + 1,
		},
	}
	obj, err := v1alpha1.MachineRunToUnstructured(run)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "encode-failed", err.Error())
		return
	}
	unstructured.RemoveNestedField(obj.Object, "status")
	finish, allowed := clusterwrite.Operation(w, r, e.Bus, clusterwrite.Op{Cluster: c.cluster, Name: OperationMachineRun, Target: "enrol machineruns " + run.Namespace + "/" + run.Name + " for " + target})
	if !allowed {
		return
	}
	if held {
		// No live run holds it: the credential of an enrolment whose run was never made.
		if err := e.Vault.Destroy(ctx, path, current); err != nil {
			finish(ctx, err)
			refuse(w, http.StatusServiceUnavailable, "openbao-unavailable", fmt.Sprintf("the credential version %d that no run of the machine %s holds was not erased: %v", current, target, err))
			return
		}
	}
	if err := e.Vault.Write(ctx, path, current, map[string]string{"username": in.Username, "password": in.Password}); err != nil {
		finish(ctx, err)
		if errors.Is(err, modelkeys.ErrExists) {
			refuse(w, http.StatusConflict, "enrolment-in-progress", "another enrolment of the machine "+target+" wrote its credential since this one read it")
			return
		}
		e.eraseUnmade(r, path, run.Spec.CredentialVersion, target)
		refuse(w, http.StatusServiceUnavailable, "openbao-unavailable", "the enrolment credential was not stored: "+err.Error())
		return
	}
	_, err = c.dyn.Resource(machineRuns).Namespace(run.Namespace).Create(ctx, obj, metav1.CreateOptions{})
	finish(ctx, err)
	if err != nil {
		e.eraseUnmade(r, path, run.Spec.CredentialVersion, target)
		e.clusterRefuse(w, "the MachineRun "+run.Namespace+"/"+run.Name, err)
		return
	}
	writeJSON(w, http.StatusCreated, EnrolAnswer{Namespace: run.Namespace, Name: run.Name, Machine: target})
}

// liveEnrol answers the name of an enrol run of target in one of namespaces that has
// not ended, or "" when there is none. It lists the runs on the cluster, not from the
// cache: a run made a moment ago must be seen. It answers false after refusing the
// request when a list fails or a run is not readable.
func (e *Enrol) liveEnrol(ctx context.Context, w http.ResponseWriter, c *call, namespaces []string, target string) (string, bool) {
	for i, ns := range namespaces {
		if slices.Contains(namespaces[:i], ns) {
			continue
		}
		list, err := c.dyn.Resource(machineRuns).Namespace(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			e.clusterRefuse(w, "the MachineRuns of "+ns, err)
			return "", false
		}
		for j := range list.Items {
			run, err := v1alpha1.MachineRunFromUnstructured(&list.Items[j])
			if err != nil {
				refuse(w, http.StatusUnprocessableEntity, "run-invalid", fmt.Sprintf("the MachineRun %s/%s is not readable: %v", ns, list.Items[j].GetName(), err))
				return "", false
			}
			if operations.EnrolLive(run, target) {
				return ns + "/" + run.Name, true
			}
		}
	}
	return "", true
}

// eraseUnmade destroys the version of the credential written for a run that was not
// made, on its own context bounded by eraseBound: the request's context may be over.
// A destroy that fails is logged; the next enrolment of the machine destroys it.
func (e *Enrol) eraseUnmade(r *http.Request, path string, version int64, target string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), eraseBound)
	defer cancel()
	if err := e.Vault.Destroy(ctx, path, version); err != nil && e.Log != nil {
		e.Log.Error("machine enrolment: the credential of a run that was not made was not erased", "machine", target, "version", version, "error", err)
	}
}

// enrolName is the name of an enrolment run: enrol- and 16 hex digits of what
// it asks, who asks and when, as runName does for a patch run.
func enrolName(in *EnrolRequest, target, actor string, now time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{in.Namespace, in.Policy, target, actor, fmt.Sprint(now.UnixNano())}, "|")))
	return "enrol-" + hex.EncodeToString(sum[:8])
}
