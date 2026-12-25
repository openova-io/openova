package migration

import (
	"context"
	"fmt"
	"sort"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const gib = int64(1) << 30

// target is what one machine is landed and copied with.
type target struct {
	vm    *migrationv1alpha1.PlanVM
	facts *migrationv1alpha1.PlanVMStatus
	// disks are the source disks by ascending key; the first is the root.
	disks []migrationv1alpha1.SourceDisk
	// classes is the storage class of each disk by key.
	classes map[int32]string
	subnet  string
	address string
}

// hashKey names the Jobs and claims of one machine.
func (p *pass) hashKey(id string) string { return p.mig.Name + "/" + id }

// disks finds the machine and its disks in the plan. A non-empty problem is
// why they are not there.
func (p *pass) disks(id string) (*target, string) {
	t := &target{vm: planVM(p.plan, id), classes: map[int32]string{}}
	if t.vm == nil {
		return nil, "the plan does not list the machine"
	}
	for i := range p.plan.Status.VMs {
		if p.plan.Status.VMs[i].ID == id {
			t.facts = &p.plan.Status.VMs[i]
		}
	}
	if t.facts == nil || len(t.facts.Disks) == 0 {
		return nil, "the plan holds no disk of the machine"
	}
	t.disks = append(t.disks, t.facts.Disks...)
	sort.Slice(t.disks, func(i, j int) bool { return t.disks[i].Key < t.disks[j].Key })
	for _, d := range t.disks {
		if d.CapacityBytes <= 0 {
			return nil, fmt.Sprintf("the disk %d has no capacity", d.Key)
		}
	}
	return t, ""
}

// resolve finds what the machine is landed with. A non-empty problem is why
// it cannot be.
func (p *pass) resolve(id string) (*target, string) {
	t, problem := p.disks(id)
	if problem != "" {
		return nil, problem
	}
	for _, d := range t.disks {
		for _, e := range p.storage.Spec.Map {
			if e.Source.ID == d.DatastoreID {
				t.classes[d.Key] = e.Destination.StorageClass
				break
			}
		}
		if t.classes[d.Key] == "" {
			return nil, fmt.Sprintf("the storage map %q has no storage class for the datastore %q of the disk %d", p.storage.Name, d.DatastoreID, d.Key)
		}
	}
	if most := p.r.Config.MaxDisksPerWorker; most > 0 && len(t.disks) > most {
		return nil, fmt.Sprintf("the machine has %d disks and one worker holds at most %d", len(t.disks), most)
	}
	if p.provider.Spec.Type == migrationv1alpha1.SourceProviderTypeImage && len(t.vm.Disks) != len(t.disks) {
		return nil, fmt.Sprintf("the plan gives %d disk images for %d disks", len(t.vm.Disks), len(t.disks))
	}
	if p.mig.Spec.Rehearsal {
		if p.r.Config.RehearsalSubnetID == "" {
			return nil, "a rehearsal needs the rehearsal subnet, which is not configured"
		}
		t.subnet = p.r.Config.RehearsalSubnetID
		return t, ""
	}
	if len(t.facts.NICs) == 0 {
		return nil, "the plan holds no network interface of the machine"
	}
	nic := t.facts.NICs[0]
	for _, n := range p.networks.Status.Resolved {
		if n.SourceID == nic.NetworkID {
			t.subnet = n.SubnetID
		}
	}
	if t.subnet == "" {
		return nil, fmt.Sprintf("the network map %q resolves no subnet for the network %q", p.networks.Name, nic.NetworkID)
	}
	t.address = t.vm.IP
	if t.address == "" {
		t.address = nic.IP
	}
	return t, ""
}

// prepare moves a Pending machine: it waits for the plan and any Migration
// holding the machine, lands its port, makes its claims and starts its copy.
func (p *pass) prepare(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	if !p.ready {
		return nil
	}
	holder, err := p.holder(ctx, m.ID)
	if err != nil {
		return err
	}
	if holder != "" {
		m.Error = &migrationv1alpha1.MachineError{
			Phase:   migrationv1alpha1.MachinePhasePending,
			Reason:  migrationv1alpha1.ReasonMachineBusy,
			Message: fmt.Sprintf("the Migration %q holds the machine", holder),
		}
		p.after(waitPoll)
		return nil
	}
	if m.Error != nil && m.Error.Reason == migrationv1alpha1.ReasonMachineBusy {
		m.Error = nil
	}
	t, problem := p.resolve(m.ID)
	if problem != "" {
		p.fail(m, "", problem)
		return nil
	}
	landed, err := p.land(ctx, m, t)
	if err != nil || !landed {
		return err
	}
	claims, err := p.claims(ctx, m, t, true)
	if err != nil || claims == nil {
		return err
	}
	if p.provider.Spec.Type == migrationv1alpha1.SourceProviderTypeImage {
		return p.fetch(ctx, m, t)
	}
	// A cold machine is copied in its cutover, from its fenced source; a
	// rehearsal fences none, so it copies the running source once first.
	if p.plan.Spec.Type != migrationv1alpha1.MigrationTypeWarm && !p.mig.Spec.Rehearsal {
		p.setPhase(m, migrationv1alpha1.MachinePhaseAwaitingCutover)
		return nil
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseInitialCopy)
	return p.sync(ctx, m)
}

// terminal says a Migration in this phase moves no machine any more.
func terminal(phase migrationv1alpha1.MigrationPhase) bool {
	switch phase {
	case migrationv1alpha1.MigrationPhaseAccepted, migrationv1alpha1.MigrationPhaseRolledBack,
		migrationv1alpha1.MigrationPhaseFailed, migrationv1alpha1.MigrationPhaseCanceled:
		return true
	}
	return false
}

func terminalMachine(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case migrationv1alpha1.MachinePhaseAccepted, migrationv1alpha1.MachinePhaseRolledBack,
		migrationv1alpha1.MachinePhaseFailed, migrationv1alpha1.MachinePhaseCanceled:
		return true
	}
	return false
}

