package openova

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// ─── A virtual machine Application is platform usage ────────────────────────
//
// An Application of bp-virtual-machine is a VirtualMachine composite resource
// (compose.openova.io/v1alpha1), named after the Application in the
// Organization's namespace. The platform collector meters it on the same
// openova-org source, the same hour slices and the same idempotent upsert as
// the Organization's pods and PVCs — no new source kind:
//
//   - compute: one vm.<flavor> hour per hour, only while the composite
//     resource's status.powerState is Running (the power state the cloud
//     reports). Stopped, unknown or not yet reported bills no compute;
//   - disk: the root disk plus every data disk, on the storage meter
//     k8s.pvc_gb, for every hour the composite resource exists, running or
//     not — a stopped machine still holds its disks.
//
// The size comes from the parameters the Application was installed with:
// spec.flavor, spec.rootDisk.sizeGiB and spec.dataDisks[].sizeGiB. A flavor
// is priced by a price item for its SKU; the collector holds no flavor table.

var vmGVR = schema.GroupVersionResource{Group: "compose.openova.io", Version: "v1alpha1", Resource: "virtualmachines"}

const (
	// vmBlueprintLabel / vmBlueprint select the composite resources of
	// bp-virtual-machine; the chart puts this label on every object it renders.
	vmBlueprintLabel = "catalyst.openova.io/blueprint"
	vmBlueprint      = "bp-virtual-machine"
	// vmRunning is the one power state that bills compute.
	vmRunning = "Running"
	// gibToGB converts the disk sizes the parameters give in GiB to the
	// decimal GB the storage meter is measured in (a PVC's capacity / 1e9).
	gibToGB = 1.073741824
	// vmSyncWait bounds how long the first emission waits for the
	// VirtualMachine cache. Emitting before it is filled would advance the
	// source's collection stamp past hours no VM was yet known for; waiting
	// without a bound would stop pod and PVC metering on a cluster without
	// the resource type.
	vmSyncWait = 30 * time.Second
	// vmUnreadableMetric counts the informer events of composite resources
	// whose size or power state could not be read — events, not machines: a
	// resync, or the replay when a namespace's Organization is learned or
	// changes, counts the same machine again. A tracked machine keeps its last
	// good size; an untracked one is not billed.
	vmUnreadableMetric = "chargeback_platform_vm_unreadable_total"
)

// vmFlavorPattern is the flavor pattern the VirtualMachine schema admits.
var vmFlavorPattern = regexp.MustCompile(`^[a-z0-9]+([.][a-z0-9]+)*$`)

// vmSize is a virtual machine's billable size in one hour slice.
type vmSize struct {
	flavor  string
	gb      float64
	running bool
}

// ObserveVM tracks a VirtualMachine composite resource in an Organization
// namespace. An object that is not a bp-virtual-machine Application, or that
// sits outside an Organization namespace, is not tracked. No release of the
// platform holds a virtual machine, so each one is the customer's. A size or power
// state that cannot be read is an error, and a resource already tracked keeps
// the last size it was read at.
func (c *PlatformCollector) ObserveVM(u *unstructured.Unstructured) error {
	return c.observeVM(u, false)
}

