package migration

import (
	"context"
	"fmt"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
)

// The steps of the cutover Jobs of one machine.
const (
	fenceStep   = "fence"
	convertStep = "convert"
	probeStep   = "probe"
)

// defaultHookTimeout is the run time of a hook that names none, in seconds.
const defaultHookTimeout = 600

// The ports probed on a landed machine whose plan names none.
const (
	sshPort int32 = 22
	rdpPort int32 = 3389
)

// deadlineExceeded is the reason Kubernetes gives a Job stopped at its
// activeDeadlineSeconds.
const deadlineExceeded = "DeadlineExceeded"

// cuttingOver says a machine is in its cutover: fenced, or on its way to be.
func cuttingOver(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhaseFinalSync,
		migrationv1alpha1.MachinePhaseConverting, migrationv1alpha1.MachinePhaseLanding,
		migrationv1alpha1.MachinePhaseValidating:
		return true
	}
	return false
}

// move takes one step of a machine that copies or is cut over.
func (p *pass) move(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	switch m.Phase {
	case migrationv1alpha1.MachinePhaseFencing:
		return p.fencing(ctx, m)
	case migrationv1alpha1.MachinePhaseConverting:
		return p.convert(ctx, m)
	case migrationv1alpha1.MachinePhaseLanding:
		return p.server(ctx, m)
	case migrationv1alpha1.MachinePhaseValidating:
		return p.validate(ctx, m)
	}
	return p.sync(ctx, m)
}

// group is the key of the cutover group of a machine: the group its plan
// gives it, or the machine alone.
func (p *pass) group(id string) string {
	if vm := planVM(p.plan, id); vm != nil && vm.Group != "" {
		return "g:" + vm.Group
	}
	return "m:" + id
}

// wakeAtCutover asks for the Migration to be looked at again at its cutover
// while that lies ahead: a cold machine awaits the cutover from its first
// pass, and nothing else wakes the Migration at that time.
func (p *pass) wakeAtCutover() {
	c := p.mig.Spec.Cutover
	if c == nil || p.mig.Spec.Rehearsal || p.plan == nil || !p.ready || !p.now.Before(c) {
		return
	}
	p.after(c.Sub(p.now.Time))
}

// gather starts the cutover of every group whose time has come and whose
// machines all await it: a group is fenced together or not at all, so a
// machine of it that still copies, or failed, holds the others. The wave of
// the Migration, if it names one, admits the groups in its window, its order
// and its limit of machines in flight.
func (p *pass) gather(ctx context.Context) error {
	c := p.mig.Spec.Cutover
	if p.landingOff() {
		// No group is fenced: its machines would land. They wait, held.
		for i := range p.mig.Status.VMs {
			if m := &p.mig.Status.VMs[i]; m.Phase == migrationv1alpha1.MachinePhaseAwaitingCutover {
				p.hold(m)
			}
		}
		return nil
	}
	if c == nil || p.mig.Spec.Rehearsal || p.plan == nil || !p.ready || p.now.Before(c) {
		return nil
	}
	var slots *waveSlots
	st := &p.mig.Status
	var order []string
	members := map[string][]int{}
	for i := range st.VMs {
		k := p.group(st.VMs[i].ID)
		if _, ok := members[k]; !ok {
			order = append(order, k)
		}
		members[k] = append(members[k], i)
	}
	for _, k := range order {
		// A canceled member, or one whose cancel is asked or still runs, is
		// out of its group: it is never fenced and the others go without it.
		waiting, left := true, 0
		for _, i := range members[k] {
			m := &st.VMs[i]
			switch {
			case m.Phase == migrationv1alpha1.MachinePhaseCanceled, toCancel(p.mig, m):
			case m.Phase == migrationv1alpha1.MachinePhaseAwaitingCutover:
				left++
			default:
				waiting = false
			}
		}
		if !waiting || left == 0 {
			continue
		}
		if slots == nil {
			s, err := p.slots(ctx)
			if err != nil {
				return err
			}
			slots = s
		}
		if !slots.take(left) {
			if slots.retry > 0 {
				p.after(slots.retry)
			}
			return nil
		}
		for _, i := range members[k] {
			if m := &st.VMs[i]; m.Phase == migrationv1alpha1.MachinePhaseAwaitingCutover && !toCancel(p.mig, m) {
				p.setPhase(m, migrationv1alpha1.MachinePhaseFencing)
			}
		}
		p.after(time.Second)
	}
	return nil
}