// holder is the name of another Migration that holds the machine id of this
// provider, or "". A Migration whose machine is past Pending holds it; of two
// whose machine is still Pending, the older Migration holds it.
func (p *pass) holder(ctx context.Context, id string) (string, error) {
	list := &migrationv1alpha1.MigrationList{}
	if err := p.r.Client.List(ctx, list, client.InNamespace(p.mig.Namespace)); err != nil {
		return "", err
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID == p.mig.UID || other.DeletionTimestamp != nil || terminal(other.Status.Phase) {
			continue
		}
		listed, err := p.lists(ctx, other, id)
		if err != nil {
			return "", err
		}
		if !listed {
			continue
		}
		if m := machine(&other.Status, id); m != nil && m.Phase != migrationv1alpha1.MachinePhasePending {
			if !terminalMachine(m.Phase) {
				return other.Name, nil
			}
			continue
		}
		if older(other, p.mig) {
			return other.Name, nil
		}
	}
	return "", nil
}

// lists says other moves the machine id of this Migration's provider.
func (p *pass) lists(ctx context.Context, other *migrationv1alpha1.Migration, id string) (bool, error) {
	plan := &migrationv1alpha1.MigrationPlan{}
	if err := p.r.Client.Get(ctx, client.ObjectKey{Namespace: other.Namespace, Name: other.Spec.Plan}, plan); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if plan.Spec.Provider != p.plan.Spec.Provider {
		return false, nil
	}
	if len(other.Spec.VMs) > 0 {
		for _, vm := range other.Spec.VMs {
			if vm == id {
				return true, nil
			}
		}
		return false, nil
	}
	return planVM(plan, id) != nil, nil
}