// observeVM is ObserveVM; with onlyNew it adds a machine that is not tracked
// yet and leaves a tracked one — open or closed — exactly as it is.
func (c *PlatformCollector) observeVM(u *unstructured.Unstructured, onlyNew bool) error {
	c.init()
	ns := u.GetNamespace()
	labels := u.GetLabels()
	if labels[vmBlueprintLabel] != vmBlueprint {
		return nil
	}
	key := resourceKey("vm", ns, u.GetName(), string(u.GetUID()))
	c.mu.Lock()
	org, ok := c.nsOrg[ns]
	_, tracked := c.res[key]
	c.mu.Unlock()
	if !ok || (onlyNew && tracked) {
		return nil
	}
	sz, err := readVMSize(u)
	if err != nil {
		return fmt.Errorf("virtual machine %s/%s: %w", ns, u.GetName(), err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	tr, ok := c.res[key]
	if ok && onlyNew {
		return nil
	}
	if !ok {
		tr = &trackedResource{Org: org, Namespace: ns, Name: u.GetName(), Kind: "vm", Created: u.GetCreationTimestamp().UTC()}
		if tr.Created.IsZero() {
			tr.Created = c.now()
		}
		// The namespace's owner pays from the instant it became the owner,
		// never for hours before it (observeNamespace).
		if since := c.ownerSince[ns]; since.After(tr.Created) {
			tr.Created = since
		}
		c.res[key] = tr
	}
	tr.Flavor, tr.DiskGB, tr.Running = sz.flavor, sz.gb, sz.running
	c.noteSize(tr, c.now())
	tr.Tags = platformTags(labels)
	if ts := u.GetDeletionTimestamp(); ts != nil {
		tr.Deleted = ts.UTC()
	} else {
		tr.Deleted = time.Time{}
	}
	c.dirty[tr.Org] = true
	return nil
}

// ObserveVMDeleted closes a virtual machine's billing window.
func (c *PlatformCollector) ObserveVMDeleted(u *unstructured.Unstructured) {
	c.closeResource(resourceKey("vm", u.GetNamespace(), u.GetName(), string(u.GetUID())), u.GetDeletionTimestamp())
}

// readVMSize reads the flavor, the disk sizes and the power state of a
// VirtualMachine composite resource.
func readVMSize(u *unstructured.Unstructured) (vmSize, error) {
	var out vmSize
	flavor, found, err := unstructured.NestedString(u.Object, "spec", "flavor")
	if err != nil {
		return out, fmt.Errorf("spec.flavor: %w", err)
	}
	if !found || !vmFlavorPattern.MatchString(flavor) || len(flavor) > 63 {
		return out, fmt.Errorf("spec.flavor %q is not a flavor", flavor)
	}
	root, err := diskGiB(u.Object, "spec.rootDisk", "spec", "rootDisk", "sizeGiB")
	if err != nil {
		return out, err
	}
	gib := root
	disks, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", "dataDisks")
	if err != nil {
		return out, fmt.Errorf("spec.dataDisks: %w", err)
	}
	if found && disks != nil {
		list, ok := disks.([]any)
		if !ok {
			return out, fmt.Errorf("spec.dataDisks is a %T, not a list", disks)
		}
		for i, d := range list {
			m, ok := d.(map[string]any)
			if !ok {
				return out, fmt.Errorf("spec.dataDisks[%d] is a %T, not an object", i, d)
			}
			n, err := diskGiB(m, fmt.Sprintf("spec.dataDisks[%d]", i), "sizeGiB")
			if err != nil {
				return out, err
			}
			gib += n
		}
	}
	power, _, err := unstructured.NestedString(u.Object, "status", "powerState")
	if err != nil {
		return out, fmt.Errorf("status.powerState: %w", err)
	}
	out.flavor = flavor
	out.gb = float64(gib) * gibToGB
	out.running = power == vmRunning
	return out, nil
}

// diskGiB reads a disk's sizeGiB: a positive whole number of GiB, at most
// math.MaxInt32. An absent, non-numeric, fractional, zero, negative or larger
// size is an error — a disk the schema never admits is not billed as an empty
// one.
func diskGiB(obj map[string]any, what string, path ...string) (int64, error) {
	v, found, err := unstructured.NestedFieldNoCopy(obj, path...)
	if err != nil {
		return 0, fmt.Errorf("%s.sizeGiB: %w", what, err)
	}
	if !found {
		return 0, fmt.Errorf("%s.sizeGiB is missing", what)
	}
	var n int64
	switch x := v.(type) {
	case int64:
		n = x
	case int32:
		n = int64(x)
	case int:
		n = int64(x)
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) {
			return 0, fmt.Errorf("%s.sizeGiB %v is not a whole number", what, x)
		}
		if x <= 0 {
			return 0, fmt.Errorf("%s.sizeGiB %v is not a positive size", what, x)
		}
		if x > math.MaxInt32 {
			return 0, fmt.Errorf("%s.sizeGiB %v is out of range", what, x)
		}
		n = int64(x)
	default:
		return 0, fmt.Errorf("%s.sizeGiB is a %T, not a number", what, v)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s.sizeGiB %d is not a positive size", what, n)
	}
	if n > math.MaxInt32 {
		return 0, fmt.Errorf("%s.sizeGiB %d is out of range", what, n)
	}
	return n, nil
}

// vmShapeOf renders a virtual machine's billable size as a shape token.
func vmShapeOf(tr *trackedResource) string {
	run := "0"
	if tr.Running {
		run = "1"
	}
	return "vm=" + tr.Flavor + ",gb=" + fmtFactor(tr.DiskGB) + ",run=" + run
}

// parseVMShape decodes a virtual machine shape token. ok is false for an
// empty or unreadable token — a key missing, repeated or unknown — and the
// caller then bills at the last observed size.
func parseVMShape(shape string) (vmSize, bool) {
	var out vmSize
	seen := map[string]bool{}
	for _, part := range strings.Split(shape, ",") {
		k, v, found := strings.Cut(part, "=")
		if !found || seen[k] {
			return vmSize{}, false
		}
		switch k {
		case "vm":
			if !vmFlavorPattern.MatchString(v) {
				return vmSize{}, false
			}
			out.flavor = v
		case "gb":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || !(f > 0) || math.IsInf(f, 0) {
				return vmSize{}, false
			}
			out.gb = f
		case "run":
			switch v {
			case "1":
				out.running = true
			case "0":
				out.running = false
			default:
				return vmSize{}, false
			}
		default:
			return vmSize{}, false
		}
		seen[k] = true
	}
	if len(seen) != 3 {
		return vmSize{}, false
	}
	return out, true
}

// vmSKUs is a virtual machine's billable lines for ONE hour slice: the disk
// always, the compute hour of its flavor only while it runs.
func vmSKUs(tr *trackedResource, shape string) []skuLine {
	sz, ok := parseVMShape(shape)
	if !ok {
		sz = vmSize{flavor: tr.Flavor, gb: tr.DiskGB, running: tr.Running}
	}
	out := []skuLine{{sku: SKUPVC, unit: UnitPVC, factor: sz.gb}}
	if sz.running {
		out = append(out, skuLine{sku: store.VMSKU(sz.flavor), unit: store.UnitVMHour, factor: 1})
	}
	return out
}

// lineClass is the meter class of a platform line: the running time of a
// virtual machine for a vm.<flavor> hour, the platform class of every other
// SKU (a virtual machine's disk is platform storage like a PVC's).
func lineClass(sku string) string {
	if strings.HasPrefix(sku, store.SKUVMPrefix) {
		return store.MeterClassComputeInstance
	}
	return store.PlatformMeterClass(sku)
}

// vmInformer builds the informer over the bp-virtual-machine composite
// resources, or nil when the collector has no dynamic client. Run starts it.
// synced reports the initial list handed to the handler, not only stored: the
// first emission stamps the source as collected, so a machine the handler has
// not seen by then would lose the hours before that stamp.
func (c *PlatformCollector) vmInformer() (factory dynamicinformer.DynamicSharedInformerFactory, inf cache.SharedIndexInformer, synced cache.InformerSynced) {
	if c.Dyn == nil {
		slog.Warn("openova adapter: no dynamic client; virtual machine Applications are not metered")
		return nil, nil, nil
	}
	factory = dynamicinformer.NewFilteredDynamicSharedInformerFactory(c.Dyn, c.reconcile(), metav1.NamespaceAll, func(o *metav1.ListOptions) {
		o.LabelSelector = vmSelector()
	})
	inf = factory.ForResource(vmGVR).Informer()
	reg, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { c.vmEvent(obj) },
		UpdateFunc: func(_, obj any) { c.vmEvent(obj) },
		DeleteFunc: c.vmDeleteEvent,
	})
	if err != nil {
		slog.Warn("openova adapter: virtual machine handler not added; virtual machine Applications are not metered", "error", err)
		return nil, nil, nil
	}
	return factory, inf, reg.HasSynced
}

