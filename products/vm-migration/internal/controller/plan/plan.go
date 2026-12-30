package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	// ProviderField, NetworkMapField and StorageMapField index plans by the
	// objects they name.
	ProviderField   = "spec.provider"
	NetworkMapField = "spec.map.network"
	StorageMapField = "spec.map.storage"

	// ReasonValidated says validation ran on the facts of the machines.
	ReasonValidated = "Validated"
	// ReasonReady says no machine has a critical concern.
	ReasonReady = "Ready"
	// ReasonCriticalConcerns says a machine has a critical concern.
	ReasonCriticalConcerns = "CriticalConcerns"
	// ReasonMapNotFound says a map the plan names does not exist.
	ReasonMapNotFound = "MapNotFound"
	// ReasonMapNotReady says a map the plan names cannot be used yet.
	ReasonMapNotReady = "MapNotReady"
	// ReasonSourceNotDescribable says the provider's type has no machines to
	// describe in this version.
	ReasonSourceNotDescribable = "SourceNotDescribable"

	describeStep     = "describe"
	describeDeadline = 600
)

// indexes are the fields plans are indexed by, with the value of a plan.
var indexes = []struct {
	field string
	value func(*migrationv1alpha1.MigrationPlan) string
}{
	{ProviderField, func(p *migrationv1alpha1.MigrationPlan) string { return p.Spec.Provider }},
	{NetworkMapField, func(p *migrationv1alpha1.MigrationPlan) string { return p.Spec.Map.Network }},
	{StorageMapField, func(p *migrationv1alpha1.MigrationPlan) string { return p.Spec.Map.Storage }},
}

// index returns the index function of field.
func index(value func(*migrationv1alpha1.MigrationPlan) string) client.IndexerFunc {
	return func(o client.Object) []string {
		if p, ok := o.(*migrationv1alpha1.MigrationPlan); ok {
			return []string{value(p)}
		}
		return nil
	}
}