func older(a, b *migrationv1alpha1.Migration) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// land makes the machine's landing Workspace at stage port and waits for its
// port. The Workspace is made once: a failed one fails the machine and is
// never made again.
func (p *pass) land(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target) (bool, error) {
	name := landing.Name(p.mig.Name, m.ID, p.mig.Spec.Rehearsal)
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.mig.Namespace, Name: name}, ws)
	switch {
	case notFound(err) && m.Workspace != "":
		p.fail(m, migrationv1alpha1.ReasonPortFailed, fmt.Sprintf("the landing Workspace %q is gone", m.Workspace))
		return false, nil
	case notFound(err):
		return false, p.createWorkspace(ctx, m, t, name)
	case err != nil:
		return false, err
	}
	if !p.owned(ws) {
		p.fail(m, migrationv1alpha1.ReasonPortFailed, fmt.Sprintf("the landing Workspace %q belongs to another object", name))
		return false, nil
	}
	m.Workspace = name
	ready, outputs, message := landing.Observe(ws)
	if ready {
		port := &migrationv1alpha1.LandedPort{
			ID:  outputs[landing.OutputPortID],
			MAC: outputs[landing.OutputMACAddress],
			IP:  outputs[landing.VarPrivateAddress],
		}
		// A rehearsal asks for no address and keeps the one the port reports.
		switch {
		case p.mig.Spec.Rehearsal:
		case p.r.Config.FixedAddress && port.IP != t.address:
			p.fail(m, migrationv1alpha1.ReasonPortFailed, fmt.Sprintf(
				"the port of the landing Workspace %q has the address %q, not the asked %s, and the pack honours private_address (landing.fixedAddress)", name, port.IP, t.address))
			return false, nil
		case !p.r.Config.FixedAddress:
			// The pack gives the port no address of the machine's: the
			// machine keeps the address it asked for until its server
			// reports its own.
			port.IP = t.address
		}
		m.Port = port
		m.Error = nil
		return true, nil
	}
	deadline := ws.GetCreationTimestamp().Add(p.r.Config.applyTimeout())
	if !p.now.Time.Before(deadline) {
		if message == "" {
			message = fmt.Sprintf("the landing Workspace %q gave no port within %s", name, p.r.Config.applyTimeout())
		}
		p.fail(m, migrationv1alpha1.ReasonPortFailed, message)
		return false, nil
	}
	if message != "" {
		m.Error = &migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending, Message: cut(message)}
	}
	p.after(deadline.Sub(p.now.Time))
	return false, nil
}

func (p *pass) createWorkspace(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target, name string) error {
	machineName := t.vm.TargetName
	if machineName == "" {
		machineName = t.vm.Name
	}
	if machineName == "" {
		machineName = m.ID
	}
	ws, err := landing.Render(landing.Inputs{
		Migration:        p.mig,
		VMID:             m.ID,
		Rehearsal:        p.mig.Spec.Rehearsal,
		ModuleSource:     p.r.Config.ModuleSource,
		VarFiles:         p.r.Config.VarFiles,
		MachineName:      machineName,
		MachineNamespace: p.plan.Spec.Target.Organization,
		Flavor:           t.vm.Flavor,
		Zone:             p.plan.Spec.Target.Zone,
		PrivateAddress:   t.address,
		SubnetID:         t.subnet,
		SecurityGroupIDs: p.r.Config.SecurityGroupIDs,
		Image:            p.r.Config.Image,
		MachineImages:    p.r.Config.MachineImages,
		RootDiskGiB:      int(gibOf(t.disks[0].CapacityBytes)),
	})
	if err != nil {
		p.fail(m, migrationv1alpha1.ReasonPortFailed, err.Error())
		return nil
	}
	// The Workspace reads copies of the pack's variable files: without them
	// no Workspace is made, and the machine waits and says why.
	if problem, err := p.copyVarFiles(ctx); err != nil || problem != "" {
		if problem != "" {
			m.Error = &migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending, Message: cut(problem)}
			p.after(waitPoll)
		}
		return err
	}
	m.Error = nil
	if err := p.r.Client.Create(ctx, ws); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	m.Workspace = name
	p.after(p.r.Config.applyTimeout())
	return nil
}

// gibOf is bytes rounded up to a whole GiB.
func gibOf(bytes int64) int64 { return (bytes + gib - 1) / gib }

