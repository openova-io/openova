# NET-323 — the managed cluster of var.managed_cluster (managed_cluster.tf,
# ADR-0037 MC1, MC5, MC7, MC8), against mocked providers (no cloud call).
#
# Every expected value below is a literal: the addresses and identifiers come
# from the overrides of this file, and the ranges were computed apart from the
# module, from the region rule of main.tf and the scan rule of
# managed_cluster.tf (sha256 of the deployment id; first byte 0x9f for
# 0123456789abcdef, 0x2c for feed000000000021, 0xcd for feed00000000011d).

mock_provider "huaweicloud" {
  mock_resource "huaweicloud_vpc" {
    defaults = {
      id = "vpc-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_subnet" {
    defaults = {
      id             = "subnet-mock-1"
      ipv4_subnet_id = "ipv4-subnet-mock-1"
    }
  }
  mock_resource "huaweicloud_vpc_eip" {
    defaults = {
      id      = "eip-mock-1"
      address = "203.0.113.10"
    }
  }
  mock_resource "huaweicloud_networking_secgroup" {
    defaults = {
      id = "sg-mock-1"
    }
  }
  mock_resource "huaweicloud_networking_secgroup_rule" {
    defaults = {
      id = "sgr-mock-1"
    }
  }
  mock_resource "huaweicloud_compute_instance" {
    defaults = {
      id           = "ecs-mock-1"
      access_ip_v4 = "10.20.1.10"
    }
  }
  mock_resource "huaweicloud_kps_keypair" {
    defaults = {
      id = "kp-mock-1"
    }
  }
  mock_resource "huaweicloud_obs_bucket" {
    defaults = {
      id = "catalyst-test-bucket"
    }
  }
  mock_resource "huaweicloud_elb_pool" {
    defaults = {
      id = "pool-mock-1"
    }
  }
  mock_resource "huaweicloud_cce_node_pool" {
    defaults = {
      id = "np-mock-1"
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

override_resource {
  target = module.seal.random_bytes.seal
  values = {
    base64 = "dGVzdC1zZWFsLWtleS0wMTIzNDU2Nzg5YWJjZGVmZ2g="
  }
}

# The Sovereign's own public addresses (control-plane and NAT EIPs of every
# region) and the managed cluster's two EIPs, each with its own address.
override_resource {
  target = huaweicloud_vpc_eip.cp
  values = {
    id      = "eip-cp"
    address = "203.0.113.11"
  }
}

override_resource {
  target = huaweicloud_vpc_eip.nat
  values = {
    id      = "eip-nat"
    address = "203.0.113.12"
  }
}

override_resource {
  target = huaweicloud_vpc_eip.managed_api
  values = {
    id      = "eip-managed-api"
    address = "203.0.113.20"
  }
}

override_resource {
  target = huaweicloud_vpc_eip.managed_nat
  values = {
    id      = "eip-managed-nat"
    address = "203.0.113.21"
  }
}

override_resource {
  target = huaweicloud_vpc.managed
  values = {
    id = "vpc-managed"
  }
}

override_resource {
  target = huaweicloud_vpc_subnet.managed
  values = {
    id             = "subnet-managed"
    ipv4_subnet_id = "ipv4-subnet-managed"
  }
}

override_resource {
  target = huaweicloud_networking_secgroup.managed_node
  values = {
    id = "sg-managed-node"
  }
}

override_resource {
  target = huaweicloud_elb_ipgroup.managed_api
  values = {
    id = "ipg-managed-api"
  }
}

override_resource {
  target = huaweicloud_elb_pool.managed_api
  values = {
    id = "pool-managed-api"
  }
}

# What the service reports for the cluster's endpoints.
override_resource {
  target = huaweicloud_cce_cluster.managed
  values = {
    id = "cce-managed"
    certificate_clusters = [
      { name = "internalCluster", server = "https://10.211.1.5:5443", certificate_authority_data = "Q0EtREFUQQ==" },
    ]
  }
}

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
  admin_cidrs           = ["198.51.100.0/28"]
  provisioner_cidrs     = ["192.0.2.10/32"]

  managed_cluster = {
    code        = "region-c"
    class       = "cce-standard-vpc"
    dns_servers = ["198.51.100.53", "198.51.100.54"]
    node_pools = {
      edge = {
        flavor     = "size-edge"
        node_count = 2
        labels     = { pool = "edge" }
        taints     = [{ key = "dedicated", value = "edge", effect = "NoSchedule" }]
      }
      work = {
        flavor     = "size-work"
        node_count = 3
      }
    }
  }
}

# The classes the module builds are the class files of the pack.
run "managed_classes_are_the_class_files" {
  command = plan

  variables {
    managed_cluster = null
  }

  assert {
    condition     = keys(local.managed_classes) == ["cce-standard-vpc"]
    error_message = "the pack builds the one class cce-standard-vpc"
  }
  assert {
    condition     = toset([for f in fileset(path.module, "cluster-classes/*.yaml") : trimsuffix(basename(f), ".yaml")]) == toset(keys(local.managed_classes))
    error_message = "local.managed_classes must hold one entry per file of cluster-classes/, named as the file"
  }
  assert {
    condition = alltrue([
      for f in fileset(path.module, "cluster-classes/*.yaml") :
      yamldecode(file("${path.module}/${f}")).name == trimsuffix(basename(f), ".yaml")
      && yamldecode(file("${path.module}/${f}")).provider == "huawei"
      && yamldecode(file("${path.module}/${f}")).mayHostControlPlane == false
      && yamldecode(file("${path.module}/${f}")).distribution == local.managed_classes[trimsuffix(basename(f), ".yaml")].distribution
    ])
    error_message = "every class file names itself, provider huawei, mayHostControlPlane false and the distribution of its local.managed_classes entry"
  }
}

# Without the field nothing of the managed cluster exists.
run "managed_cluster_absent" {
  command = plan

  variables {
    managed_cluster = null
  }

  assert {
    condition     = length(huaweicloud_cce_cluster.managed) == 0 && length(huaweicloud_cce_node_pool.managed) == 0
    error_message = "no managed cluster and no node pool without var.managed_cluster"
  }
  assert {
    condition     = length(huaweicloud_vpc.managed) == 0 && length(huaweicloud_vpc_subnet.managed) == 0 && length(huaweicloud_nat_gateway.managed) == 0
    error_message = "no managed network without var.managed_cluster"
  }
  assert {
    condition     = length(huaweicloud_networking_secgroup.managed_node) == 0 && length(huaweicloud_networking_secgroup_rule.managed_node_ingress) == 0
    error_message = "no managed node security group without var.managed_cluster"
  }
  assert {
    condition     = length(huaweicloud_elb_loadbalancer.managed_api) == 0 && length(huaweicloud_vpc_eip.managed_api) == 0 && length(huaweicloud_vpc_eip.managed_nat) == 0
    error_message = "no managed API endpoint and no managed EIP without var.managed_cluster"
  }
  assert {
    condition     = output.managed_cluster == null
    error_message = "output managed_cluster is null without var.managed_cluster"
  }
}

run "managed_cluster_two_pools" {
  command = plan

  # MC1: the VPC network model, from the class.
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].container_network_type == "vpc-router"
    error_message = "the class cce-standard-vpc builds the VPC network model"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].cluster_type == "VirtualMachine" && huaweicloud_cce_cluster.managed[0].flavor_id == "cce.s1.small"
    error_message = "a standard cluster of the default flavor cce.s1.small"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].name == "catalyst-sov-example-test-01234567-region-c"
    error_message = "the cluster is named <name_prefix>-<code>"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].kube_proxy_mode == "iptables" && huaweicloud_cce_cluster.managed[0].authentication_mode == "rbac" && huaweicloud_cce_cluster.managed[0].delete_all == "true"
    error_message = "kube-proxy iptables, RBAC, and a destroy that removes what the service made"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].extend_params[0].cluster_az == "me-east-215a"
    error_message = "the masters are in the zone of var.huawei_az when the field names none"
  }

  # MC5: a region of its own; ranges free of every reference region.
  assert {
    condition     = huaweicloud_vpc.managed[0].cidr == "10.211.0.0/16" && huaweicloud_vpc_subnet.managed[0].cidr == "10.211.1.0/24"
    error_message = "node VPC 10.211.0.0/16 and node subnet 10.211.1.0/24 (regions at 10.191 and 10.201)"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].container_network_cidr == "10.212.0.0/16" && huaweicloud_cce_cluster.managed[0].service_network_cidr == "10.213.0.0/16"
    error_message = "pod range 10.212.0.0/16 and service range 10.213.0.0/16"
  }
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].vpc_id == "vpc-managed" && huaweicloud_cce_cluster.managed[0].subnet_id == "subnet-managed"
    error_message = "the cluster is in its own VPC and subnet"
  }
  assert {
    condition     = length(huaweicloud_vpc_peering_connection.mesh) == 1 && alltrue([for p in values(huaweicloud_vpc_peering_connection.mesh) : p.vpc_id != "vpc-managed" && p.peer_vpc_id != "vpc-managed"])
    error_message = "the managed VPC is in no peering: the one peering joins the two reference regions"
  }

  # MC7: the node security group is the pack's own; no rule from any source.
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].security_group_id == "sg-managed-node"
    error_message = "the cluster's default node security group is the pack's group, so the service creates none"
  }
  assert {
    condition     = length(huaweicloud_networking_secgroup_rule.managed_node_ingress) == 6
    error_message = "six ingress rules: tcp, udp and icmp from the node subnet and from the pod range"
  }
  assert {
    condition     = toset([for r in values(huaweicloud_networking_secgroup_rule.managed_node_ingress) : r.remote_ip_prefix]) == toset(["10.211.1.0/24", "10.212.0.0/16"])
    error_message = "the node security group admits the node subnet and the pod range, and no other source"
  }
  assert {
    condition     = alltrue([for r in values(huaweicloud_networking_secgroup_rule.managed_node_ingress) : r.direction == "ingress" && r.security_group_id == "sg-managed-node"])
    error_message = "every rule is an ingress rule of the node security group"
  }

  # MC8: containerd pools, labels and taints on the pool, the count as the
  # only scaling lever, the pack's node group.
  assert {
    condition     = toset(keys(huaweicloud_cce_node_pool.managed)) == toset(["edge", "work"])
    error_message = "one node pool per entry of node_pools"
  }
  assert {
    condition     = alltrue([for p in values(huaweicloud_cce_node_pool.managed) : p.runtime == "containerd" && p.type == "vm" && p.scall_enable == false && p.cluster_id == "cce-managed"])
    error_message = "every pool is a containerd VM pool of the cluster, without autoscaling"
  }
  assert {
    condition     = huaweicloud_cce_node_pool.managed["edge"].initial_node_count == 2 && huaweicloud_cce_node_pool.managed["work"].initial_node_count == 3
    error_message = "the node count of each pool is the request's node_count"
  }
  assert {
    condition     = huaweicloud_cce_node_pool.managed["edge"].flavor_id == "size-edge" && huaweicloud_cce_node_pool.managed["work"].flavor_id == "size-work" && huaweicloud_cce_node_pool.managed["edge"].os == "Huawei Cloud EulerOS 2.0"
    error_message = "flavor per pool, operating system Huawei Cloud EulerOS 2.0 by default"
  }
  assert {
    condition     = huaweicloud_cce_node_pool.managed["edge"].labels["pool"] == "edge" && length(huaweicloud_cce_node_pool.managed["edge"].labels) == 1
    error_message = "the edge pool carries the label pool=edge"
  }
  assert {
    condition     = length(huaweicloud_cce_node_pool.managed["edge"].taints) == 1 && huaweicloud_cce_node_pool.managed["edge"].taints[0].key == "dedicated" && huaweicloud_cce_node_pool.managed["edge"].taints[0].value == "edge" && huaweicloud_cce_node_pool.managed["edge"].taints[0].effect == "NoSchedule"
    error_message = "the edge pool carries the taint dedicated=edge:NoSchedule"
  }
  assert {
    condition     = length(huaweicloud_cce_node_pool.managed["work"].taints) == 0
    error_message = "the work pool has no taint"
  }
  assert {
    condition     = alltrue([for p in values(huaweicloud_cce_node_pool.managed) : p.subnet_id == "subnet-managed" && p.security_groups == tolist(["sg-managed-node"]) && p.key_pair == "catalyst-sov-example-test-01234567-key"])
    error_message = "every pool's nodes are in the managed subnet and only in the pack's node group"
  }
  assert {
    condition     = alltrue([for p in values(huaweicloud_cce_node_pool.managed) : p.root_volume[0].size == 40 && p.root_volume[0].volumetype == "SSD" && p.data_volumes[0].size == 100 && p.data_volumes[0].volumetype == "SSD"])
    error_message = "root volume 40 GB and data volume 100 GB, type SSD, by default"
  }

  # MC8: the cloud's internal name servers on the node subnet.
  assert {
    condition     = huaweicloud_vpc_subnet.managed[0].dns_list == tolist(["198.51.100.53", "198.51.100.54"]) && huaweicloud_vpc_subnet.managed[0].primary_dns == "198.51.100.53" && huaweicloud_vpc_subnet.managed[0].secondary_dns == "198.51.100.54"
    error_message = "the node subnet uses the request's dns_servers"
  }

  # Node egress through the managed NAT gateway.
  assert {
    condition     = huaweicloud_nat_snat_rule.managed[0].subnet_id == "subnet-managed" && huaweicloud_nat_snat_rule.managed[0].floating_ip_id == "eip-managed-nat" && huaweicloud_nat_gateway.managed[0].vpc_id == "vpc-managed"
    error_message = "the managed subnet leaves through its own NAT gateway and EIP"
  }

  # MC8: the API endpoint admits the declared sources only.
  assert {
    condition     = huaweicloud_cce_cluster.managed[0].custom_san == tolist(["203.0.113.20"])
    error_message = "the API server's certificate names the API load balancer's address"
  }
  assert {
    condition     = huaweicloud_elb_loadbalancer.managed_api[0].vpc_id == "vpc-managed" && huaweicloud_elb_loadbalancer.managed_api[0].ipv4_subnet_id == "ipv4-subnet-managed" && huaweicloud_elb_loadbalancer.managed_api[0].ipv4_eip_id == "eip-managed-api"
    error_message = "the API load balancer is in the managed VPC with the API EIP"
  }
  assert {
    condition     = huaweicloud_elb_listener.managed_api[0].protocol == "TCP" && huaweicloud_elb_listener.managed_api[0].protocol_port == 5443 && huaweicloud_elb_listener.managed_api[0].default_pool_id == "pool-managed-api"
    error_message = "the API listener is TCP 5443 to the API pool"
  }
  assert {
    condition     = huaweicloud_elb_listener.managed_api[0].ip_group == "ipg-managed-api" && huaweicloud_elb_listener.managed_api[0].ip_group_enable == "true" && huaweicloud_elb_listener.managed_api[0].access_policy == "white"
    error_message = "the API listener admits only its IP group"
  }
  assert {
    condition     = toset([for i in huaweicloud_elb_ipgroup.managed_api[0].ip_list : i.ip]) == toset(["198.51.100.0/28", "192.0.2.10/32", "203.0.113.11/32", "203.0.113.12/32"])
    error_message = "the IP group is admin_cidrs, provisioner_cidrs and the Sovereign's control-plane and NAT addresses, and nothing else"
  }
  assert {
    condition     = huaweicloud_elb_member.managed_api[0].address == "10.211.1.5" && huaweicloud_elb_member.managed_api[0].protocol_port == 5443 && huaweicloud_elb_member.managed_api[0].subnet_id == "ipv4-subnet-managed"
    error_message = "the API member is the masters' internal address on port 5443"
  }
  assert {
    condition     = huaweicloud_elb_monitor.managed_api[0].port == 5443 && huaweicloud_elb_monitor.managed_api[0].protocol == "TCP"
    error_message = "the API pool is health-checked on TCP 5443"
  }

  # What the next stories read.
  assert {
    condition     = output.managed_cluster.api_endpoint == "https://203.0.113.20:5443" && output.managed_cluster.api_ca == "Q0EtREFUQQ=="
    error_message = "output managed_cluster names the API endpoint and the cluster's authority"
  }
  assert {
    condition     = output.managed_cluster.class == "cce-standard-vpc" && output.managed_cluster.code == "region-c" && output.managed_cluster.cluster_id == "cce-managed"
    error_message = "output managed_cluster names the class, the code and the cluster"
  }
  assert {
    condition     = output.managed_cluster.pod_cidr == "10.212.0.0/16" && output.managed_cluster.service_cidr == "10.213.0.0/16" && output.managed_cluster.vpc_cidr == "10.211.0.0/16" && output.managed_cluster.subnet_cidr == "10.211.1.0/24"
    error_message = "output managed_cluster names the ranges"
  }
  assert {
    condition     = output.managed_cluster.node_pools["edge"] == "np-mock-1" && output.managed_cluster.node_pools["work"] == "np-mock-1" && length(output.managed_cluster.node_pools) == 2
    error_message = "output managed_cluster names the two node pools"
  }
}

