# A snapshot of a virtual machine on the local pack. The pack's container
# engine provider has no resource that captures a running machine, so this
# module makes no image: it records the time of the request and reports no
# snapshot identifier. The pack's cloud profile says so (spec.machines.snapshot
# false), and the patch controller refuses a run whose policy requires a
# snapshot when a ready snapshot reports no identifier.

# The time the snapshot is recorded, fixed at the first apply: the later
# plans keep it (ignore_changes), and a new snapshot is a new resource.
resource "terraform_data" "taken" {
  input = plantimestamp()

  lifecycle {
    ignore_changes = [input]
  }
}