// claims makes or reads the target claim of each disk, records the volume of
// each bound claim and keeps that volume when the claim goes. It returns the
// claims by key, or nil when the machine failed. A claim is made only when
// create is true; one missing later fails the machine. A volume is never
// deleted.
func (p *pass) claims(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target, create bool) (map[int32]*corev1.PersistentVolumeClaim, error) {
	key := p.hashKey(m.ID)
	out := map[int32]*corev1.PersistentVolumeClaim{}
	var disks []migrationv1alpha1.MachineDisk
	for _, d := range t.disks {
		disk := migrationv1alpha1.MachineDisk{Key: d.Key, CapacityBytes: d.CapacityBytes, Claim: jobs.ClaimName(key, d.Key)}
		for _, old := range m.Disks {
			if old.Key == d.Key {
				disk = old
				disk.CapacityBytes, disk.Claim = d.CapacityBytes, jobs.ClaimName(key, d.Key)
			}
		}
		pvc := &corev1.PersistentVolumeClaim{}
		err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.r.Config.Namespace, Name: disk.Claim}, pvc)
		switch {
		case notFound(err) && create:
			if pvc, err = p.createClaim(ctx, m.ID, disk, t.classes[d.Key]); err != nil {
				return nil, err
			}
		case notFound(err):
			p.fail(m, "", fmt.Sprintf("the claim %q of the disk %d is gone", disk.Claim, d.Key))
			return nil, nil
		case err != nil:
			return nil, err
		}
		if !p.owned(pvc) || pvc.Status.Phase == corev1.ClaimLost {
			p.fail(m, "", fmt.Sprintf("the claim %q of the disk %d is lost or belongs to another object", disk.Claim, d.Key))
			return nil, nil
		}
		if pvc.Status.Phase == corev1.ClaimBound && (disk.Volume == "" || disk.VolumeID == "") {
			if err := p.retain(ctx, pvc, &disk); err != nil {
				return nil, err
			}
		}
		out[d.Key] = pvc
		disks = append(disks, disk)
	}
	m.Disks = disks
	return out, nil
}

func (p *pass) createClaim(ctx context.Context, id string, disk migrationv1alpha1.MachineDisk, class string) (*corev1.PersistentVolumeClaim, error) {
	mode := p.r.Config.VolumeMode
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      disk.Claim,
			Namespace: p.r.Config.Namespace,
			Labels:    map[string]string{jobs.LabelMigration: p.mig.Name, jobs.LabelVM: id},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:       &mode,
			StorageClassName: &class,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(gibOf(disk.CapacityBytes)*gib, resource.BinarySI),
			}},
		},
	}
	if err := controllerutil.SetControllerReference(p.mig, pvc, p.r.Client.Scheme()); err != nil {
		return nil, err
	}
	if err := p.r.Client.Create(ctx, pvc); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		if err := p.r.Reader.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err != nil {
			return nil, err
		}
	}
	return pvc, nil
}

// retain sets the reclaim policy of a bound claim's volume to Retain and
// records the volume and its id: the volume handle of a volume of a CSI
// driver, and the volume's own name for any other, such as the host-path
// volumes of the local pack.
func (p *pass) retain(ctx context.Context, pvc *corev1.PersistentVolumeClaim, disk *migrationv1alpha1.MachineDisk) error {
	pv := &corev1.PersistentVolume{}
	if err := p.r.Reader.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv); err != nil {
		return err
	}
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		base := pv.DeepCopy()
		pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		if err := p.r.Client.Patch(ctx, pv, client.MergeFrom(base)); err != nil {
			return err
		}
	}
	disk.Volume, disk.VolumeID = pv.Name, pv.Name
	if pv.Spec.CSI != nil {
		disk.VolumeID = pv.Spec.CSI.VolumeHandle
	}
	return nil
}

// fetch runs the one Job that writes the disk images of a machine of an image
// provider to its claims.
func (p *pass) fetch(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target) error {
	in := p.inputs(m.ID, t)
	in.Args = []string{"fetch", "--vm", m.ID}
	for i, d := range t.disks {
		in.Args = append(in.Args, "--disk", fmt.Sprintf("%d=%s,url=%s,sha256=%s",
			d.Key, jobs.DevicePath(p.r.Config.VolumeMode, d.Key), t.vm.Disks[i].URL, t.vm.Disks[i].SHA256))
	}
	job, res, err := p.outcome(ctx, in.HashKey, "f0")
	switch {
	case err != nil:
		return err
	case job == nil:
		return p.start(ctx, m, t, in, "f0")
	case res == nil:
		return nil
	case res.OK:
		p.setPhase(m, migrationv1alpha1.MachinePhaseAwaitingCutover)
	default:
		p.fail(m, "", "the disk images were not fetched: "+describe(res))
	}
	return nil
}