// fencing runs the pre-cutover hooks of a machine, one at a time in the order
// of the plan, then fences its source once every machine of its group passed
// them. A hook that fails and aborts stops the whole group before any fence.
func (p *pass) fencing(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	for _, hook := range p.plan.Spec.Hooks {
		if hook.Phase != migrationv1alpha1.HookPhasePreCutover {
			continue
		}
		run, err := p.runHook(ctx, m, hook)
		if err != nil {
			return err
		}
		if run.Result == "" || stops(hook, run) {
			break
		}
	}
	group := p.group(m.ID)
	done := true
	for i := range p.mig.Status.VMs {
		o := &p.mig.Status.VMs[i]
		if o.Phase != migrationv1alpha1.MachinePhaseFencing || p.group(o.ID) != group {
			continue
		}
		passed, stop := p.preHooks(o)
		if stop != "" {
			p.abort(group, stop)
			return nil
		}
		done = done && passed
	}
	if !done {
		p.after(waitPoll)
		return nil
	}
	return p.fence(ctx, m)
}

// preHooks reads the recorded pre-cutover hook runs of a machine: done when
// each hook has a result, and why the cutover stops when one that aborts did
// not pass.
func (p *pass) preHooks(m *migrationv1alpha1.MachineStatus) (bool, string) {
	for _, hook := range p.plan.Spec.Hooks {
		if hook.Phase != migrationv1alpha1.HookPhasePreCutover {
			continue
		}
		run := findRun(m, hook)
		if run == nil || run.Result == "" {
			return false, ""
		}
		if stops(hook, run) {
			return true, fmt.Sprintf("the hook %s of %s ended %s; the cutover of its group stops before the fence and the source keeps running",
				hook.Name, m.ID, run.Result)
		}
	}
	return true, ""
}

// stops says a hook run ends the cutover of its group.
func stops(hook migrationv1alpha1.PlanHook, run *migrationv1alpha1.HookRun) bool {
	return run.Result != "" && run.Result != migrationv1alpha1.HookResultPassed &&
		hook.OnFailure != migrationv1alpha1.HookFailureContinue
}

// abort fails every machine of a group that is not fenced yet.
func (p *pass) abort(group, message string) {
	for i := range p.mig.Status.VMs {
		o := &p.mig.Status.VMs[i]
		if o.Phase == migrationv1alpha1.MachinePhaseFencing && p.group(o.ID) == group {
			p.fail(o, "", message)
		}
	}
}

func findRun(m *migrationv1alpha1.MachineStatus, hook migrationv1alpha1.PlanHook) *migrationv1alpha1.HookRun {
	for i := range m.Hooks {
		if m.Hooks[i].Name == hook.Name && m.Hooks[i].Phase == hook.Phase {
			return &m.Hooks[i]
		}
	}
	return nil
}