# The scan starts at 10.96 (cidr_base 76 + 2*10) and skips the service band.
run "managed_ranges_skip_a_used_octet" {
  command = plan

  variables {
    deployment_id = "feed000000000021"
  }

  assert {
    condition     = huaweicloud_vpc.managed[0].cidr == "10.98.0.0/16" && huaweicloud_cce_cluster.managed[0].container_network_cidr == "10.99.0.0/16" && huaweicloud_cce_cluster.managed[0].service_network_cidr == "10.100.0.0/16"
    error_message = "regions at 10.76 and 10.86, service band 10.96-10.97: managed 10.98, 10.99, 10.100"
  }
}

# The scan starts past 247 (cidr_base 237 + 2*10), wraps to 32 and skips the
# pod supernet 10.42.0.0/15.
run "managed_ranges_wrap_past_247" {
  command = plan

  variables {
    deployment_id = "feed00000000011d"
  }

  assert {
    condition     = huaweicloud_vpc.managed[0].cidr == "10.41.0.0/16" && huaweicloud_cce_cluster.managed[0].container_network_cidr == "10.44.0.0/16" && huaweicloud_cce_cluster.managed[0].service_network_cidr == "10.45.0.0/16"
    error_message = "regions at 10.237 and 10.247, pod supernet 10.42-10.43: managed 10.41, 10.44, 10.45"
  }
}