// inputs are the Job inputs of a machine; the provider name is also the host
// bucket its connections are counted in.
func (p *pass) inputs(id string, t *target) jobs.Inputs {
	in := jobs.Inputs{HashKey: p.hashKey(id), VM: id, Host: p.provider.Name, Provider: p.provider.Name}
	if p.provider.Spec.DiskLibrary != nil {
		in.LibraryImage = p.provider.Spec.DiskLibrary.Image
	}
	for _, d := range t.disks {
		in.Disks = append(in.Disks, d.Key)
	}
	return in
}

// start creates a copy Job when the limits admit it.
func (p *pass) start(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target, in jobs.Inputs, step string) error {
	ok, err := p.admit(ctx, len(t.disks))
	if err != nil {
		return err
	}
	if !ok {
		p.after(waitPoll)
		return nil
	}
	_, err = p.r.startJob(ctx, p.mig, jobs.RoleCopy, step, in)
	return err
}

// outcome reads the Job of step: nil when it does not exist, with a nil
// result while it runs. A finished Job with no readable result gives a result
// that is not OK.
func (p *pass) outcome(ctx context.Context, hashKey, step string) (*batchv1.Job, *jobResult, error) {
	job := &batchv1.Job{}
	err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.r.Config.Namespace, Name: jobs.JobName(hashKey, step)}, job)
	if notFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !finished(job) {
		return job, nil, nil
	}
	pod, err := newestPod(ctx, p.r.Reader, job)
	if err != nil {
		return nil, nil, err
	}
	res, err := jobs.Result(pod)
	if err != nil {
		return job, &jobResult{message: fmt.Sprintf("the Job %s gave no result: %v", job.Name, err)}, nil
	}
	if res.OK && !complete(job) {
		return job, &jobResult{message: fmt.Sprintf("the Job %s failed although its pod reported success", job.Name)}, nil
	}
	return job, &jobResult{Result: res, read: true}, nil
}

// complete says the Job completed.
func complete(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// admit says the limits of the provider let one more machine with n disks
// copy now: at most machinesInFlight machines of the provider and at most
// connectionsPerHost disks of one host. A machine with more disks than that
// copies alone on its host.
func (p *pass) admit(ctx context.Context, n int) (bool, error) {
	inFlight, perHost := defaultMachinesInFlight, defaultConnectionsPerHost
	if l := p.provider.Spec.Limits; l != nil {
		if l.MachinesInFlight > 0 {
			inFlight = int(l.MachinesInFlight)
		}
		if l.ConnectionsPerHost > 0 {
			perHost = int(l.ConnectionsPerHost)
		}
	}
	list := &batchv1.JobList{}
	if err := p.r.Reader.List(ctx, list, client.InNamespace(p.r.Config.Namespace), client.HasLabels{jobs.LabelMigration}); err != nil {
		return false, err
	}
	machines, disks := 0, 0
	for i := range list.Items {
		job := &list.Items[i]
		labels := job.Spec.Template.Labels
		if finished(job) || labels[jobs.LabelRole] != jobs.RoleCopy || labels[jobs.LabelProvider] != p.provider.Name {
			continue
		}
		machines++
		if job.Labels[jobs.LabelHost] == p.provider.Name {
			for _, v := range job.Spec.Template.Spec.Volumes {
				if v.PersistentVolumeClaim != nil {
					disks++
				}
			}
		}
	}
	return machines < inFlight && (disks == 0 || disks+n <= perHost), nil
}

// jobResult is the result of a finished Job; read is false when the Job left
// none, and message then says why.
type jobResult struct {
	result.Result
	read    bool
	message string
}

func describe(r *jobResult) string {
	if !r.read {
		return r.message
	}
	if r.Error != nil {
		return string(r.Error.Reason) + ": " + r.Error.Message
	}
	return "the Job reported a failure"
}