// runHook starts a hook or reads how it ended, and records it in the machine.
// A hook of the whole Migration has one Job, shared by its machines.
func (p *pass) runHook(ctx context.Context, m *migrationv1alpha1.MachineStatus, hook migrationv1alpha1.PlanHook) (*migrationv1alpha1.HookRun, error) {
	run := findRun(m, hook)
	if run == nil {
		m.Hooks = append(m.Hooks, migrationv1alpha1.HookRun{Name: hook.Name, Phase: hook.Phase})
		run = &m.Hooks[len(m.Hooks)-1]
	}
	if run.Result != "" {
		return run, nil
	}
	hashKey, vm, name := p.hashKey(m.ID), m.ID, m.Name
	if hook.Scope == migrationv1alpha1.HookScopePerMigration {
		hashKey, vm, name = p.mig.Name, "", ""
		// The one Job of the hook is gone an hour after its end, perhaps
		// before a later group reaches it: what another machine recorded of
		// the hook is read, and the hook is not run again.
		if shared := p.sharedRun(m, hook); shared != nil {
			if shared.Result != "" {
				shared.DeepCopyInto(run)
				return run, nil
			}
			if run.StartedAt == nil {
				run.StartedAt = shared.StartedAt.DeepCopy()
			}
		}
	}
	step := hookStep(hook)
	run.Job = jobs.JobName(hashKey, step)
	job := &batchv1.Job{}
	err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.r.Config.Namespace, Name: run.Job}, job)
	switch {
	case notFound(err) && run.StartedAt != nil:
		// The Job was started and is gone before its end was read: the
		// hook is not run a second time, and its unknown end is a failure.
		run.Result = migrationv1alpha1.HookResultFailed
		ended := p.now
		run.FinishedAt = &ended
	case notFound(err):
		timeout := int64(hook.TimeoutSeconds)
		if timeout <= 0 {
			timeout = defaultHookTimeout
		}
		in := jobs.Inputs{HashKey: hashKey, VM: vm, Image: hook.Image, DeadlineSeconds: timeout, Args: hook.Args}
		env := []corev1.EnvVar{{Name: "MIGRATION", Value: p.mig.Name}, {Name: "VM_ID", Value: vm}, {Name: "VM_NAME", Value: name}}
		if _, err := p.r.startJobEnv(ctx, p.mig, jobs.RoleProbe, step, in, env); err != nil {
			return nil, err
		}
		started := p.now
		run.StartedAt = &started
		p.after(waitPoll)
	case err != nil:
		return nil, err
	case !finished(job):
		if run.StartedAt == nil {
			started := job.CreationTimestamp
			run.StartedAt = &started
		}
		p.after(waitPoll)
	default:
		run.Result = hookResult(job)
		ended := p.now
		run.FinishedAt = &ended
	}
	return run, nil
}

// sharedRun is what another machine recorded of a hook of the whole
// Migration: a run with a result first, else a run that was started.
func (p *pass) sharedRun(m *migrationv1alpha1.MachineStatus, hook migrationv1alpha1.PlanHook) *migrationv1alpha1.HookRun {
	var started *migrationv1alpha1.HookRun
	for i := range p.mig.Status.VMs {
		o := &p.mig.Status.VMs[i]
		if o.ID == m.ID {
			continue
		}
		run := findRun(o, hook)
		switch {
		case run == nil:
		case run.Result != "":
			return run
		case run.StartedAt != nil && started == nil:
			started = run
		}
	}
	return started
}

// hookStep is the step of the Job of a hook.
func hookStep(hook migrationv1alpha1.PlanHook) string {
	prefix := "pre-"
	if hook.Phase == migrationv1alpha1.HookPhasePostCutover {
		prefix = "post-"
	}
	return prefix + jobs.Hash(hook.Name)
}

// hookResult is how a finished hook Job ended.
func hookResult(job *batchv1.Job) migrationv1alpha1.HookResult {
	if complete(job) {
		return migrationv1alpha1.HookResultPassed
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && c.Reason == deadlineExceeded {
			return migrationv1alpha1.HookResultTimedOut
		}
	}
	return migrationv1alpha1.HookResultFailed
}