// vmSelector is the label selector of the VirtualMachine informer: the label
// the bp-virtual-machine chart stamps on every object it renders.
func vmSelector() string {
	return vmBlueprintLabel + "=" + vmBlueprint
}

// vmDeleteEvent closes a virtual machine's billing window on an informer
// delete. The apiserver also sends a delete when an object stops matching the
// label selector, so a machine that loses its bp-virtual-machine label is
// closed too. A tombstone (the watch missed the delete) is unwrapped.
func (c *PlatformCollector) vmDeleteEvent(obj any) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		c.vmMu.Lock()
		defer c.vmMu.Unlock()
		c.ObserveVMDeleted(u)
	}
}

// vmSyncBound is the bound on the first wait for the VirtualMachine cache.
func (c *PlatformCollector) vmSyncBound() time.Duration {
	if c.syncWait > 0 {
		return c.syncWait
	}
	return vmSyncWait
}

// waitVMSync waits, at most vmSyncBound, for the VirtualMachine handler to
// have seen the initial list.
func (c *PlatformCollector) waitVMSync(ctx context.Context, synced cache.InformerSynced) {
	if synced == nil {
		return
	}
	bound := c.vmSyncBound()
	wctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if !cache.WaitForCacheSync(wctx.Done(), synced) && ctx.Err() == nil {
		slog.Warn("openova adapter: virtual machine cache not synced; metering pods and PVCs, virtual machines follow when it syncs", "waited", bound)
	}
}

