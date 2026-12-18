package v1alpha1

// modulePath is the Go module path of the migration product.
const modulePath = "github.com/openova-io/openova/products/vm-migration"

// The packages that act on an enumerated value of the API. Most of them are
// written by later work of the product; the table names them in advance so
// that no value is accepted by the API without a place that handles it.
const (
	readerProviderController  = modulePath + "/internal/controller/provider"
	readerMapsController      = modulePath + "/internal/controller/maps"
	readerMigrationController = modulePath + "/internal/controller/migration"
	readerVDDK                = modulePath + "/internal/reader/vddk"
	readerLanding             = modulePath + "/internal/landing"
	readerHooks               = modulePath + "/internal/hooks"
	readerValidate            = modulePath + "/internal/validate"
	readerConvert             = modulePath + "/internal/convert"
)

// Readers maps every enumerated value of the API to the Go package that
// handles it. A key is "<kind>.<field path>=<value>", the field path being
// the JSON path from the object root with list levels left out. A value is
// added to an enum only in the change that adds its entry here, and an entry
// is removed with its value; the test in enum_reader_test.go holds both.
var Readers = map[string]string{
	// SourceProvider
	"SourceProvider.spec.type=vsphere":  readerProviderController,
	"SourceProvider.spec.type=image":    readerProviderController,
	"SourceProvider.spec.readPath=vddk": readerVDDK,

	// NetworkMap
	"NetworkMap.spec.map.destination.type=subnet":    readerMapsController,
	"NetworkMap.spec.map.destination.type=extension": readerMapsController,

	// MigrationPlan
	"MigrationPlan.spec.target.route=cloud-server":           readerLanding,
	"MigrationPlan.spec.type=cold":                           readerMigrationController,
	"MigrationPlan.spec.type=warm":                           readerMigrationController,
	"MigrationPlan.spec.hooks.phase=PreCutover":              readerHooks,
	"MigrationPlan.spec.hooks.phase=PostCutover":             readerHooks,
	"MigrationPlan.spec.hooks.scope=PerVM":                   readerHooks,
	"MigrationPlan.spec.hooks.scope=PerMigration":            readerHooks,
	"MigrationPlan.spec.hooks.onFailure=Abort":               readerHooks,
	"MigrationPlan.spec.hooks.onFailure=Continue":            readerHooks,
	"MigrationPlan.status.vms.firmware=bios":                 readerConvert,
	"MigrationPlan.status.vms.firmware=efi":                  readerConvert,
	"MigrationPlan.status.vms.guestFamily=linux":             readerConvert,
	"MigrationPlan.status.vms.guestFamily=windows":           readerConvert,
	"MigrationPlan.status.vms.guestFamily=other":             readerValidate,
	"MigrationPlan.status.vms.concerns.category=Critical":    readerValidate,
	"MigrationPlan.status.vms.concerns.category=Warning":     readerValidate,
	"MigrationPlan.status.vms.concerns.category=Information": readerValidate,

	"MigrationPlan.status.vms.concerns.code=NotFound":               readerValidate,
	"MigrationPlan.status.vms.concerns.code=NameMismatch":           readerValidate,
	"MigrationPlan.status.vms.concerns.code=HardwareVersionTooOld":  readerValidate,
	"MigrationPlan.status.vms.concerns.code=PhysicalRawDevice":      readerValidate,
	"MigrationPlan.status.vms.concerns.code=SharedDisk":             readerValidate,
	"MigrationPlan.status.vms.concerns.code=IndependentDisk":        readerValidate,
	"MigrationPlan.status.vms.concerns.code=TooManyDisks":           readerValidate,
	"MigrationPlan.status.vms.concerns.code=UnmappedNetwork":        readerValidate,
	"MigrationPlan.status.vms.concerns.code=UnmappedDatastore":      readerValidate,
	"MigrationPlan.status.vms.concerns.code=AddressOutsideSubnet":   readerValidate,
	"MigrationPlan.status.vms.concerns.code=AddressUnknown":         readerValidate,
	"MigrationPlan.status.vms.concerns.code=FirmwareUnsupported":    readerValidate,
	"MigrationPlan.status.vms.concerns.code=GuestUnsupported":       readerValidate,
	"MigrationPlan.status.vms.concerns.code=RegionNotSupported":     readerValidate,
	"MigrationPlan.status.vms.concerns.code=SnapshotsPresent":       readerValidate,
	"MigrationPlan.status.vms.concerns.code=ChangeTrackingOff":      readerValidate,
	"MigrationPlan.status.vms.concerns.code=ToolsNotRunning":        readerValidate,
	"MigrationPlan.status.vms.concerns.code=HardwareAddressChanges": readerValidate,
	"MigrationPlan.status.vms.concerns.code=EncryptedDiskSuspected": readerValidate,
	"MigrationPlan.status.vms.concerns.code=ClusterMemberSuspected": readerValidate,
	"MigrationPlan.status.vms.concerns.code=DatabaseSuspected":      readerValidate,
	"MigrationPlan.status.vms.concerns.code=MultipleAddresses":      readerValidate,
	"MigrationPlan.status.vms.concerns.code=MultipleNics":           readerValidate,
	"MigrationPlan.status.vms.concerns.code=RouteNotOffered":        readerValidate,
	"MigrationPlan.status.vms.concerns.code=HookImageNotLocal":      readerValidate,

	// Migration
	"Migration.status.phase=Pending":               readerMigrationController,
	"Migration.status.phase=Running":               readerMigrationController,
	"Migration.status.phase=AwaitingCutover":       readerMigrationController,
	"Migration.status.phase=CuttingOver":           readerMigrationController,
	"Migration.status.phase=Landed":                readerMigrationController,
	"Migration.status.phase=Accepted":              readerMigrationController,
	"Migration.status.phase=RollingBack":           readerMigrationController,
	"Migration.status.phase=RolledBack":            readerMigrationController,
	"Migration.status.phase=Failed":                readerMigrationController,
	"Migration.status.phase=Canceled":              readerMigrationController,
	"Migration.status.vms.phase=Pending":           readerMigrationController,
	"Migration.status.vms.phase=InitialCopy":       readerMigrationController,
	"Migration.status.vms.phase=Syncing":           readerMigrationController,
	"Migration.status.vms.phase=AwaitingCutover":   readerMigrationController,
	"Migration.status.vms.phase=Fencing":           readerMigrationController,
	"Migration.status.vms.phase=FinalSync":         readerMigrationController,
	"Migration.status.vms.phase=Converting":        readerMigrationController,
	"Migration.status.vms.phase=Landing":           readerMigrationController,
	"Migration.status.vms.phase=Validating":        readerMigrationController,
	"Migration.status.vms.phase=Landed":            readerMigrationController,
	"Migration.status.vms.phase=Accepted":          readerMigrationController,
	"Migration.status.vms.phase=RollingBack":       readerMigrationController,
	"Migration.status.vms.phase=RolledBack":        readerMigrationController,
	"Migration.status.vms.phase=Failed":            readerMigrationController,
	"Migration.status.vms.phase=Canceled":          readerMigrationController,
	"Migration.status.vms.fence.state=None":        readerMigrationController,
	"Migration.status.vms.fence.state=Fenced":      readerMigrationController,
	"Migration.status.vms.fence.state=Released":    readerMigrationController,
	"Migration.status.vms.hooks.result=Passed":     readerHooks,
	"Migration.status.vms.hooks.result=Failed":     readerHooks,
	"Migration.status.vms.hooks.result=TimedOut":   readerHooks,
	"Migration.status.vms.hooks.phase=PreCutover":  readerHooks,
	"Migration.status.vms.hooks.phase=PostCutover": readerHooks,

	"Migration.status.vms.error.phase=Pending":         readerMigrationController,
	"Migration.status.vms.error.phase=InitialCopy":     readerMigrationController,
	"Migration.status.vms.error.phase=Syncing":         readerMigrationController,
	"Migration.status.vms.error.phase=AwaitingCutover": readerMigrationController,
	"Migration.status.vms.error.phase=Fencing":         readerMigrationController,
	"Migration.status.vms.error.phase=FinalSync":       readerMigrationController,
	"Migration.status.vms.error.phase=Converting":      readerMigrationController,
	"Migration.status.vms.error.phase=Landing":         readerMigrationController,
	"Migration.status.vms.error.phase=Validating":      readerMigrationController,
	"Migration.status.vms.error.phase=Landed":          readerMigrationController,
	"Migration.status.vms.error.phase=Accepted":        readerMigrationController,
	"Migration.status.vms.error.phase=RollingBack":     readerMigrationController,
	"Migration.status.vms.error.phase=RolledBack":      readerMigrationController,
	"Migration.status.vms.error.phase=Failed":          readerMigrationController,
	"Migration.status.vms.error.phase=Canceled":        readerMigrationController,

	"Migration.status.vms.error.reason=MachineBusy":         readerMigrationController,
	"Migration.status.vms.error.reason=PortFailed":          readerLanding,
	"Migration.status.vms.error.reason=DuplicateAddress":    readerLanding,
	"Migration.status.vms.error.reason=LandingFailed":       readerLanding,
	"Migration.status.vms.error.reason=AddressNotPreserved": readerLanding,

	"Migration.status.vms.rollback.phase=StoppingTarget":              readerMigrationController,
	"Migration.status.vms.rollback.phase=UnfencingSource":             readerMigrationController,
	"Migration.status.vms.rollback.phase=Probing":                     readerMigrationController,
	"Migration.status.vms.rollback.phase=DestroyDecided":              readerMigrationController,
	"Migration.status.vms.rollback.phase=Destroying":                  readerMigrationController,
	"Migration.status.vms.rollback.phase=RolledBack":                  readerMigrationController,
	"Migration.status.vms.rollback.phase=Undoing-RefencingSource":     readerMigrationController,
	"Migration.status.vms.rollback.phase=Undoing-StartingTarget":      readerMigrationController,
	"Migration.status.vms.rollback.phase=RollbackFailed":              readerMigrationController,
	"Migration.status.vms.rollback.phase=NeedsAPerson":                readerMigrationController,
	"Migration.status.vms.rollback.phase=CheckingSourceOff":           readerMigrationController,
	"Migration.status.vms.rollback.job.phase=StoppingTarget":          readerMigrationController,
	"Migration.status.vms.rollback.job.phase=UnfencingSource":         readerMigrationController,
	"Migration.status.vms.rollback.job.phase=Probing":                 readerMigrationController,
	"Migration.status.vms.rollback.job.phase=DestroyDecided":          readerMigrationController,
	"Migration.status.vms.rollback.job.phase=Destroying":              readerMigrationController,
	"Migration.status.vms.rollback.job.phase=RolledBack":              readerMigrationController,
	"Migration.status.vms.rollback.job.phase=Undoing-RefencingSource": readerMigrationController,
	"Migration.status.vms.rollback.job.phase=Undoing-StartingTarget":  readerMigrationController,
	"Migration.status.vms.rollback.job.phase=RollbackFailed":          readerMigrationController,
	"Migration.status.vms.rollback.job.phase=NeedsAPerson":            readerMigrationController,
	"Migration.status.vms.rollback.job.phase=CheckingSourceOff":       readerMigrationController,
	"Migration.status.vms.rollback.job.outcome=Succeeded":             readerMigrationController,
	"Migration.status.vms.rollback.job.outcome=Failed":                readerMigrationController,
	"Migration.status.vms.rollback.job.outcome=Lost":                  readerMigrationController,
	"Migration.status.vms.rollback.decision.choice=source-is-off":     readerMigrationController,
	"Migration.status.vms.rollback.decision.choice=source-is-on":      readerMigrationController,
	"Migration.status.vms.rollback.refused.choice=source-is-off":      readerMigrationController,
	"Migration.status.vms.rollback.refused.choice=source-is-on":       readerMigrationController,
}