// fence stops the source machine. Once it is stopped the ledger asks for one
// last cycle from the powered-off source, and the downtime starts. A source
// that could not be fenced keeps running and the machine fails.
func (p *pass) fence(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	if p.provider.Spec.Type == migrationv1alpha1.SourceProviderTypeImage {
		// An image has no running source: there is nothing to fence and no
		// last cycle to copy.
		started := p.now
		m.Downtime = &migrationv1alpha1.Downtime{StartedAt: &started}
		p.setPhase(m, migrationv1alpha1.MachinePhaseConverting)
		p.after(time.Second)
		return nil
	}
	t, problem := p.disks(m.ID)
	if problem != "" {
		p.fail(m, "", problem)
		return nil
	}
	in := jobs.Inputs{HashKey: p.hashKey(m.ID), VM: m.ID, Host: p.provider.Name, Provider: p.provider.Name}
	in.Args = append(append([]string{"fence"}, p.sourceArgs()...), "--vm", m.ID, "--migration", p.mig.Name)
	job, res, err := p.outcome(ctx, in.HashKey, fenceStep)
	switch {
	case err != nil:
		return err
	case job == nil:
		p.after(waitPoll)
		_, err := p.r.startJob(ctx, p.mig, jobs.RoleSource, fenceStep, in)
		return err
	case res == nil:
		p.after(waitPoll)
		return nil
	case !res.read:
		// Without a result whether the source is powered off is not known:
		// the fence state is left unset, never None.
		p.fail(m, "", describe(res)+"; the fence Job left no readable result, so whether the source is powered off is not known; the cutover of this machine stops")
		return nil
	case !res.OK:
		m.Fence = &migrationv1alpha1.Fence{State: migrationv1alpha1.FenceStateNone}
		p.fail(m, "", describe(res)+"; the fence failed and the source keeps running")
		return nil
	}
	claims, err := p.claims(ctx, m, t, false)
	if err != nil || claims == nil {
		return err
	}
	root := claims[t.disks[0].Key]
	l, err := readLedger(root)
	if err != nil {
		p.fail(m, "", err.Error())
		return nil
	}
	if l.FinalFrom == nil {
		from := l.Cycle
		l.FinalFrom = &from
		if err := p.save(ctx, root, l); err != nil {
			return err
		}
	}
	at, started := p.now, p.now
	m.Fence = &migrationv1alpha1.Fence{State: migrationv1alpha1.FenceStateFenced, At: &at}
	m.Downtime = &migrationv1alpha1.Downtime{StartedAt: &started}
	p.setPhase(m, migrationv1alpha1.MachinePhaseFinalSync)
	p.after(time.Second)
	return nil
}

// convert makes the copied disks boot on the target: drivers, boot loader and
// the landed network card. Then it lets go of the disks.
func (p *pass) convert(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	t, problem := p.disks(m.ID)
	if problem != "" {
		p.fail(m, "", problem)
		return nil
	}
	if detached(m) {
		return p.detach(ctx, m)
	}
	claims, err := p.claims(ctx, m, t, false)
	if err != nil || claims == nil {
		return err
	}
	root := claims[t.disks[0].Key]
	l, err := readLedger(root)
	if err != nil {
		p.fail(m, "", err.Error())
		return nil
	}
	job, res, err := p.outcome(ctx, p.hashKey(m.ID), convertStep)
	switch {
	case err != nil:
		return err
	case job == nil && l.Convert != "":
		// The Job lives an hour after its end: once it is gone, its end is
		// not known, and the disks are not converted a second time.
		p.fail(m, "", fmt.Sprintf("the convert Job %s is gone before its end was read; the disks are not converted a second time and the source stays fenced", l.Convert))
		return nil
	case job == nil:
		return p.startConvert(ctx, m, t, root, l)
	case l.Convert == "":
		// A Job made in a pass whose ledger write was lost is recorded
		// when it is first seen.
		l.Convert = job.Name
		if err := p.save(ctx, root, l); err != nil {
			return err
		}
	}
	switch {
	case res == nil:
		p.after(waitPoll)
		return nil
	case !res.read || !res.OK:
		p.fail(m, "", describe(res)+p.sourceNote())
		return nil
	}
	// The claims are let go in the next pass: a pass cut here converts no
	// disk twice, as the cleared claims say the conversion is done.
	for i := range m.Disks {
		m.Disks[i].Claim = ""
	}
	p.after(time.Second)
	return nil
}

// sourceNote says what became of the source when a cutover step failed: a
// rehearsal never fenced it.
func (p *pass) sourceNote() string {
	if p.mig.Spec.Rehearsal {
		return "; the source was never fenced and keeps running"
	}
	return "; the source stays fenced"
}

// detached says the conversion is done and the claims are let go.
func detached(m *migrationv1alpha1.MachineStatus) bool {
	if len(m.Disks) == 0 {
		return false
	}
	for _, d := range m.Disks {
		if d.Claim != "" {
			return false
		}
	}
	return true
}

