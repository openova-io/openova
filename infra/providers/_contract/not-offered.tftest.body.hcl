# Contract version 1, roles not offered: the shared body of the file
# tests/not-offered.tftest.hcl of every module whose pack.yaml lists
# control-plane in spec.rolesNotOffered. A module's file holds its own
# mock_provider and override blocks, then the marker line
# "# --- contract body ---", then this text byte for byte. A module whose
# pack lists no role has no such file. Paths are relative to the module.
# The run asks for the role: it plans the two-region fixture as it is, with a
# control-plane size in each region, and expects the plan to fail on the
# validation of var.regions. The run contract_two_regions of
# contract.tftest.body.hcl plans the same fixture with control_plane_size
# empty, so the role is the only difference: a pack cannot list the role as
# not offered and still plan it.

variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).default_storage_class
  regions               = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  variables             = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).variables
}

run "contract_control_plane_not_offered" {
  command = plan

  expect_failures = [var.regions]
}
