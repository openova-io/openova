# Step 03 (Phase A5) of the cutover copies the OpenTofu provider packages into
# the primary region's Harbor only. The chart test
# platform/self-sovereign-cutover/chart/tests/follower-region-gets-the-provider-packages.sh
# asks every pack that renders the shared control-plane template for the two
# runs below, by name.
#
# The second cloud's pack proves them on the flux-bootstrap document it writes
# at plan time. This pack's control plane boots in the image form: at plan time
# there is no flux-bootstrap document, only the values file
# /var/lib/node-firstboot/values.json, and the program on the node renders the
# document from it (core/cmd/sovereign-ops/internal/firstboot/render.go). So
# these runs prove what the follower's control plane RECEIVES, and the
# program's template test proves what it renders from that
# (core/cmd/sovereign-ops/internal/firstboot/template_test.go, the follower
# layout testdata/aws-2-secondary and its variant with enable_shared_pg
# flipped). The program derives:
#   - the root: multi-region-follower-secondary when render_region_kustomization
#     is true, replica_region_canonical_label is not empty and
#     region_canonical_label differs from primary_region_canonical_label;
#   - SOVEREIGN_REGION_ROLE from sovereign_region_role;
#   - SOVEREIGN_REGISTRY_PER_REGION, SOVEREIGN_HARBOR_PG_HOST,
#     SOVEREIGN_HARBOR_PG_OWN_CLUSTER, SOVEREIGN_HARBOR_PG_SECRET and
#     SOVEREIGN_REGISTRY_STORAGE_PATH from sovereign_region_role,
#     enable_shared_pg and replica_region_canonical_label (paired: the first
#     region's Harbor on the shared engine, the second region's Harbor with a
#     database, a Secret and a storage path of its own, ADR-0048; not shared:
#     harbor-pg-rw, a database of its own, in both);
#   - OBJECT_STORAGE_ENDPOINT, OBJECT_STORAGE_REGION and OBJECT_STORAGE_BUCKET
#     from object_storage_endpoint, object_storage_region and
#     object_storage_bucket_name.

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = {
      names = ["cloud-region-1a", "cloud-region-1b", "cloud-region-1c"]
    }
  }
  mock_data "aws_ami" {
    defaults = {
      id = "ami-0123456789abcdef0"
    }
  }
  mock_resource "aws_eip" {
    defaults = {
      id        = "eipalloc-0123456789abcdef0"
      public_ip = "203.0.113.10"
    }
  }
  mock_resource "aws_vpc" {
    defaults = {
      id = "vpc-0123456789abcdef0"
    }
  }
  mock_resource "aws_subnet" {
    defaults = {
      id = "subnet-0123456789abcdef0"
    }
  }
  mock_resource "aws_security_group" {
    defaults = {
      id = "sg-0123456789abcdef0"
    }
  }
  mock_resource "aws_vpc_endpoint" {
    defaults = {
      id = "vpce-0123456789abcdef0"
    }
  }
  mock_resource "aws_s3_bucket" {
    defaults = {
      arn = "arn:aws:s3:::contract-test-bucket"
    }
  }
  mock_resource "aws_lb" {
    defaults = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/contract-test/0123456789abcdef"
    }
  }
  mock_resource "aws_lb_target_group" {
    defaults = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:000000000000:targetgroup/contract-test/0123456789abcdef"
    }
  }
  mock_resource "aws_iam_access_key" {
    defaults = {
      id     = "awsTESTaccesskey0001"
      secret = "contract-test-secret-access-key-0123456789"
    }
  }
}

override_resource {
  target = random_password.k3s_server_token
  values = {
    result = "test-k3s-server-token"
  }
}

override_resource {
  target = random_password.k3s_agent_token
  values = {
    result = "test-k3s-agent-token"
  }
}

override_resource {
  target = random_password.keycloak_client_secret_salt
  values = {
    result = "SEC060saltSEC060saltSEC060saltSEC060saltSEC060sa"
  }
}

# A fixed seal key makes the control plane's render known at plan.
override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "cGlubmVkLXRlc3Qtc2VhbC1rZXktMDEyMzQ1Njc4OWFiY2Q="
    hex    = "00"
  }
}

# What AWS answers for the pinned node content: one image of this account.
override_data {
  target = data.aws_caller_identity.node_image
  values = { account_id = "000000000000" }
}

override_data {
  target = data.aws_ami_ids.node
  values = { ids = ["ami-0fedcba9876543210"] }
}

override_data {
  target = data.aws_ami.node
  values = {
    id                    = "ami-0fedcba9876543210"
    owner_id              = "000000000000"
    public                = false
    block_device_mappings = [{ device_name = "/dev/sda1", ebs = { encrypted = "true" }, no_device = "", virtual_name = "" }]
  }
}

# The two-region fixture (region-a primary, region-b secondary, both with a
# control plane) and a pinned node content: both control planes boot in the
# image form.
variables {
  deployment_id         = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).deployment_id
  sovereign_fqdn        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).sovereign_fqdn
  org_name              = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_name
  org_email             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).org_email
  ssh_public_key        = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).ssh_public_key
  gitops_repo_url       = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).gitops_repo_url
  catalyst_api_url      = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).catalyst_api_url
  default_storage_class = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).default_storage_class
  regions               = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).regions
  variables             = jsondecode(file("../_contract/fixtures/two-region.tfvars.json")).variables
  node_content_digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  node_content_version  = "v9.99.0-k3s1-1"
}