// startConvert makes the convert Job and records its name in the ledger.
func (p *pass) startConvert(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target, root *corev1.PersistentVolumeClaim, l *ledger) error {
	if m.Port == nil || len(t.facts.NICs) == 0 {
		p.fail(m, "", "the machine has no landed port or no source network card to convert to it; the source stays fenced")
		return nil
	}
	args := []string{"convert"}
	for _, d := range t.disks {
		args = append(args, "--disk", jobs.DevicePath(p.r.Config.VolumeMode, d.Key))
	}
	nic := t.facts.NICs[0]
	args = append(args, "--guest-family", string(t.facts.GuestFamily), "--firmware", string(t.facts.Firmware),
		"--nic", fmt.Sprintf("%s=%s,ip=%s,prefix=%d,gw=%s", nic.MAC, m.Port.MAC, m.Port.IP, nic.Prefix, nic.Gateway))
	in := p.inputs(m.ID, t)
	in.Args = args
	p.after(waitPoll)
	if _, err := p.r.startJob(ctx, p.mig, jobs.RoleConvert, convertStep, in); err != nil {
		return err
	}
	l.Convert = jobs.JobName(in.HashKey, convertStep)
	return p.save(ctx, root, l)
}

// detach deletes the Jobs and the claims that held the disks of the machine;
// the volumes are retained. The machine lands once no node holds one of them.
func (p *pass) detach(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	hashKey := p.hashKey(m.ID)
	if err := p.dropJobs(ctx, hashKey, jobs.RoleCopy, jobs.RoleConvert); err != nil {
		return err
	}
	for _, d := range m.Disks {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: p.r.Config.Namespace, Name: jobs.ClaimName(hashKey, d.Key)}}
		if err := p.r.Client.Delete(ctx, pvc); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	attachments := &storagev1.VolumeAttachmentList{}
	if err := p.r.Reader.List(ctx, attachments); err != nil {
		return err
	}
	for _, a := range attachments.Items {
		if v := a.Spec.Source.PersistentVolumeName; v != nil && holds(m, *v) {
			p.after(waitPoll)
			return nil
		}
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseLanding)
	p.after(time.Second)
	return nil
}

// holds says a volume is one of the machine's disks.
func holds(m *migrationv1alpha1.MachineStatus, volume string) bool {
	for _, d := range m.Disks {
		if d.Volume != "" && d.Volume == volume {
			return true
		}
	}
	return false
}

// server turns the landed port into a server that boots from the copied
// volumes, and checks the server kept the landed address.
func (p *pass) server(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	t, problem := p.disks(m.ID)
	if problem != "" {
		p.fail(m, migrationv1alpha1.ReasonLandingFailed, problem)
		return nil
	}
	if m.Port == nil {
		p.fail(m, migrationv1alpha1.ReasonLandingFailed, "the machine has no landed port")
		return nil
	}
	name := landing.Name(p.mig.Name, m.ID, p.mig.Spec.Rehearsal)
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	if err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.mig.Namespace, Name: name}, ws); err != nil {
		if notFound(err) {
			p.fail(m, migrationv1alpha1.ReasonLandingFailed, fmt.Sprintf("the Workspace %s is gone", name))
			return nil
		}
		return err
	}
	since := p.now.Time
	if m.PhaseSince != nil {
		since = m.PhaseSince.Time
	}
	deadline := since.Add(p.r.Config.applyTimeout())
	late := !p.now.Before(&metav1.Time{Time: deadline})
	if landing.Stage(ws) != landing.StageServer {
		// The server reads the variable files as they are now; one that
		// cannot be copied fails the landing, and the source stays fenced.
		if problem, err := p.copyVarFiles(ctx); err != nil || problem != "" {
			if problem != "" {
				p.fail(m, migrationv1alpha1.ReasonLandingFailed, problem)
			}
			return err
		}
		var boot string
		var data []string
		for i, d := range t.disks {
			id := volumeID(m, d.Key)
			if i == 0 {
				boot = id
			} else {
				data = append(data, id)
			}
		}
		// A cutover's server is kept when its Workspace is deleted; a
		// rehearsal's is not, as its source runs on.
		patch, err := landing.ToServer(ws, boot, data, string(t.facts.GuestFamily), string(t.facts.Firmware), !p.mig.Spec.Rehearsal)
		if err != nil {
			p.fail(m, migrationv1alpha1.ReasonLandingFailed, err.Error())
			return nil
		}
		p.after(waitPoll)
		err = p.r.Client.Patch(ctx, ws, patch)
		if err != nil && late {
			p.fail(m, migrationv1alpha1.ReasonLandingFailed, fmt.Sprintf("the Workspace %s was not moved to its server in %s: %v", name, p.r.Config.applyTimeout(), err))
			return nil
		}
		return err
	}
	ready, outputs, message := landing.Observe(ws)
	if ready && !p.r.Config.FixedAddress && outputs[landing.VarPrivateAddress] == "" {
		ready, message = false, "the server reports no address"
	}
	if !ready {
		if late {
			if message == "" {
				message = "the server is not ready"
			}
			p.fail(m, migrationv1alpha1.ReasonLandingFailed, fmt.Sprintf("the server of the Workspace %s is not ready after %s: %s", name, p.r.Config.applyTimeout(), message))
			return nil
		}
		p.after(deadline.Sub(p.now.Time))
		return nil
	}
	if !p.r.Config.FixedAddress {
		// The pack gives the server an address of its own
		// (landing.fixedAddress false): that is the landed address.
		m.Port.IP = outputs[landing.VarPrivateAddress]
	}
	if address := outputs[landing.VarPrivateAddress]; address != m.Port.IP {
		p.fail(m, migrationv1alpha1.ReasonAddressNotPreserved, fmt.Sprintf("the server has the address %q, not the landed %s", address, m.Port.IP))
		return nil
	}
	m.ServerID = outputs[landing.OutputCloudID]
	p.setPhase(m, migrationv1alpha1.MachinePhaseValidating)
	p.after(time.Second)
	return nil
}