run "managed_ranges_one_region" {
  command = plan

  variables {
    regions = jsondecode(file("../_contract/fixtures/single-region.tfvars.json")).regions
  }

  assert {
    condition     = huaweicloud_vpc.managed[0].cidr == "10.201.0.0/16" && huaweicloud_cce_cluster.managed[0].container_network_cidr == "10.202.0.0/16" && huaweicloud_cce_cluster.managed[0].service_network_cidr == "10.203.0.0/16"
    error_message = "one region at 10.191: managed 10.201, 10.202, 10.203"
  }
}

run "managed_cluster_refuses_a_class_of_no_file" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-turbo"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 1 } }
    }
  }

  expect_failures = [huaweicloud_cce_cluster.managed]
}

run "managed_cluster_refuses_the_code_of_a_region" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-b"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 1 } }
    }
  }

  expect_failures = [huaweicloud_cce_cluster.managed]
}

run "managed_cluster_refuses_no_name_server" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = []
      node_pools  = { work = { flavor = "size-work", node_count = 1 } }
    }
  }

  expect_failures = [var.managed_cluster]
}

run "managed_cluster_refuses_a_name_server_that_is_no_address" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["ns1.example.test"]
      node_pools  = { work = { flavor = "size-work", node_count = 1 } }
    }
  }

  expect_failures = [var.managed_cluster]
}

run "managed_cluster_refuses_no_node_pool" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = {}
    }
  }

  expect_failures = [var.managed_cluster]
}

run "managed_cluster_refuses_a_pool_of_no_node" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 0 } }
    }
  }

  expect_failures = [var.managed_cluster]
}

run "managed_cluster_refuses_a_small_data_volume" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 1, data_volume_size = 50 } }
    }
  }

  expect_failures = [var.managed_cluster]
}

run "managed_cluster_refuses_an_unknown_taint_effect" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 1, taints = [{ key = "k", value = "v", effect = "NoWay" }] } }
    }
  }

  expect_failures = [var.managed_cluster]
}
