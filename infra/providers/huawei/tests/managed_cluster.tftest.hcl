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

override_resource {
  target = huaweicloud_vpc_eip.managed_gateway
  values = {
    id      = "eip-managed-gateway"
    address = "203.0.113.22"
  }
}

override_resource {
  target = huaweicloud_networking_secgroup.managed_edge
  values = {
    id = "sg-managed-edge"
  }
}

override_resource {
  target = huaweicloud_elb_pool.managed_gateway
  values = {
    id = "pool-managed-gateway"
  }
}

# NET-325: what the service lists for the cluster's nodes: the two nodes of
# the edge pool carry the edge tag, the three of the work pool none, and one
# machine carries another value of the tag.
override_data {
  target = data.huaweicloud_cce_nodes.managed
  values = {
    nodes = [
      {
        name         = "work-a", private_ip = "10.211.1.30", tags = {},
        id           = "work-a", server_id = "work-a", status = "Active", subnet_id = "subnet-managed", availability_zone = null, billing_mode = null, data_volumes = null,
        ecs_group_id = null, enterprise_project_id = null, flavor_id = null, hostname_config = null, key_pair = null, os = null, public_ip = null, root_volume = null,
      },
      {
        name         = "edge-b", private_ip = "10.211.1.21", tags = { "catalyst-node-role" = "edge" },
        id           = "edge-b", server_id = "edge-b", status = "Active", subnet_id = "subnet-managed", availability_zone = null, billing_mode = null, data_volumes = null,
        ecs_group_id = null, enterprise_project_id = null, flavor_id = null, hostname_config = null, key_pair = null, os = null, public_ip = null, root_volume = null,
      },
      {
        name         = "work-b", private_ip = "10.211.1.31", tags = { "catalyst-node-role" = "work" },
        id           = "work-b", server_id = "work-b", status = "Active", subnet_id = "subnet-managed", availability_zone = null, billing_mode = null, data_volumes = null,
        ecs_group_id = null, enterprise_project_id = null, flavor_id = null, hostname_config = null, key_pair = null, os = null, public_ip = null, root_volume = null,
      },
      {
        name         = "edge-a", private_ip = "10.211.1.20", tags = { "catalyst-node-role" = "edge" },
        id           = "edge-a", server_id = "edge-a", status = "Active", subnet_id = "subnet-managed", availability_zone = null, billing_mode = null, data_volumes = null,
        ecs_group_id = null, enterprise_project_id = null, flavor_id = null, hostname_config = null, key_pair = null, os = null, public_ip = null, root_volume = null,
      },
      {
        name         = "work-c", private_ip = "10.211.1.32", tags = {},
        id           = "work-c", server_id = "work-c", status = "Active", subnet_id = "subnet-managed", availability_zone = null, billing_mode = null, data_volumes = null,
        ecs_group_id = null, enterprise_project_id = null, flavor_id = null, hostname_config = null, key_pair = null, os = null, public_ip = null, root_volume = null,
      },
    ]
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
        labels     = { "catalyst.openova.io/node-role" = "edge" }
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
    condition     = length(huaweicloud_elb_loadbalancer.managed_gateway) == 0 && length(huaweicloud_vpc_eip.managed_gateway) == 0 && length(huaweicloud_elb_member.managed_gateway) == 0 && length(huaweicloud_networking_secgroup.managed_edge) == 0 && length(data.huaweicloud_cce_nodes.managed) == 0
    error_message = "no public entry of a managed cluster without var.managed_cluster"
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
    condition     = huaweicloud_cce_cluster.managed[0].extend_params[0].cluster_az == "cloud-region-1a"
    error_message = "the masters are in the zone of the primary region when the field names none (CLD-162)"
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
    condition     = huaweicloud_cce_node_pool.managed["edge"].labels["catalyst.openova.io/node-role"] == "edge" && length(huaweicloud_cce_node_pool.managed["edge"].labels) == 1
    error_message = "the edge pool carries the edge label catalyst.openova.io/node-role=edge"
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
    condition     = alltrue([for p in values(huaweicloud_cce_node_pool.managed) : p.subnet_id == "subnet-managed" && p.key_pair == "catalyst-sov-example-test-01234567-key"])
    error_message = "every pool's nodes are in the managed subnet"
  }
  assert {
    condition     = huaweicloud_cce_node_pool.managed["work"].security_groups == tolist(["sg-managed-node"]) && length(huaweicloud_cce_node_pool.managed["work"].tags) == 0
    error_message = "the work pool is only in the pack's node group and carries no edge tag"
  }
  assert {
    condition     = huaweicloud_cce_node_pool.managed["edge"].security_groups == tolist(["sg-managed-node", "sg-managed-edge"]) && huaweicloud_cce_node_pool.managed["edge"].tags == tomap({ "catalyst-node-role" = "edge" })
    error_message = "the edge pool is in the node group and the edge group, and its machines carry the edge tag"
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

  # NET-325, MC7: the public entry. A load balancer of the pack in the managed
  # VPC, TCP 443 and 80 to host ports 443 and 80 of the edge nodes only.
  assert {
    condition     = huaweicloud_elb_loadbalancer.managed_gateway[0].vpc_id == "vpc-managed" && huaweicloud_elb_loadbalancer.managed_gateway[0].ipv4_subnet_id == "ipv4-subnet-managed" && huaweicloud_elb_loadbalancer.managed_gateway[0].ipv4_eip_id == "eip-managed-gateway"
    error_message = "the gateway load balancer is in the managed VPC with its own EIP"
  }
  assert {
    condition     = { for k, p in huaweicloud_elb_pool.managed_gateway : k => [p.name, p.protocol, p.loadbalancer_id] } == { https = ["catalyst-sov-example-test-01234567-region-c-gateway-https", "TCP", huaweicloud_elb_loadbalancer.managed_gateway[0].id], http = ["catalyst-sov-example-test-01234567-region-c-gateway-http", "TCP", huaweicloud_elb_loadbalancer.managed_gateway[0].id] }
    error_message = "two TCP pools of the gateway load balancer, https and http"
  }
  assert {
    condition     = { for k, l in huaweicloud_elb_listener.managed_gateway : k => [l.protocol, l.protocol_port, l.default_pool_id] } == { https = ["TCP", 443, "pool-managed-gateway"], http = ["TCP", 80, "pool-managed-gateway"] }
    error_message = "two TCP listeners of the gateway's pools, on 443 and 80"
  }
  assert {
    condition     = { for k, m in huaweicloud_elb_member.managed_gateway : k => "${m.pool_id} :${m.protocol_port}" } == { "https-0" = "pool-managed-gateway :443", "https-1" = "pool-managed-gateway :443", "http-0" = "pool-managed-gateway :80", "http-1" = "pool-managed-gateway :80" }
    error_message = "one member per edge node (two) and host port, 443 and 80; the addresses are read once the pools exist (run managed_gateway_members_are_the_edge_nodes)"
  }
  assert {
    condition     = alltrue([for m in values(huaweicloud_elb_member.managed_gateway) : m.subnet_id == "ipv4-subnet-managed"])
    error_message = "every member is in the managed subnet"
  }
  assert {
    condition     = { for k, h in huaweicloud_elb_monitor.managed_gateway : k => [h.protocol, h.port, h.pool_id] } == { https = ["TCP", 443, "pool-managed-gateway"], http = ["TCP", 80, "pool-managed-gateway"] }
    error_message = "each pool is health-checked on its host port"
  }
  assert {
    condition = alltrue(concat(
      [for l in values(huaweicloud_elb_listener.managed_gateway) : l.protocol_port < 30000 || l.protocol_port > 32767],
      [for m in values(huaweicloud_elb_member.managed_gateway) : m.protocol_port < 30000 || m.protocol_port > 32767],
      [for h in values(huaweicloud_elb_monitor.managed_gateway) : h.port < 30000 || h.port > 32767],
    ))
    error_message = "no listener, member or health check of the public entry uses a port of the node-port range"
  }
  assert {
    condition     = { for k, r in huaweicloud_networking_secgroup_rule.managed_edge_ingress : k => [r.security_group_id, r.direction, r.protocol, r.port_range_min, r.port_range_max, r.remote_ip_prefix] } == { https = ["sg-managed-edge", "ingress", "tcp", 443, 443, "0.0.0.0/0"], http = ["sg-managed-edge", "ingress", "tcp", 80, 80, "0.0.0.0/0"] }
    error_message = "the edge group admits TCP 443 and 80 from any source, and nothing else"
  }
  assert {
    condition     = output.managed_cluster.gateway_address == "203.0.113.22"
    error_message = "output managed_cluster names the address of the public entry"
  }
}

# NET-325: the node list is read once the pools exist, so the members'
# addresses are known only when the plan is applied: these runs apply the
# module against the mocked providers.
run "managed_gateway_members_are_the_edge_nodes" {
  command = apply

  assert {
    condition     = { for k, m in huaweicloud_elb_member.managed_gateway : k => "${m.address}:${m.protocol_port}" } == { "https-0" = "10.211.1.20:443", "https-1" = "10.211.1.21:443", "http-0" = "10.211.1.20:80", "http-1" = "10.211.1.21:80" }
    error_message = "the members are the two nodes with the edge tag at host ports 443 and 80, in address order, and no node of another pool"
  }
}

# A pool whose label names another role is no edge pool; with two edge pools
# every edge node of both is a member.
run "managed_gateway_members_follow_the_edge_label" {
  command = apply

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools = {
        edge = { flavor = "size-edge", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } }
        more = { flavor = "size-edge", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge", pool = "more" } }
        work = { flavor = "size-work", node_count = 3, labels = { "catalyst.openova.io/node-role" = "work" } }
      }
    }
  }

  assert {
    condition     = local.managed_edge_pools == tolist(["edge", "more"]) && local.managed_edge_node_count == 2
    error_message = "the pools labelled edge are edge pools, the pool labelled work is not"
  }
  assert {
    condition     = length(huaweicloud_cce_node_pool.managed["work"].tags) == 0 && huaweicloud_cce_node_pool.managed["more"].tags == tomap({ "catalyst-node-role" = "edge" })
    error_message = "only the machines of edge pools carry the edge tag"
  }
  assert {
    condition     = sort([for m in values(huaweicloud_elb_member.managed_gateway) : m.address if m.protocol_port == 443]) == tolist(["10.211.1.20", "10.211.1.21"])
    error_message = "the members on 443 are the nodes with the edge tag"
  }
}

# The service lists another number of edge nodes than the pools hold (two
# against one): the apply stops rather than build a wrong member set.
run "managed_gateway_refuses_a_wrong_number_of_edge_nodes" {
  command = apply

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools = {
        edge = { flavor = "size-edge", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } }
      }
    }
  }

  expect_failures = [data.huaweicloud_cce_nodes.managed]
}

run "managed_cluster_refuses_no_edge_pool" {
  command = plan

  variables {
    managed_cluster = {
      code        = "region-c"
      class       = "cce-standard-vpc"
      dns_servers = ["198.51.100.53"]
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { pool = "work" } } }
    }
  }

  expect_failures = [var.managed_cluster]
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 0, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, data_volume_size = 50, labels = { "catalyst.openova.io/node-role" = "edge" } } }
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
      node_pools  = { work = { flavor = "size-work", node_count = 1, labels = { "catalyst.openova.io/node-role" = "edge" }, taints = [{ key = "k", value = "v", effect = "NoWay" }] } }
    }
  }

  expect_failures = [var.managed_cluster]
}
