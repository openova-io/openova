# Unit module virtualmachinesnapshot of the local provider pack (contract C6,
# section Unit module contract, docs/contracts/c6-crossplane-conventions.md).
# The Workspace that runs it gives the state: no back end. It uses no provider:
# the pack's container engine provider has no way to capture a running
# machine, so the module records the request and captures nothing (main.tf).

terraform {
  required_version = ">= 1.8.0"
}