// MigrationPlanReconciler validates each MigrationPlan of its namespace against
// the facts of its machines, which a describe Job reads from the provider.
type MigrationPlanReconciler struct {
	Client client.Client
	// Pods reads the pods of the Jobs, uncached.
	Pods client.Reader
	// Logs reads the answer line of a pod.
	Logs   Logs
	Config Config
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// SetupWithManager registers the reconciler and its indexes with mgr.
func (r *MigrationPlanReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Pods == nil || r.Logs == nil {
		return errors.New("the migrationplan reconciler needs a pod reader and a log reader")
	}
	for _, ix := range indexes {
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &migrationv1alpha1.MigrationPlan{}, ix.field, index(ix.value)); err != nil {
			return err
		}
	}
	return ctrl.NewControllerManagedBy(mgr).Named("migrationplan").
		For(&migrationv1alpha1.MigrationPlan{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Watches(&migrationv1alpha1.SourceProvider{}, handler.EnqueueRequestsFromMapFunc(r.plansOf(ProviderField))).
		Watches(&migrationv1alpha1.NetworkMap{}, handler.EnqueueRequestsFromMapFunc(r.plansOf(NetworkMapField))).
		Watches(&migrationv1alpha1.StorageMap{}, handler.EnqueueRequestsFromMapFunc(r.plansOf(StorageMapField))).
		Complete(r)
}

// plansOf maps an object to the plans that name it in field.
func (r *MigrationPlanReconciler) plansOf(field string) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		if o.GetNamespace() != r.Config.Namespace {
			return nil
		}
		list := &migrationv1alpha1.MigrationPlanList{}
		if err := r.Client.List(ctx, list, client.InNamespace(o.GetNamespace()), client.MatchingFields{field: o.GetName()}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "listing the plans that name an object", "field", field, "name", o.GetName())
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}

// Reconcile validates one plan and writes its status when it changed.
func (r *MigrationPlanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	p := &migrationv1alpha1.MigrationPlan{}
	if err := r.Client.Get(ctx, req.NamespacedName, p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if p.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	before := p.Status.DeepCopy()
	if err := r.validate(ctx, p); err != nil {
		return ctrl.Result{}, err
	}
	p.Status.ObservedGeneration = p.Generation
	if equality.Semantic.DeepEqual(before, &p.Status) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.Client.Status().Update(ctx, p)
}

// answered starts the Validated message of every verdict read from the Job.
func answered(name string) string {
	return "the " + describeStep + " Job " + name + " answered: "
}

// settled says the Validated condition already holds the answer of the Job
// name. The name carries everything validation reads, so a change to any of it
// names another Job and validates again.
func settled(conds []metav1.Condition, name string) bool {
	c := meta.FindStatusCondition(conds, migrationv1alpha1.ConditionValidated)
	return c != nil && c.Status == metav1.ConditionTrue && strings.HasPrefix(c.Message, answered(name))
}

// validate sets the conditions and the machines of p. Without a verdict read
// from the source both conditions carry the same reason and p lists no
// machine.
func (r *MigrationPlanReconciler) validate(ctx context.Context, p *migrationv1alpha1.MigrationPlan) error {
	not := func(status metav1.ConditionStatus, reason, message string) error {
		r.set(p, migrationv1alpha1.ConditionValidated, status, reason, message)
		r.set(p, migrationv1alpha1.ConditionReady, status, reason, message)
		p.Status.VMs = nil
		return nil
	}
	key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: p.Namespace, Name: name} }
	sp := &migrationv1alpha1.SourceProvider{}
	if err := r.Client.Get(ctx, key(p.Spec.Provider), sp); apierrors.IsNotFound(err) {
		return not(metav1.ConditionFalse, migrationv1alpha1.ReasonProviderNotReady, "provider "+p.Spec.Provider+" does not exist")
	} else if err != nil {
		return err
	}
	if why := NotReady(sp); why != "" {
		return not(metav1.ConditionFalse, migrationv1alpha1.ReasonProviderNotReady, why)
	}
	if sp.Spec.Type != migrationv1alpha1.SourceProviderTypeVSphere {
		return not(metav1.ConditionFalse, ReasonSourceNotDescribable, fmt.Sprintf("provider %s is of type %s, whose machines are not described in this version", sp.Name, sp.Spec.Type))
	}
	nm, sm := &migrationv1alpha1.NetworkMap{}, &migrationv1alpha1.StorageMap{}
	for _, m := range []struct {
		name, kind string
		obj        client.Object
		provider   *string
		conds      *[]metav1.Condition
	}{
		{p.Spec.Map.Network, "network map " + p.Spec.Map.Network, nm, &nm.Spec.Provider, &nm.Status.Conditions},
		{p.Spec.Map.Storage, "storage map " + p.Spec.Map.Storage, sm, &sm.Spec.Provider, &sm.Status.Conditions},
	} {
		if err := r.Client.Get(ctx, key(m.name), m.obj); apierrors.IsNotFound(err) {
			return not(metav1.ConditionFalse, ReasonMapNotFound, m.kind+" does not exist")
		} else if err != nil {
			return err
		}
		if why := unusable(m.kind, m.obj, *m.provider, *m.conds, sp.Name); why != "" {
			return not(metav1.ConditionFalse, ReasonMapNotReady, why)
		}
	}
	database, err := regexp.Compile(r.Config.Database)
	if err != nil {
		return fmt.Errorf("the database name pattern: %w", err)
	}
	hashKey, err := json.Marshal([]any{"MigrationPlan", p.UID, p.Generation, sp.UID, sp.Generation, nm.UID, nm.Generation, nm.Status.Resolved, sm.UID, sm.Generation,
		r.Config.Landing, r.Config.RegistryHost, r.Config.WriterRegion, r.Config.Database})
	if err != nil {
		return err
	}
	name := jobs.JobName(string(hashKey), describeStep)
	if settled(p.Status.Conditions, name) {
		return nil
	}
	args := []string{describeStep, "--provider-url", sp.Spec.URL, "--thumbprint", sp.Spec.Thumbprint}
	for _, vm := range p.Spec.VMs {
		args = append(args, "--vm", vm.ID)
	}
	asker := Asker{Client: r.Client, Pods: r.Pods, Logs: r.Logs, Config: r.Config}
	ans, reason, message, err := asker.Ask(ctx, p, sp, string(hashKey), describeStep, describeDeadline, args)
	if err != nil {
		return err
	}
	if ans == nil {
		return not(metav1.ConditionUnknown, reason, message)
	}
	// The counts are pointers so that data without them is no verdict.
	var counts struct {
		Asked *int `json:"asked"`
		Found *int `json:"found"`
	}
	facts := map[string]source.Facts{}
	err = json.Unmarshal(ans.Data, &counts)
	if err == nil && (counts.Asked == nil || counts.Found == nil) {
		err = errors.New("the result counts no asked and found machines")
	}
	if err != nil {
		return not(metav1.ConditionUnknown, ReasonSourceUnreadable, answered(name)+"no counts: "+err.Error())
	}
	if *counts.Asked != len(p.Spec.VMs) {
		return not(metav1.ConditionUnknown, ReasonSourceUnreadable, fmt.Sprintf("%sit was asked about %d machines, but the plan names %d", answered(name), *counts.Asked, len(p.Spec.VMs)))
	}
	if err := validate.DecodeLine(ans.Log, &facts); err != nil {
		return not(metav1.ConditionUnknown, ReasonSourceUnreadable, answered(name)+"no facts: "+err.Error())
	}
	if len(facts) != *counts.Found {
		return not(metav1.ConditionUnknown, ReasonSourceUnreadable, fmt.Sprintf("%sthe facts of %d machines, but it found %d", answered(name), len(facts), *counts.Found))
	}
	concerns := validate.Plan(&p.Spec, facts, validate.Inputs{
		Network:      nm,
		Storage:      sm,
		Landing:      r.Config.Landing,
		RegistryHost: r.Config.RegistryHost,
		WriterRegion: r.Config.WriterRegion,
		Database:     database,
	})
	p.Status.VMs = validate.Status(&p.Spec, facts, concerns)
	now := metav1.NewTime(r.now())
	p.Status.ValidatedAt = &now
	r.set(p, migrationv1alpha1.ConditionValidated, metav1.ConditionTrue, ReasonValidated, fmt.Sprintf("%s%d of %d machines found", answered(name), *counts.Found, *counts.Asked))
	var critical []string
	for _, vm := range p.Spec.VMs {
		if validate.HasCritical(concerns[vm.ID]) {
			critical = append(critical, vm.ID)
		}
	}
	if len(critical) > 0 {
		r.set(p, migrationv1alpha1.ConditionReady, metav1.ConditionFalse, ReasonCriticalConcerns, fmt.Sprintf("%d machines have a critical concern: %s", len(critical), strings.Join(critical, ", ")))
		return nil
	}
	r.set(p, migrationv1alpha1.ConditionReady, metav1.ConditionTrue, ReasonReady, "no machine has a critical concern")
	return nil
}

// unusable says why the map m, described as kind, cannot serve a plan of the
// provider want, or "" when it can.
func unusable(kind string, m client.Object, provider string, conds []metav1.Condition, want string) string {
	c := meta.FindStatusCondition(conds, migrationv1alpha1.ConditionReady)
	switch {
	case m.GetDeletionTimestamp() != nil:
		return kind + " is being deleted"
	case provider != want:
		return fmt.Sprintf("%s belongs to provider %s, not %s", kind, provider, want)
	case c == nil || c.ObservedGeneration != m.GetGeneration():
		return fmt.Sprintf("%s has not been checked at its generation %d yet", kind, m.GetGeneration())
	case c.Status != metav1.ConditionTrue:
		return fmt.Sprintf("%s is not Ready: %s: %s", kind, c.Reason, c.Message)
	}
	return ""
}

func (r *MigrationPlanReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// set writes the condition typ of p.
func (r *MigrationPlanReconciler) set(p *migrationv1alpha1.MigrationPlan, typ string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:               typ,
		Status:             status,
		ObservedGeneration: p.Generation,
		Reason:             reason,
		Message:            cut(message),
		LastTransitionTime: metav1.NewTime(r.now()),
	})
}