# With the defaults both regions' Harbor use the one ClusterMesh write alias of
# shared-pg and keep no database of their own, both use the one bucket,
# endpoint and region, and the follower boots as a secondary region whose root
# deletes infrastructure-providers, the layer of the package list and of its
# consumers.
run "follower_harbor_shares_the_primarys_registry_store" {
  command = plan

  assert {
    condition     = length(local.control_plane_render) == 2 && alltrue([for c, r in local.control_plane_render : !strcontains(r, "/var/lib/catalyst/flux-bootstrap.yaml") && length([for f in yamldecode(r).write_files : f if f.path == "/var/lib/node-firstboot/values.json"]) == 1])
    error_message = "Both control planes must boot in the image form: no flux-bootstrap document at plan time, one values file."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.control_plane_render["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "primary"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label == "aws-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label == "aws-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "aws-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-a"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "The primary region must receive the role primary and the labels from which the program renders the root multi-region-primary."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "secondary"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label == "aws-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label == "aws-region-a-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "aws-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "The follower region must receive the role secondary and the labels from which the program renders the root multi-region-follower-secondary, which deletes infrastructure-providers: with any other role it runs the Workspaces and needs the provider packages that step 03 copies in the primary only."
  }
  # The workers of a region carry the label openova.io/region with the value the
  # region's control plane registers with: a pod bound to the region by that
  # label (a database cluster's instances) finds every node of the region.
  assert {
    condition = toset(keys(aws_s3_object.worker_label)) == toset(["region-a", "region-b"]) && alltrue([for code, o in aws_s3_object.worker_label :
      yamldecode(o.content) == { "node-label+" = ["openova.io/region=aws-${code}-rtz-prod"] }
      && yamldecode(o.content)["node-label+"][0] == "openova.io/region=${jsondecode(one([for f in yamldecode(local.control_plane_render[code]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label}"
      && o.server_side_encryption == "AES256"
    ])
    error_message = "The region label file of a region does not hold exactly the label its control plane carries."
  }
  # A worker joins as an external-cloud node with its provider ID, so it is
  # tainted until the cloud controller took it over; the control plane is not.
  assert {
    condition = length(local.workers) > 0 && alltrue([for name, m in local.workers :
      startswith(local.worker_user_data[name], "## template: jinja\n#cloud-config\n")
      && contains(yamldecode(one([for f in yamldecode(local.worker_user_data[name]).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"], "cloud-provider=external")
      && contains(yamldecode(one([for f in yamldecode(local.worker_user_data[name]).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["kubelet-arg"], "provider-id=aws:///${local.zone_b[m.region]}/{{ds.meta_data.instance_id+''}}")
      && contains(yamldecode(one([for f in yamldecode(local.worker_user_data[name]).write_files : f.content if f.path == "/etc/rancher/k3s/config.yaml"]))["node-label"], "topology.kubernetes.io/region=${local.cloud_region}")
    ])
    error_message = "A worker joins without the external cloud provider, its provider ID or the cloud's region label."
  }
  assert {
    condition = alltrue([for c, doc in local.control_plane_render :
      strcontains(doc, "aws:///${local.zone_a[c]}/") && !strcontains(doc, "cloud-provider=external")
    ])
    error_message = "A control plane gets no provider ID, or joins tainted: then nothing could start the cloud controller."
  }

  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).enable_shared_pg == "true"
      && jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label != ""
    ])
    error_message = "With the defaults, both regions must receive enable_shared_pg true and a replica label, from which the program gives the first region's Harbor the shared engine and the second region's Harbor a database, a Secret and a storage path of its own (ADR-0048)."
  }
  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_endpoint == "https://s3.cloud-region-1.amazonaws.com"
      && jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_region == "cloud-region-1"
      && jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).object_storage_bucket_name == aws_s3_bucket.obj.bucket
    ])
    error_message = "Both regions of one cloud must receive the same object-storage endpoint, region and bucket; the second region's registry keeps its blobs apart by its storage path (ADR-0048)."
  }
}

# enable_shared_pg = "false" is a supported input (catalyst-api lets an explicit
# enableSharedPostgres false win). Then each region's Harbor has a database of
# its own and the follower's Harbor holds nothing step 03 copied. The follower
# needs none of it: it still boots as a secondary region, and its root deletes
# infrastructure-providers.
run "follower_harbor_own_database_when_shared_pg_is_off" {
  command = plan

  variables {
    enable_shared_pg = "false"
  }

  assert {
    condition = alltrue([for c in ["region-a", "region-b"] :
      jsondecode(one([for f in yamldecode(local.control_plane_render[c]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).enable_shared_pg == "false"
    ])
    error_message = "With enable_shared_pg false each region must receive enable_shared_pg false, from which the program gives Harbor a database of its own (harbor-pg-rw); if that changed, update this run and the chart test follower-region-gets-the-provider-packages.sh."
  }
  assert {
    condition = (
      jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).sovereign_region_role == "secondary"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).region_canonical_label != jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).primary_region_canonical_label
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).replica_region_canonical_label == "aws-region-b-rtz-prod"
      && jsondecode(one([for f in yamldecode(local.control_plane_render["region-b"]).write_files : f.content if f.path == "/var/lib/node-firstboot/values.json"])).render_region_kustomization == true
    )
    error_message = "With enable_shared_pg false the follower's Harbor holds nothing step 03 copied, so the follower must still receive the role secondary and the labels from which the program renders the root multi-region-follower-secondary, which deletes infrastructure-providers."
  }
}