// vmEvent applies an informer add or update. The informer hands its events to
// the handler one at a time and in order; c.vmMu, held for the whole event,
// keeps the namespace replay out while it runs.
func (c *PlatformCollector) vmEvent(obj any) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	c.vmMu.Lock()
	defer c.vmMu.Unlock()
	c.countUnreadableVM(c.observeVM(u, false))
}

// countUnreadableVM logs and counts a machine whose size or power state could
// not be read.
func (c *PlatformCollector) countUnreadableVM(err error) {
	if err != nil {
		slog.Warn("openova adapter: virtual machine not readable; a tracked machine keeps its last size, an untracked one is not billed", "error", err)
		c.metricsReg().Inc(vmUnreadableMetric, "Informer events of VirtualMachine composite resources whose size or power state could not be read (events, not machines)", nil, 1)
	}
}

// rescanVMs is replayVMs under c.vmMu.
func (c *PlatformCollector) rescanVMs(vmInf cache.SharedIndexInformer, namespace string) {
	c.vmMu.Lock()
	defer c.vmMu.Unlock()
	c.replayVMs(vmInf, namespace)
}

// replayVMs replays a namespace's virtual machines once its Organization is
// learned or changes: a machine whose event arrived before the namespace was
// known was skipped, a machine an owner change closed for the old owner opens
// for the new one (observeNamespace), and no event of its own may come for an
// hour.
//
// The replay only ADDS a machine that is not tracked. The store's copy need
// not be the version the handler applied last, so a tracked machine — open,
// stopped or closed — is never touched: its record changes only through the
// handler's own events, in their order, and through the owner change, which
// archives the record it closes. The caller holds c.vmMu, the lock the
// handler holds for each event, for the replay's whole length, the store list
// included. The informer updates its store before it hands the event to the
// handler, so a machine the list holds was not deleted by any event applied
// so far, and no delete can be applied between the list and the add: a
// deleted machine is never added back.
func (c *PlatformCollector) replayVMs(vmInf cache.SharedIndexInformer, namespace string) {
	if vmInf == nil {
		return
	}
	for _, obj := range vmInf.GetStore().List() {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetNamespace() == namespace {
			c.countUnreadableVM(c.observeVM(u, true))
		}
	}
}