// volumeID is the cloud volume of the disk key of the machine.
func volumeID(m *migrationv1alpha1.MachineStatus, key int32) string {
	for _, d := range m.Disks {
		if d.Key == key {
			return d.VolumeID
		}
	}
	return ""
}

// validate probes the landed machine on its address, ends the downtime and
// runs the post-cutover hooks. A post-cutover hook that fails is recorded and
// does not undo the landing.
func (p *pass) validate(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	t, problem := p.disks(m.ID)
	if problem != "" {
		p.fail(m, "", problem)
		return nil
	}
	if m.Port == nil || m.Port.IP == "" {
		p.fail(m, "", "the machine has no landed port with an address to probe"+p.sourceNote())
		return nil
	}
	in := jobs.Inputs{HashKey: p.hashKey(m.ID), VM: m.ID, Args: []string{"probe", "--address", m.Port.IP}}
	for _, port := range probePorts(t) {
		in.Args = append(in.Args, "--port", strconv.Itoa(int(port)))
	}
	job, res, err := p.outcome(ctx, in.HashKey, probeStep)
	switch {
	case err != nil:
		return err
	case job == nil:
		p.after(waitPoll)
		_, err := p.r.startJob(ctx, p.mig, jobs.RoleProbe, probeStep, in)
		return err
	case res == nil:
		p.after(waitPoll)
		return nil
	case !res.read || !res.OK:
		p.fail(m, "", describe(res)+p.sourceNote())
		return nil
	}
	if d := m.Downtime; d != nil && d.StartedAt != nil && d.EndedAt == nil {
		ended := p.now
		d.EndedAt = &ended
		d.Seconds = int64(p.now.Sub(d.StartedAt.Time) / time.Second)
	}
	for _, hook := range p.plan.Spec.Hooks {
		if hook.Phase != migrationv1alpha1.HookPhasePostCutover {
			continue
		}
		run, err := p.runHook(ctx, m, hook)
		if err != nil {
			return err
		}
		if run.Result == "" {
			return nil
		}
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseLanded)
	return nil
}

// probePorts are the ports the plan names for the machine, else the remote
// login port of its guest.
func probePorts(t *target) []int32 {
	if len(t.vm.Probes) > 0 {
		return t.vm.Probes
	}
	if t.facts.GuestFamily == migrationv1alpha1.GuestFamilyWindows {
		return []int32{rdpPort}
	}
	return []int32{sshPort}
}
