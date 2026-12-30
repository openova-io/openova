# Unit module waf (NET-256). Runs against a mocked provider: no cloud is
# called. Run from the unit's folder:
#   tofu init -backend=false && tofu test
#
# The mocked cloud is a Sovereign of two regions, t42, whose second region,
# me-east-215-b, runs the Workspace: its network vpc-b (10.53.0.0/16), its
# node subnet sub-b (10.53.1.0/24), its edge security group, its gateway
# load balancer's port 80 pool and its edge nodes, each beside an object the
# cloud's fuzzy name filter would also return and the module must not take.

mock_provider "huaweicloud" {
  mock_data "huaweicloud_vpc" {
    defaults = {
      cidr = "10.53.0.0/16"
    }
  }

  mock_data "huaweicloud_vpc_subnet" {
    defaults = {
      cidr   = "10.53.1.0/24"
      vpc_id = "vpc-b"
    }
  }

  mock_data "huaweicloud_networking_secgroups" {
    defaults = {
      security_groups = [
        { id = "sg-edge-b", name = "t42-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
        { id = "sg-edge-b-old", name = "t42-me-east-215-b-edge-sg-old", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
        { id = "sg-edge-a", name = "t42-me-east-215-a-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  mock_data "huaweicloud_elb_pools" {
    defaults = {
      # Each pool is a whole object of the data source (a mock value calls no
      # function); the fields this test does not read are empty.
      pools = [
        {
          id              = "pool-http-b", name = "t42-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
        {
          id              = "pool-http-a", name = "t42-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
        {
          id              = "pool-http-b-old", name = "t42-me-east-215-b-elb-pool-http-old", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  mock_data "huaweicloud_compute_instances" {
    defaults = {
      # Each instance is a whole object of the data source (a mock value calls
      # no function); the fields this test does not read are empty.
      instances = [
        # The two edge nodes of region b.
        {
          id                = "i-1", name = "t42-me-east-215-b-e1a2b3c", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.21", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-2", name = "t42-me-east-215-b-e0f9e8d", security_group_ids = ["sg-node-b", "sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.12", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        # Named as an edge node but not one: letters that are no hexadecimal
        # digits, upper-case digits, seven digits, another security group, an
        # address in another subnet only, no IPv4 address in the node subnet.
        {
          id                = "i-11", name = "t42-me-east-215-b-eghijkl", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.37", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-3", name = "t42-me-east-215-b-eABCDEF", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.31", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-4", name = "t42-me-east-215-b-e1234567", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.32", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-5", name = "t42-me-east-215-b-e111111", security_group_ids = ["sg-node-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.33", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-6", name = "t42-me-east-215-b-e222222", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-a", fixed_ip_v4 = "10.52.1.34", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-12", name = "t42-me-east-215-b-e444aaa", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "", fixed_ip_v6 = "fd00::38", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        # The edge security group of region b, but the old one.
        {
          id                = "i-7", name = "t42-me-east-215-b-e333333", security_group_ids = ["sg-edge-b-old"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.35", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        # In region b's edge group, but named as an edge node of another region.
        {
          id                = "i-10", name = "t42-me-east-215-x-e555555", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.36", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        # A control plane node of region b and the edge node of region a.
        {
          id                = "i-8", name = "t42-me-east-215-b-cp-0", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.5", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-9", name = "t42-me-east-215-a-e444444", security_group_ids = ["sg-edge-a"], network = [{ uuid = "sub-a", fixed_ip_v4 = "10.52.1.40", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
      ]
    }
  }

  mock_resource "huaweicloud_vpc_subnet" {
    defaults = {
      id             = "net-waf"
      ipv4_subnet_id = "v4-waf"
    }
  }

  mock_resource "huaweicloud_networking_secgroup" {
    defaults = {
      id = "sg-waf"
    }
  }

  mock_resource "huaweicloud_waf_dedicated_instance" {
    defaults = {
      id         = "waf-1"
      service_ip = "10.53.250.10"
    }
  }

  mock_resource "huaweicloud_waf_policy" {
    defaults = {
      id = "policy-1"
    }
  }
}

variables {
  waf_name               = "shopfw"
  hosts_json             = "[\"shop.example.test\",\"*.example.test\"]"
  protection_mode        = "block"
  level                  = 2
  primary_dns            = "192.0.2.53"
  secondary_dns          = "192.0.2.54"
  region_code            = "me-east-215-b"
  network_ids_json       = "{\"me-east-215-a\":\"vpc-a\",\"me-east-215-b\":\"vpc-b\"}"
  subnet_ids_json        = "{\"me-east-215-a\":\"sub-a\",\"me-east-215-b\":\"sub-b\"}"
  name_prefix            = "t42"
  huawei_access_key      = "test-access-key"
  huawei_secret_key      = "test-secret-key"
  huawei_project_id      = "test-project"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
  regions = [
    {
      code               = "me-east-215-a"
      cloud_region       = "me-east-215"
      availability_zone  = "zone-a"
      role               = "primary"
      control_plane_size = "s7n.large.4"
      worker_size        = "m7n.xlarge.8"
      worker_count       = 2
    },
    {
      code               = "me-east-215-b"
      cloud_region       = "me-east-215"
      availability_zone  = "zone-b"
      role               = "secondary"
      control_plane_size = "s7n.large.4"
      worker_size        = "m7n.xlarge.8"
      worker_count       = 2
    }
  ]
}

# The firewall of region b: its subnet, its group, the edge nodes' rule that
# admits it, the instance, the policy, one protected host name per host with
# the region's two edge nodes as servers, and its member of the region's
# port 80 pool. Every port is 80.
run "fronts_the_region_gateway" {
  command = apply

  assert {
    condition     = huaweicloud_vpc_subnet.waf.name == "t42-me-east-215-b-waf-shopfw-subnet" && huaweicloud_vpc_subnet.waf.cidr == "10.53.250.0/24" && huaweicloud_vpc_subnet.waf.gateway_ip == "10.53.250.1" && huaweicloud_vpc_subnet.waf.vpc_id == "vpc-b" && huaweicloud_vpc_subnet.waf.availability_zone == "zone-b"
    error_message = "The firewall's subnet must be t42-me-east-215-b-waf-shopfw-subnet, 10.53.250.0/24 with gateway 10.53.250.1, in the region's network vpc-b and zone zone-b."
  }
  assert {
    condition     = huaweicloud_vpc_subnet.waf.primary_dns == "192.0.2.53" && huaweicloud_vpc_subnet.waf.secondary_dns == "192.0.2.54" && huaweicloud_vpc_subnet.waf.dns_list == tolist(["192.0.2.53", "192.0.2.54"])
    error_message = "The firewall's subnet must carry the cloud's internal name servers, primary_dns then secondary_dns."
  }
  assert {
    condition     = huaweicloud_networking_secgroup.waf.name == "t42-me-east-215-b-waf-shopfw-sg"
    error_message = "The firewall's security group must be t42-me-east-215-b-waf-shopfw-sg."
  }
  assert {
    condition     = huaweicloud_networking_secgroup_rule.waf_ingress_80.security_group_id == "sg-waf" && huaweicloud_networking_secgroup_rule.waf_ingress_80.direction == "ingress" && huaweicloud_networking_secgroup_rule.waf_ingress_80.ethertype == "IPv4" && huaweicloud_networking_secgroup_rule.waf_ingress_80.protocol == "tcp" && huaweicloud_networking_secgroup_rule.waf_ingress_80.port_range_min == 80 && huaweicloud_networking_secgroup_rule.waf_ingress_80.port_range_max == 80 && huaweicloud_networking_secgroup_rule.waf_ingress_80.remote_ip_prefix == "0.0.0.0/0"
    error_message = "The firewall's group must admit inbound IPv4 TCP 80 from anywhere, and only that."
  }
  assert {
    condition     = huaweicloud_networking_secgroup_rule.edge_from_waf.security_group_id == "sg-edge-b" && huaweicloud_networking_secgroup_rule.edge_from_waf.direction == "ingress" && huaweicloud_networking_secgroup_rule.edge_from_waf.ethertype == "IPv4" && huaweicloud_networking_secgroup_rule.edge_from_waf.protocol == "tcp" && huaweicloud_networking_secgroup_rule.edge_from_waf.port_range_min == 80 && huaweicloud_networking_secgroup_rule.edge_from_waf.port_range_max == 80 && huaweicloud_networking_secgroup_rule.edge_from_waf.remote_ip_prefix == "10.53.250.0/24"
    error_message = "The rule must sit in the region's edge security group sg-edge-b (the exact name, not the -old one) and admit inbound IPv4 TCP 80 from the firewall's subnet 10.53.250.0/24 only."
  }
  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "t42-me-east-215-b-waf-shopfw" && huaweicloud_waf_dedicated_instance.this.available_zone == "zone-b" && huaweicloud_waf_dedicated_instance.this.vpc_id == "vpc-b" && huaweicloud_waf_dedicated_instance.this.subnet_id == "net-waf" && huaweicloud_waf_dedicated_instance.this.security_group == tolist(["sg-waf"])
    error_message = "The firewall instance must be t42-me-east-215-b-waf-shopfw, in zone zone-b, in the region's network on its own subnet, in its own security group only."
  }
  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.specification_code == "waf.instance.professional" && huaweicloud_waf_dedicated_instance.this.ecs_flavor == "s7n.2xlarge.2" && huaweicloud_waf_dedicated_instance.this.cpu_architecture == "x86"
    error_message = "The firewall instance must have the default specification waf.instance.professional, flavor s7n.2xlarge.2 and architecture x86."
  }
  assert {
    condition     = huaweicloud_waf_policy.this.name == "t42-me-east-215-b-waf-shopfw-policy" && huaweicloud_waf_policy.this.protection_mode == "block" && huaweicloud_waf_policy.this.level == 2 && huaweicloud_waf_policy.this.options[0].basic_web_protection == true && huaweicloud_waf_policy.this.options[0].general_check == true
    error_message = "The policy must be t42-me-east-215-b-waf-shopfw-policy, mode block, level 2, with the basic web protection and the general check on."
  }
  assert {
    condition     = sort(keys(huaweicloud_waf_dedicated_domain.host)) == tolist(["*.example.test", "shop.example.test"]) && alltrue([for h, d in huaweicloud_waf_dedicated_domain.host : d.domain == h && d.policy_id == "policy-1" && d.keep_policy == true && d.proxy == false && d.protect_status == 1])
    error_message = "There must be one protected host name per host, each with the firewall's policy, kept when a host name goes, taking the client's address from the connection and never from a header (proxy off), and protected."
  }
  assert {
    condition     = alltrue([for d in huaweicloud_waf_dedicated_domain.host : length(d.custom_page) == 1 && d.custom_page[0].http_return_code == "403" && d.custom_page[0].block_page_type == "application/json" && d.custom_page[0].page_content == "{\"blocked\":true}"])
    error_message = "Each protected host name must refuse with status 403 and the JSON block page."
  }
  assert {
    condition     = alltrue([for d in huaweicloud_waf_dedicated_domain.host : [for s in d.server : s.address] == ["10.53.1.12", "10.53.1.21"] && alltrue([for s in d.server : s.client_protocol == "HTTP" && s.server_protocol == "HTTP" && s.port == 80 && s.type == "ipv4" && s.vpc_id == "vpc-b"])])
    error_message = "Each protected host name's servers must be exactly the region's two edge nodes, 10.53.1.12 and 10.53.1.21, over HTTP on port 80 in the region's network; no look-alike instance."
  }
  assert {
    condition     = huaweicloud_elb_member.waf.pool_id == "pool-http-b" && huaweicloud_elb_member.waf.address == "10.53.250.10" && huaweicloud_elb_member.waf.protocol_port == 80 && huaweicloud_elb_member.waf.subnet_id == "v4-waf" && huaweicloud_elb_member.waf.name == "t42-me-east-215-b-waf-shopfw"
    error_message = "The firewall must be the member t42-me-east-215-b-waf-shopfw of the region's port 80 pool pool-http-b (the exact name), at its service address on port 80 in its own subnet."
  }
  # No listener, no load balancer, no public address, no node port: the one
  # load-balancer object is the port 80 member, in every file of the module,
  # and no module is called.
  assert {
    condition     = sort(distinct(flatten([for f in fileset(".", "*.tf") : regexall("(?m)^resource \"([a-z_]+)\"", file(f))]))) == tolist(["huaweicloud_elb_member", "huaweicloud_networking_secgroup", "huaweicloud_networking_secgroup_rule", "huaweicloud_vpc_subnet", "huaweicloud_waf_dedicated_domain", "huaweicloud_waf_dedicated_instance", "huaweicloud_waf_policy"]) && length(flatten([for f in fileset(".", "*.tf") : regexall("(?m)^module ", file(f))])) == 0 && huaweicloud_elb_member.waf.protocol_port == 80
    error_message = "The module's .tf files must declare only the subnet, the group and its rules, the firewall instance, policy and host names, and the pool member, and call no module."
  }
  # The member joins the pool only once the firewall protects every host name
  # and the edge nodes admit it: before that, the pool would send requests to
  # a firewall that forwards them nowhere.
  assert {
    condition     = length(regexall("resource \"huaweicloud_elb_member\" \"waf\" \\{[^}]*\\n  depends_on = \\[\\n    huaweicloud_waf_dedicated_domain\\.host,\\n    huaweicloud_networking_secgroup_rule\\.edge_from_waf,\\n  \\]\\n\\}", file("main.tf"))) == 1 && huaweicloud_elb_member.waf.pool_id == "pool-http-b"
    error_message = "The pool member must depend on every protected host name and on the edge group's rule that admits the firewall, and on nothing else."
  }
  # The provider calls the cloud's own endpoints of the five services the
  # module uses, in its cloud region, and verifies TLS as the installation
  # says: the provider's defaults are on the public cloud.
  assert {
    condition     = [for m in regexall("(?m)^ +([a-z]+) += \"https://([a-z]+)\\.\\$\\{local\\.cloud_region\\}\\.\\$\\{var\\.cloud_api_domain\\}\"$", file("versions.tf")) : "https://${m[0]}.${var.regions[0].cloud_region}.${var.cloud_api_domain}"] == ["https://iam.me-east-215.cloud.example.test", "https://vpc.me-east-215.cloud.example.test", "https://ecs.me-east-215.cloud.example.test", "https://elb.me-east-215.cloud.example.test", "https://waf.me-east-215.cloud.example.test"] && alltrue([for m in regexall("(?m)^ +([a-z]+) += \"https://([a-z]+)\\.\\$\\{local\\.cloud_region\\}\\.\\$\\{var\\.cloud_api_domain\\}\"$", file("versions.tf")) : m[0] == m[1]]) && length(regexall("= \"https://", file("versions.tf"))) == 5
    error_message = "versions.tf must set exactly the endpoints iam, vpc, ecs, elb and waf, each https://<service>.<cloud region>.<cloud_api_domain>."
  }
  assert {
    condition     = length(regexall("(?m)^  region += local\\.cloud_region$", file("versions.tf"))) == 1 && length(regexall("(?m)^  insecure = var\\.cloud_api_insecure_tls == \"true\"$", file("versions.tf"))) == 1 && length(regexall("insecure +=", file("versions.tf"))) == 1 && length(regexall("(?m)^provider ", file("versions.tf"))) == 1 && var.cloud_api_insecure_tls == "false"
    error_message = "versions.tf must declare one provider, in the cloud region of regions, that skips TLS verification only when cloud_api_insecure_tls is \"true\", so this run's \"false\" verifies it."
  }
  assert {
    condition     = output.edge_servers == tolist(["10.53.1.12", "10.53.1.21"]) && output.service_ip == "10.53.250.10" && output.subnet_cidr == "10.53.250.0/24" && output.policy_id == "policy-1" && output.instance_id == "waf-1" && sort(keys(output.domain_ids)) == tolist(["*.example.test", "shop.example.test"])
    error_message = "The outputs must report the edge servers, the service address, the subnet, the policy, the instance and one identifier per host."
  }
  assert {
    condition     = output.member_id == huaweicloud_elb_member.waf.id && output.domain_ids["shop.example.test"] == huaweicloud_waf_dedicated_domain.host["shop.example.test"].id
    error_message = "The outputs must report the pool member's identifier and each host's protected host name identifier."
  }
  # What the module asks the cloud for: the region's network and node subnet
  # by the facts, the edge group, the TCP pool and the edge nodes by name.
  assert {
    condition     = data.huaweicloud_vpc.region.id == "vpc-b" && data.huaweicloud_vpc_subnet.node.id == "sub-b" && data.huaweicloud_networking_secgroups.edge.name == "t42-me-east-215-b-edge-sg" && data.huaweicloud_elb_pools.http.name == "t42-me-east-215-b-elb-pool-http" && data.huaweicloud_elb_pools.http.protocol == "TCP" && data.huaweicloud_compute_instances.edge.name == "t42-me-east-215-b-e"
    error_message = "The lookups must be of network vpc-b, subnet sub-b, the group t42-me-east-215-b-edge-sg, the TCP pool t42-me-east-215-b-elb-pool-http and the instances named t42-me-east-215-b-e."
  }
}

# The first region's gateway load balancer has the bare prefix: its pool is
# t42-elb-pool-http, and its edge node the server.
run "first_region_takes_the_bare_prefix_pool" {
  command = plan

  variables {
    region_code = "me-east-215-a"
  }

  override_data {
    target = data.huaweicloud_vpc_subnet.node
    values = {
      cidr   = "10.52.1.0/24"
      vpc_id = "vpc-a"
    }
  }

  assert {
    condition     = huaweicloud_elb_member.waf.pool_id == "pool-http-a" && huaweicloud_networking_secgroup_rule.edge_from_waf.security_group_id == "sg-edge-a" && huaweicloud_waf_dedicated_instance.this.available_zone == "zone-a" && huaweicloud_vpc_subnet.waf.vpc_id == "vpc-a"
    error_message = "In the first region the firewall must join pool t42-elb-pool-http, open the edge group of region a, and sit in zone-a and vpc-a."
  }
  assert {
    condition     = alltrue([for d in huaweicloud_waf_dedicated_domain.host : [for s in d.server : s.address] == ["10.52.1.40"]])
    error_message = "In the first region the servers must be region a's edge node 10.52.1.40 only."
  }
}

run "log_mode_level_three_one_name_server_another_index" {
  command = plan

  variables {
    waf_name        = "shop-firewall-north1"
    protection_mode = "log"
    level           = 3
    secondary_dns   = ""
    subnet_index    = 7
    hosts_json      = "[\"api.example.test\"]"
  }

  assert {
    condition     = huaweicloud_waf_policy.this.protection_mode == "log" && huaweicloud_waf_policy.this.level == 3
    error_message = "The policy must take protection_mode log and level 3."
  }
  assert {
    condition     = huaweicloud_vpc_subnet.waf.dns_list == tolist(["192.0.2.53"]) && huaweicloud_vpc_subnet.waf.cidr == "10.53.7.0/24" && huaweicloud_vpc_subnet.waf.gateway_ip == "10.53.7.1"
    error_message = "With no second name server the subnet must carry the first only; subnet_index 7 must give 10.53.7.0/24."
  }
  # An empty second name server is not sent: the attribute is left out, and
  # the plan keeps the value the subnet has (the run above made it), where an
  # empty one would set it empty.
  assert {
    condition     = huaweicloud_vpc_subnet.waf.secondary_dns != "" && huaweicloud_vpc_subnet.waf.primary_dns == "192.0.2.53"
    error_message = "With no second name server the subnet's secondary_dns must be left out (null), never set empty."
  }
  assert {
    condition     = keys(huaweicloud_waf_dedicated_domain.host) == ["api.example.test"]
    error_message = "One host must give one protected host name."
  }
  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "t42-me-east-215-b-waf-shop-firewall-north1"
    error_message = "A name of 20 characters, the longest, must be taken."
  }
}

# A prefix as the installation makes it, catalyst-<name>-<8 hexadecimal
# digits): the full name, 74 characters, is cut to its first 48, a dash and
# the first 8 hexadecimal digits of its SHA-256, so the subnet's name, the
# longest, is 64 characters, the cloud's limit. The region's objects are found
# by the long prefix.
run "cuts_a_long_name_to_the_clouds_limit" {
  command = plan

  variables {
    name_prefix = "catalyst-acme-example-test-1a2b3c4d"
    waf_name    = "shop-firewall-north1"
  }

  override_data {
    target = data.huaweicloud_networking_secgroups.edge
    values = {
      security_groups = [
        { id = "sg-edge-b", name = "catalyst-acme-example-test-1a2b3c4d-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_elb_pools.http
    values = {
      pools = [
        {
          id              = "pool-http-b", name = "catalyst-acme-example-test-1a2b3c4d-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_compute_instances.edge
    values = {
      instances = [
        {
          id                = "i-1", name = "catalyst-acme-example-test-1a2b3c4d-me-east-215-b-e1a2b3c", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.21", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
      ]
    }
  }

  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "catalyst-acme-example-test-1a2b3c4d-me-east-215--951ee21d" && huaweicloud_elb_member.waf.name == "catalyst-acme-example-test-1a2b3c4d-me-east-215--951ee21d" && huaweicloud_vpc_subnet.waf.name == "catalyst-acme-example-test-1a2b3c4d-me-east-215--951ee21d-subnet" && huaweicloud_networking_secgroup.waf.name == "catalyst-acme-example-test-1a2b3c4d-me-east-215--951ee21d-sg" && huaweicloud_waf_policy.this.name == "catalyst-acme-example-test-1a2b3c4d-me-east-215--951ee21d-policy"
    error_message = "A full name of 74 characters must be cut to its first 48 characters, a dash and the first 8 hexadecimal digits of its SHA-256, 951ee21d."
  }
  assert {
    condition     = max([for n in [huaweicloud_waf_dedicated_instance.this.name, huaweicloud_elb_member.waf.name, huaweicloud_vpc_subnet.waf.name, huaweicloud_networking_secgroup.waf.name, huaweicloud_waf_policy.this.name] : length(n)]...) == 64
    error_message = "No name of the firewall's objects may pass the cloud's limit of 64 characters, and the longest must reach it."
  }
  assert {
    condition     = huaweicloud_elb_member.waf.pool_id == "pool-http-b" && huaweicloud_networking_secgroup_rule.edge_from_waf.security_group_id == "sg-edge-b" && alltrue([for d in huaweicloud_waf_dedicated_domain.host : [for s in d.server : s.address] == ["10.53.1.21"]])
    error_message = "The region's pool, edge group and edge node must be found by the long prefix."
  }
}

# The boundary of the cut: a full name of 57 characters is kept whole, one of
# 58 is cut.
run "keeps_a_name_of_57_characters" {
  command = plan

  variables {
    name_prefix = "catalyst-t42-1a2b3c4d"
    waf_name    = "shopfront-guard-1"
  }

  override_data {
    target = data.huaweicloud_networking_secgroups.edge
    values = {
      security_groups = [
        { id = "sg-edge-b", name = "catalyst-t42-1a2b3c4d-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_elb_pools.http
    values = {
      pools = [
        {
          id              = "pool-http-b", name = "catalyst-t42-1a2b3c4d-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_compute_instances.edge
    values = {
      instances = [
        {
          id                = "i-1", name = "catalyst-t42-1a2b3c4d-me-east-215-b-e1a2b3c", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.21", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
      ]
    }
  }

  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "catalyst-t42-1a2b3c4d-me-east-215-b-waf-shopfront-guard-1" && huaweicloud_vpc_subnet.waf.name == "catalyst-t42-1a2b3c4d-me-east-215-b-waf-shopfront-guard-1-subnet" && length(huaweicloud_vpc_subnet.waf.name) == 64
    error_message = "A full name of 57 characters must be kept whole, its subnet's name 64 characters."
  }
}

run "cuts_a_name_of_58_characters" {
  command = plan

  variables {
    name_prefix = "catalyst-t42-1a2b3c4d"
    waf_name    = "shopfront-guard-12"
  }

  override_data {
    target = data.huaweicloud_networking_secgroups.edge
    values = {
      security_groups = [
        { id = "sg-edge-b", name = "catalyst-t42-1a2b3c4d-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_elb_pools.http
    values = {
      pools = [
        {
          id              = "pool-http-b", name = "catalyst-t42-1a2b3c4d-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  override_data {
    target = data.huaweicloud_compute_instances.edge
    values = {
      instances = [
        {
          id                = "i-1", name = "catalyst-t42-1a2b3c4d-me-east-215-b-e1a2b3c", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.21", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
      ]
    }
  }

  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "catalyst-t42-1a2b3c4d-me-east-215-b-waf-shopfron-1819cb4f" && huaweicloud_vpc_subnet.waf.name == "catalyst-t42-1a2b3c4d-me-east-215-b-waf-shopfron-1819cb4f-subnet" && length(huaweicloud_vpc_subnet.waf.name) == 64
    error_message = "A full name of 58 characters must be cut to its first 48 characters, a dash and the first 8 hexadecimal digits of its SHA-256, 1819cb4f."
  }
}

# The plain Workspace (../../workspaces/waf.yaml): its variables, each with its
# placeholder filled as the writer fills it, are the run's variables, so the
# plan below is the plan of that Workspace. Every value travels as a string:
# the level "3" becomes the number 3, the host list is JSON in single quotes.
run "the_plain_workspace_runs_this_module" {
  command = plan

  variables {
    waf_name        = yamldecode(replace(file("../../workspaces/waf.yaml"), "__NAME__", "edgefw")).spec.forProvider.vars[0].value
    hosts_json      = yamldecode(replace(file("../../workspaces/waf.yaml"), "__HOSTS_JSON__", "[\"shop.example.test\",\"*.shop.example.test\"]")).spec.forProvider.vars[1].value
    protection_mode = yamldecode(replace(file("../../workspaces/waf.yaml"), "__MODE__", "log")).spec.forProvider.vars[2].value
    level           = yamldecode(replace(file("../../workspaces/waf.yaml"), "__LEVEL__", "3")).spec.forProvider.vars[3].value
    primary_dns     = yamldecode(replace(file("../../workspaces/waf.yaml"), "__PRIMARY_DNS__", "192.0.2.63")).spec.forProvider.vars[4].value
    secondary_dns   = yamldecode(replace(file("../../workspaces/waf.yaml"), "__SECONDARY_DNS__", "192.0.2.64")).spec.forProvider.vars[5].value
  }

  assert {
    condition     = huaweicloud_waf_dedicated_instance.this.name == "t42-me-east-215-b-waf-edgefw" && huaweicloud_waf_policy.this.protection_mode == "log" && huaweicloud_waf_policy.this.level == 3 && sort(keys(huaweicloud_waf_dedicated_domain.host)) == tolist(["*.shop.example.test", "shop.example.test"]) && huaweicloud_vpc_subnet.waf.primary_dns == "192.0.2.63" && huaweicloud_vpc_subnet.waf.secondary_dns == "192.0.2.64" && huaweicloud_vpc_subnet.waf.dns_list == tolist(["192.0.2.63", "192.0.2.64"])
    error_message = "The Workspace's six variables, filled as the writer fills them, must reach the module: the firewall edgefw, mode log, level 3, the two hosts, the two name servers."
  }
  assert {
    condition     = [for v in yamldecode(file("../../workspaces/waf.yaml")).spec.forProvider.vars : v.key] == ["waf_name", "hosts_json", "protection_mode", "level", "primary_dns", "secondary_dns"] && huaweicloud_waf_policy.this.name == "t42-me-east-215-b-waf-edgefw-policy"
    error_message = "The Workspace's variables must be the firewall's six, in the order this run reads them."
  }
  assert {
    condition     = yamldecode(file("../../workspaces/waf.yaml")).kind == "Workspace" && yamldecode(file("../../workspaces/waf.yaml")).apiVersion == "opentofu.m.upbound.io/v1beta1" && yamldecode(file("../../workspaces/waf.yaml")).metadata.namespace == "catalyst-infra" && yamldecode(file("../../workspaces/waf.yaml")).metadata.labels["compose.openova.io/workspace-class"] == "unit" && yamldecode(file("../../workspaces/waf.yaml")).metadata.name == "__NAME__" && yamldecode(file("../../workspaces/waf.yaml")).metadata.annotations["crossplane.io/external-name"] == "catalyst-infra-__NAME__" && endswith(huaweicloud_networking_secgroup.waf.name, "-waf-edgefw-sg")
    error_message = "../../workspaces/waf.yaml must be a unit Workspace of opentofu.m.upbound.io/v1beta1 in catalyst-infra, named as the firewall it makes."
  }
  assert {
    condition     = yamldecode(file("../../workspaces/waf.yaml")).spec.forProvider.source == "Remote" && yamldecode(file("../../workspaces/waf.yaml")).spec.forProvider.module == "git::$${GITOPS_REPO_URL}//infra/providers/huawei/day2/waf?ref=$${GITOPS_REVISION}" && yamldecode(file("../../workspaces/waf.yaml")).spec.providerConfigRef.kind == "ClusterProviderConfig" && yamldecode(file("../../workspaces/waf.yaml")).spec.providerConfigRef.name == "cloud" && huaweicloud_elb_member.waf.pool_id == "pool-http-b"
    error_message = "The Workspace must run this module, day2/waf, of the GitOps repository at the GitOps revision, with the cluster provider configuration cloud."
  }
  assert {
    condition     = [for f in yamldecode(file("../../workspaces/waf.yaml")).spec.forProvider.varFiles : "${f.source}/${f.format}/${try(f.configMapKeyRef.name, f.secretKeyRef.name)}/${try(f.configMapKeyRef.key, f.secretKeyRef.key)}"] == ["ConfigMapKey/JSON/infrastructure-facts/facts.auto.tfvars.json", "SecretKey/JSON/sovereign-base-secret-inputs/secret.auto.tfvars.json", "ConfigMapKey/JSON/sovereign-base-inputs/inputs.auto.tfvars.json"] && huaweicloud_vpc_subnet.waf.vpc_id == "vpc-b"
    error_message = "The Workspace's variable files must be the facts, the credential and the bootstrap inputs, in that order."
  }
  assert {
    condition     = !can(yamldecode(file("../../workspaces/waf.yaml")).spec.forProvider.env) && !can(yamldecode(file("../../workspaces/waf.yaml")).spec.writeConnectionSecretToRef) && !issensitive(output.edge_servers) && !issensitive(output.subnet_cidr)
    error_message = "The Workspace must have no environment and write no connection secret, and no output of the module is sensitive."
  }
}

# ── Refusals ─────────────────────────────────────────────────────────────────

run "refuses_a_region_without_facts" {
  command = plan

  variables {
    region_code = "me-east-215-c"
  }

  expect_failures = [data.huaweicloud_vpc.region]
}

run "refuses_a_region_without_a_network_fact" {
  command = plan

  variables {
    network_ids_json = "{\"me-east-215-a\":\"vpc-a\"}"
  }

  expect_failures = [data.huaweicloud_vpc.region]
}

run "refuses_a_region_without_a_subnet_fact" {
  command = plan

  variables {
    subnet_ids_json = "{\"me-east-215-a\":\"sub-a\"}"
  }

  expect_failures = [data.huaweicloud_vpc.region]
}

run "refuses_a_region_without_a_zone" {
  command = plan

  variables {
    regions = [
      { code = "me-east-215-a", cloud_region = "me-east-215", availability_zone = "zone-a" },
      { code = "me-east-215-b", cloud_region = "me-east-215" },
    ]
  }

  expect_failures = [data.huaweicloud_vpc.region]
}

run "refuses_a_node_subnet_of_another_network" {
  command = plan

  override_data {
    target = data.huaweicloud_vpc_subnet.node
    values = {
      cidr   = "10.53.1.0/24"
      vpc_id = "vpc-x"
    }
  }

  expect_failures = [data.huaweicloud_vpc_subnet.node]
}

run "refuses_a_network_that_is_not_a_slash_16" {
  command = plan

  override_data {
    target = data.huaweicloud_vpc.region
    values = {
      cidr = "10.53.0.0/20"
    }
  }

  expect_failures = [huaweicloud_vpc_subnet.waf]
}

run "refuses_a_subnet_over_the_node_subnet" {
  command = plan

  variables {
    subnet_index = 1
  }

  expect_failures = [huaweicloud_vpc_subnet.waf]
}

# A node subnet larger than a /24 holds the firewall's subnet 10.53.3.0/24.
run "refuses_a_subnet_inside_a_larger_node_subnet" {
  command = plan

  variables {
    subnet_index = 3
  }

  override_data {
    target = data.huaweicloud_vpc_subnet.node
    values = {
      cidr   = "10.53.0.0/20"
      vpc_id = "vpc-b"
    }
  }

  expect_failures = [huaweicloud_vpc_subnet.waf]
}

# The firewall's subnet 10.53.7.0/24 holds a node subnet smaller than a /24.
run "refuses_a_node_subnet_inside_the_subnet" {
  command = plan

  variables {
    subnet_index = 7
  }

  override_data {
    target = data.huaweicloud_vpc_subnet.node
    values = {
      cidr   = "10.53.7.64/26"
      vpc_id = "vpc-b"
    }
  }

  expect_failures = [huaweicloud_vpc_subnet.waf]
}

# Beside a node subnet 10.53.0.0/20, the next /24, 10.53.16.0/24, is taken.
run "takes_the_next_subnet_beside_a_larger_node_subnet" {
  command = plan

  variables {
    subnet_index = 16
  }

  override_data {
    target = data.huaweicloud_vpc_subnet.node
    values = {
      cidr   = "10.53.0.0/20"
      vpc_id = "vpc-b"
    }
  }

  assert {
    condition     = huaweicloud_vpc_subnet.waf.cidr == "10.53.16.0/24" && huaweicloud_vpc_subnet.waf.gateway_ip == "10.53.16.1"
    error_message = "the firewall's subnet must be the /24 of index 16 beside the node subnet 10.53.0.0/20, its gateway the first host."
  }
}

run "refuses_no_edge_group" {
  command = plan

  override_data {
    target = data.huaweicloud_networking_secgroups.edge
    values = {
      security_groups = [
        { id = "sg-edge-b-old", name = "t42-me-east-215-b-edge-sg-old", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  expect_failures = [data.huaweicloud_networking_secgroups.edge]
}

run "refuses_two_edge_groups_of_the_name" {
  command = plan

  override_data {
    target = data.huaweicloud_networking_secgroups.edge
    values = {
      security_groups = [
        { id = "sg-edge-b", name = "t42-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
        { id = "sg-edge-b-2", name = "t42-me-east-215-b-edge-sg", created_at = "", description = "", enterprise_project_id = "", updated_at = "" },
      ]
    }
  }

  expect_failures = [data.huaweicloud_networking_secgroups.edge]
}

run "refuses_no_pool" {
  command = plan

  override_data {
    target = data.huaweicloud_elb_pools.http
    values = {
      pools = [
        {
          id              = "pool-http-b-old", name = "t42-me-east-215-b-elb-pool-http-old", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  expect_failures = [data.huaweicloud_elb_pools.http]
}

run "refuses_two_pools_of_the_name" {
  command = plan

  override_data {
    target = data.huaweicloud_elb_pools.http
    values = {
      pools = [
        {
          id              = "pool-http-b", name = "t42-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
        {
          id              = "pool-http-b-2", name = "t42-me-east-215-b-elb-pool-http", protocol = "TCP",
          any_port_enable = false, az_affinity = [], connection_drain_enabled = false, connection_drain_timeout = 0, created_at = "", description = "", enterprise_project_id = "", healthmonitor_id = "", ip_version = "", lb_method = "", listeners = [], loadbalancers = [], member_deletion_protection_enable = false, members = [], minimum_healthy_member_count = 0, persistence = [], protection_reason = "", protection_status = "", public_border_group = "", quic_cid_hash_strategy = [], slow_start_duration = 0, slow_start_enabled = false, type = "", updated_at = "", vpc_id = ""
        },
      ]
    }
  }

  expect_failures = [data.huaweicloud_elb_pools.http]
}

run "refuses_no_edge_node" {
  command = plan

  override_data {
    target = data.huaweicloud_compute_instances.edge
    values = {
      instances = [
        {
          id                = "i-11", name = "t42-me-east-215-b-eghijkl", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.37", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-12", name = "t42-me-east-215-b-e444aaa", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "", fixed_ip_v6 = "fd00::38", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-3", name = "t42-me-east-215-b-eABCDEF", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.31", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-6", name = "t42-me-east-215-b-e222222", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-a", fixed_ip_v4 = "10.52.1.34", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-7", name = "t42-me-east-215-b-e333333", security_group_ids = ["sg-edge-b-old"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.35", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-4", name = "t42-me-east-215-b-e1234567", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.32", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
        {
          id                = "i-10", name = "t42-me-east-215-x-e555555", security_group_ids = ["sg-edge-b"], network = [{ uuid = "sub-b", fixed_ip_v4 = "10.53.1.36", fixed_ip_v6 = "", mac = "", port = "" }],
          availability_zone = "", charging_mode = "", enterprise_project_id = "", expired_time = "", flavor_id = "", flavor_name = "", image_id = "", image_name = "", key_pair = "", public_ip = "", scheduler_hints = [], status = "", system_disk_id = "", tags = {}, user_data = "", volume_attached = []
        },
      ]
    }
  }

  expect_failures = [data.huaweicloud_compute_instances.edge]
}

run "refuses_bad_firewall_values" {
  command = plan

  variables {
    waf_name               = "Shop_FW"
    protection_mode        = "detect"
    level                  = 4
    primary_dns            = "2001:db8::"
    secondary_dns          = "2001:db8::"
    subnet_index           = 256
    specification_code     = "professional"
    ecs_flavor             = "large"
    cpu_architecture       = "riscv"
    cloud_api_insecure_tls = "yes"
  }

  expect_failures = [var.waf_name, var.protection_mode, var.level, var.primary_dns, var.secondary_dns, var.subnet_index, var.specification_code, var.ecs_flavor, var.cpu_architecture, var.cloud_api_insecure_tls]
}

run "refuses_a_name_over_20_characters" {
  command = plan

  variables {
    waf_name = "shop-firewall-north12"
  }

  expect_failures = [var.waf_name]
}

run "refuses_name_servers_out_of_range" {
  command = plan

  variables {
    primary_dns   = "192.0.2.300"
    secondary_dns = "192.0.2.256"
  }

  expect_failures = [var.primary_dns, var.secondary_dns]
}

run "refuses_level_zero_and_a_negative_index" {
  command = plan

  variables {
    level        = 0
    subnet_index = -1
  }

  expect_failures = [var.level, var.subnet_index]
}

run "refuses_a_fractional_level_and_index" {
  command = plan

  variables {
    level        = 1.5
    subnet_index = 2.5
  }

  expect_failures = [var.level, var.subnet_index]
}

run "refuses_an_empty_host_list" {
  command = plan

  variables {
    hosts_json = "[]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_a_host_named_twice" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop.example.test\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_a_single_label_host" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_an_upper_case_host" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"Shop.example.test\"]"
  }

  expect_failures = [var.hosts_json]
}

# Four labels of 63 characters: each label is valid, the name of 255 is not.
run "refuses_a_host_over_253_characters" {
  command = plan

  variables {
    hosts_json = "[\"${format("%063d", 1)}.${format("%063d", 2)}.${format("%063d", 3)}.${format("%063d", 4)}\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_hosts_that_are_not_a_list" {
  command = plan

  variables {
    hosts_json = "\"shop.example.test\""
  }

  expect_failures = [var.hosts_json]
}

run "refuses_regions_across_cloud_regions" {
  command = plan

  variables {
    regions = [
      { code = "me-east-215-a", cloud_region = "me-east-215", availability_zone = "zone-a" },
      { code = "me-east-215-b", cloud_region = "me-east-216", availability_zone = "zone-b" },
    ]
  }

  expect_failures = [var.regions]
}

run "refuses_no_region" {
  command = plan

  variables {
    regions = []
  }

  expect_failures = [var.regions]
}

run "refuses_a_missing_installation_domain" {
  command = plan

  variables {
    cloud_api_domain = null
  }

  expect_failures = [var.cloud_api_domain]
}

# Each branch of the name rules, one bad value of a rule per run: a name
# ending with a dash, a name starting with a digit, a region code named twice,
# and in the first label of a host and in a later one, a label of 64
# characters, a label starting with a dash and a label ending with a dash;
# then a * outside the first label.
run "refuses_a_name_ending_with_a_dash_and_a_first_label_of_64_characters" {
  command = plan

  variables {
    waf_name   = "shop-"
    hosts_json = "[\"shop.example.test\",\"${format("%064d", 1)}.example.test\"]"
  }

  expect_failures = [var.waf_name, var.hosts_json]
}

run "refuses_a_name_starting_with_a_digit_and_a_later_label_of_64_characters" {
  command = plan

  variables {
    waf_name   = "1shop"
    hosts_json = "[\"shop.example.test\",\"shop.${format("%064d", 1)}.test\"]"
  }

  expect_failures = [var.waf_name, var.hosts_json]
}

run "refuses_a_first_label_starting_with_a_dash_and_a_region_named_twice" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"-shop.example.test\"]"
    regions = [
      { code = "me-east-215-b", cloud_region = "me-east-215", availability_zone = "zone-a" },
      { code = "me-east-215-b", cloud_region = "me-east-215", availability_zone = "zone-b" },
    ]
  }

  expect_failures = [var.hosts_json, var.regions]
}

run "refuses_a_later_label_starting_with_a_dash" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop.-example.test\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_a_first_label_ending_with_a_dash" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop-.example.test\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_a_later_label_ending_with_a_dash" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop.example-.test\"]"
  }

  expect_failures = [var.hosts_json]
}

run "refuses_a_star_outside_the_first_label" {
  command = plan

  variables {
    hosts_json = "[\"shop.example.test\",\"shop.*.example.test\"]"
  }

  expect_failures = [var.hosts_json]
}
