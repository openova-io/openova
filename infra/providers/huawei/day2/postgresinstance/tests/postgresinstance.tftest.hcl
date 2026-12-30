# Runs of the unit module postgresinstance against mocks of the cloud and of
# OpenBao; the passwords come from the real random provider, which calls
# nothing. Run in the module: tofu init -backend=false && tofu test. The runs
# share one state: the first makes the server, the refusals after it plan a
# change the cloud cannot make in place, the runs after them one it can.

mock_provider "huaweicloud" {
  # The catalogue of the cloud. The mock gives it whatever the module asks,
  # so it holds flavors of both modes; the first of each mode by name is not
  # offered in every zone of the server and must be passed over.
  mock_data "huaweicloud_rds_flavors" {
    defaults = {
      flavors = [
        { id = "f1", name = "rds.pg.a1.large.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215c"], az_status = { "me-east-215c" = "normal" } },
        { id = "f2", name = "rds.pg.n1.large.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a", "me-east-215b"], az_status = { "me-east-215a" = "normal", "me-east-215b" = "normal" } },
        { id = "f3", name = "rds.pg.a1.large.2.ha", instance_mode = "ha", mode = "ha", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a"], az_status = { "me-east-215a" = "normal" } },
        { id = "f4", name = "rds.pg.n1.large.2.ha", instance_mode = "ha", mode = "ha", group_type = "general", vcpus = 2, memory = 4, db_versions = ["15", "16", "17"], availability_zones = ["me-east-215a", "me-east-215b"], az_status = { "me-east-215a" = "normal", "me-east-215b" = "normal" } },
      ]
    }
  }
  mock_resource "huaweicloud_rds_instance" {
    defaults = { id = "rds0123", private_ips = ["192.168.0.10"] }
  }
}

mock_provider "vault" {}

# The PostgresInstance catalyst-infra/shop-db with two databases, whose
# bindings are for the namespaces shop and audit.
variables {
  instance_name = "shop-db"
  databases = [
    { name = "shop", owner = "shop_app", extensions = ["pg_trgm", "uuid-ossp"], binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
    { name = "audit", owner = "audit_app", binding = { path = "mounted/data/audit/shared/binding-audit/e1" } },
  ]

  region_code             = "region-a"
  name_prefix             = "catalyst-t01-omani-works-0123abcd"
  network_ids_json        = "{\"region-a\":\"vpc-a-0001\",\"region-b\":\"vpc-b-0001\"}"
  subnet_ids_json         = "{\"region-a\":\"subnet-a-0001\",\"region-b\":\"subnet-b-0001\"}"
  security_group_ids_json = "{\"region-a\":\"sg-a-0001\",\"region-b\":\"sg-b-0001\"}"

  # The entries as the bootstrap module's inputs hold them, attributes unread.
  regions = [
    { code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215a", role = "primary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
    { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215b", role = "secondary", control_plane_size = "s7n.large.4", worker_size = "m7n.xlarge.8", worker_count = 2 },
  ]
  huawei_access_key      = "AKEXAMPLE0123"
  huawei_secret_key      = "SKEXAMPLE0123"
  huawei_project_id      = "project0123"
  cloud_api_domain       = "cloud.example.test"
  cloud_api_insecure_tls = "false"
}

# The defaults: one small PostgreSQL 17 server in the network and zone of its
# region, named after the prefix, the region and the name, reachable on 5432
# only from the region's nodes; per database its own role, the database it
# owns, its extensions and a binding of exactly the keys of postgres v1.
run "server_databases_and_bindings" {
  command = apply

  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-a-shop-db-174df592" && huaweicloud_networking_secgroup.this.name == huaweicloud_rds_instance.this.name
    error_message = "The server or its security group is not named <name_prefix>-<region>-<name>-<hash>."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.vpc_id == "vpc-a-0001" && huaweicloud_rds_instance.this.subnet_id == "subnet-a-0001" && huaweicloud_rds_instance.this.security_group_id == huaweicloud_networking_secgroup.this.id
    error_message = "The server is not in the network and subnet of region-a, or not in its own security group."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.availability_zone == tolist(["me-east-215a"]) && huaweicloud_rds_instance.this.flavor == "rds.pg.n1.large.2"
    error_message = "The server is not one server in the zone of region-a with the first single flavor offered in that zone."
  }
  assert {
    condition     = data.huaweicloud_rds_flavors.this.db_type == "PostgreSQL" && data.huaweicloud_rds_flavors.this.db_version == "17" && data.huaweicloud_rds_flavors.this.instance_mode == "single" && data.huaweicloud_rds_flavors.this.vcpus == 2 && data.huaweicloud_rds_flavors.this.memory == 4
    error_message = "The flavor is not looked up for single PostgreSQL 17 servers of 2 vCPUs and 4 GiB."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.db[0].type == "PostgreSQL" && huaweicloud_rds_instance.this.db[0].version == "17" && huaweicloud_rds_instance.this.db[0].port == 5432
    error_message = "The server is not PostgreSQL 17 on port 5432."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.volume[0].type == "HIGH" && huaweicloud_rds_instance.this.volume[0].size == 40 && huaweicloud_rds_instance.this.backup_strategy[0].start_time == "02:00-03:00" && huaweicloud_rds_instance.this.backup_strategy[0].keep_days == 7
    error_message = "The server does not have 40 GiB of storage class HIGH and daily backups kept 7 days."
  }
  assert {
    condition     = huaweicloud_networking_secgroup.this.delete_default_rules == true && huaweicloud_networking_secgroup_rule.postgres.security_group_id == huaweicloud_networking_secgroup.this.id && huaweicloud_networking_secgroup_rule.postgres.direction == "ingress" && huaweicloud_networking_secgroup_rule.postgres.protocol == "tcp" && huaweicloud_networking_secgroup_rule.postgres.port_range_min == 5432 && huaweicloud_networking_secgroup_rule.postgres.port_range_max == 5432 && huaweicloud_networking_secgroup_rule.postgres.remote_group_id == "sg-a-0001"
    error_message = "The server's group does not let in exactly TCP 5432 from the group of region-a's nodes."
  }
  assert {
    condition     = { for k, r in huaweicloud_networking_secgroup_rule.egress : k => [r.security_group_id == huaweicloud_networking_secgroup.this.id, r.direction, r.remote_ip_prefix] } == { IPv4 = [true, "egress", "0.0.0.0/0"], IPv6 = [true, "egress", "::/0"] }
    error_message = "The server's group does not let everything out."
  }
  assert {
    condition     = terraform_data.pin.output == { version = "17", place = "region-a", primary_zone = "me-east-215a", standby_zone = "me-east-215b" }
    error_message = "The pin does not keep version 17, region-a, the zone of region-a and the zone of region-b for a standby."
  }
  assert {
    condition     = { for k, a in huaweicloud_rds_pg_account.this : k => [a.instance_id, a.name] } == { audit = ["rds0123", "audit_app"], shop = ["rds0123", "shop_app"] } && { for k, d in huaweicloud_rds_pg_database.this : k => [d.instance_id, d.name, d.owner] } == { audit = ["rds0123", "audit", "audit_app"], shop = ["rds0123", "shop", "shop_app"] }
    error_message = "Each database is not made on the server, owned by its own role."
  }
  assert {
    condition     = { for k, p in huaweicloud_rds_pg_plugin.this : k => [p.instance_id, p.database_name, p.name] } == { "shop/pg_trgm" = ["rds0123", "shop", "pg_trgm"], "shop/uuid-ossp" = ["rds0123", "shop", "uuid-ossp"] }
    error_message = "The extensions are not installed in exactly the database that lists them."
  }
  assert {
    condition     = alltrue([for p in random_password.role : can(regex("^[A-Za-z0-9]{32}$", nonsensitive(p.result)))]) && nonsensitive(random_password.role["shop"].result) != nonsensitive(random_password.role["audit"].result) && nonsensitive(huaweicloud_rds_pg_account.this["shop"].password) == nonsensitive(random_password.role["shop"].result)
    error_message = "Each role does not have its own password of 32 letters and digits."
  }
  assert {
    condition     = { for k, b in vault_kv_secret_v2.binding : k => [b.mount, b.name, b.disable_read, b.delete_all_versions] } == { audit = ["mounted", "audit/shared/binding-audit/e1", true, true], shop = ["mounted", "shop/shared/binding-db/e1", true, true] }
    error_message = "A binding is not written to its database's binding path, is read back, or keeps older versions on delete."
  }
  assert {
    condition = nonsensitive(jsondecode(vault_kv_secret_v2.binding["shop"].data_json)) == {
      "type"     = "postgresql"
      "provider" = "bp-postgres-managed"
      "host"     = "192.168.0.10"
      "port"     = "5432"
      "database" = "shop"
      "username" = "shop_app"
      "password" = nonsensitive(random_password.role["shop"].result)
      "sslmode"  = "require"
      "ca.crt"   = ""
    }
    error_message = "The binding of shop does not hold exactly the keys of postgres v1 with the server's private address, shop, its role and password, sslmode require and an empty ca.crt."
  }
  assert {
    condition     = nonsensitive(jsondecode(vault_kv_secret_v2.binding["audit"].data_json)).username == "audit_app" && nonsensitive(jsondecode(vault_kv_secret_v2.binding["audit"].data_json)).database == "audit" && nonsensitive(jsondecode(vault_kv_secret_v2.binding["audit"].data_json)).password == nonsensitive(random_password.role["audit"].result)
    error_message = "The binding of audit does not hold audit, its own role and its own password."
  }
  assert {
    condition = output.endpoint_host == "192.168.0.10" && output.endpoint_port == 5432 && output.databases == [
      { name = "shop", owner = "shop_app", bindingPath = "mounted/data/shop/shared/binding-db/e1" },
      { name = "audit", owner = "audit_app", bindingPath = "mounted/data/audit/shared/binding-audit/e1" },
    ]
    error_message = "The outputs are not the server's address and port and the databases with their owners and binding paths."
  }
}

# Changes the cloud cannot make in place: each is refused at plan, before the
# cloud would replace the server or a role and lose data.
run "refuses_version_change" {
  command = plan
  variables { pg_version = "16" }
  expect_failures = [huaweicloud_rds_instance.this]
}

run "refuses_region_change" {
  command = plan
  variables { region = "region-b" }
  expect_failures = [huaweicloud_rds_instance.this]
}

run "refuses_owner_change" {
  command = plan
  variables {
    databases = [
      { name = "shop", owner = "shop_owner", extensions = ["pg_trgm", "uuid-ossp"], binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
      { name = "audit", owner = "audit_app", binding = { path = "mounted/data/audit/shared/binding-audit/e1" } },
    ]
  }
  expect_failures = [huaweicloud_rds_pg_account.this]
}

# No change: the cluster's own region named, the regions' zones moved, the
# server's flavor withdrawn for one that sorts first, storage under 40 GiB.
run "region_named_is_no_change" {
  command = plan
  variables {
    region      = "region-a"
    storage_gib = 15
    regions     = [{ code = "region-a", cloud_region = "me-east-215", availability_zone = "me-east-215c" }, { code = "region-b", cloud_region = "me-east-215", availability_zone = "me-east-215d" }]
  }
  override_data {
    target = data.huaweicloud_rds_flavors.this
    values = { flavors = [{ id = "f5", name = "rds.pg.a0.large.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 2, memory = 4, db_versions = ["17"], availability_zones = ["me-east-215c", "me-east-215d"], az_status = { "me-east-215c" = "normal", "me-east-215d" = "normal" } }] }
  }
  assert {
    condition     = huaweicloud_rds_instance.this.vpc_id == "vpc-a-0001" && huaweicloud_rds_instance.this.availability_zone == tolist(["me-east-215a"]) && huaweicloud_rds_instance.this.flavor == "rds.pg.n1.large.2" && huaweicloud_rds_instance.this.volume[0].size == 40
    error_message = "The server moves, changes its flavor, or gets less than 40 GiB."
  }
}

# A larger size, more storage (to the next 10 GiB) and longer backups: in place.
run "resize_and_grow" {
  command = apply
  variables {
    size                  = "medium"
    storage_gib           = 95
    backup_retention_days = 14
  }
  override_data {
    target = data.huaweicloud_rds_flavors.this
    values = { flavors = [{ id = "f6", name = "rds.pg.n1.xlarge.2", instance_mode = "single", mode = "single", group_type = "general", vcpus = 4, memory = 8, db_versions = ["17"], availability_zones = ["me-east-215a", "me-east-215b"], az_status = { "me-east-215a" = "normal", "me-east-215b" = "normal" } }] }
  }
  assert {
    condition     = data.huaweicloud_rds_flavors.this.vcpus == 4 && data.huaweicloud_rds_flavors.this.memory == 8
    error_message = "size medium does not look up flavors of 4 vCPUs and 8 GiB."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.volume[0].size == 100 && huaweicloud_rds_instance.this.backup_strategy[0].keep_days == 14
    error_message = "storage_gib 95 does not give 100 GiB, or the backups are not kept 14 days."
  }
  assert {
    condition     = huaweicloud_rds_instance.this.name == "catalyst-t01-omani-works-0123abcd-region-a-shop-db-174df592" && huaweicloud_rds_instance.this.availability_zone == tolist(["me-east-215a"]) && huaweicloud_rds_instance.this.flavor == "rds.pg.n1.xlarge.2"
    error_message = "A resize renames the server, moves its zone, or keeps the old size's flavor."
  }
}

# High availability turned on: the standby goes to the zone kept for it, and
# the flavor is the first of the HA mode offered in both zones.
run "high_availability_on" {
  command = apply
  variables {
    size                  = "medium"
    storage_gib           = 100
    backup_retention_days = 14
    high_availability     = true
  }
  assert {
    condition     = huaweicloud_rds_instance.this.availability_zone == tolist(["me-east-215a", "me-east-215b"]) && huaweicloud_rds_instance.this.ha_replication_mode == "async"
    error_message = "high_availability does not put an asynchronous standby in the zone of region-b."
  }
  assert {
    condition     = data.huaweicloud_rds_flavors.this.instance_mode == "ha" && huaweicloud_rds_instance.this.flavor == "rds.pg.n1.large.2.ha"
    error_message = "high_availability does not take the first HA flavor offered in both zones."
  }
}

# A database added gets its role and binding; one taken out of the list loses
# its database, role and binding; the others stay as they are.
run "database_added_and_removed" {
  command = apply
  variables {
    size                  = "medium"
    storage_gib           = 100
    backup_retention_days = 14
    high_availability     = true
    databases = [
      { name = "shop", owner = "shop_app", extensions = ["pg_trgm", "uuid-ossp"], binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
      { name = "billing", owner = "billing_app", binding = { path = "mounted/data/billing/shared/binding-db/e1" } },
    ]
  }
  assert {
    condition     = keys(huaweicloud_rds_pg_account.this) == ["billing", "shop"] && keys(huaweicloud_rds_pg_database.this) == ["billing", "shop"] && keys(vault_kv_secret_v2.binding) == ["billing", "shop"] && keys(terraform_data.owner) == ["billing", "shop"]
    error_message = "The databases are not exactly shop and billing."
  }
  assert {
    condition     = vault_kv_secret_v2.binding["billing"].name == "billing/shared/binding-db/e1" && nonsensitive(jsondecode(vault_kv_secret_v2.binding["billing"].data_json)).username == "billing_app"
    error_message = "The added database has no binding of its own role."
  }
}

# Refusals of a value: each run breaks one rule and fails the plan with it.
run "refuses_instance_name_not_a_dns_label" {
  command = plan
  variables { instance_name = "Shop_DB" }
  expect_failures = [var.instance_name]
}

run "refuses_pg_version_14" {
  command = plan
  variables { pg_version = "14" }
  expect_failures = [var.pg_version]
}

run "refuses_size_xlarge" {
  command = plan
  variables { size = "xlarge" }
  expect_failures = [var.size]
}

run "refuses_storage_not_whole" {
  command = plan
  variables { storage_gib = 40.5 }
  expect_failures = [var.storage_gib]
}

run "refuses_storage_below_10" {
  command = plan
  variables { storage_gib = 9 }
  expect_failures = [var.storage_gib]
}

run "refuses_storage_above_4000" {
  command = plan
  variables { storage_gib = 4001 }
  expect_failures = [var.storage_gib]
}

run "refuses_backup_retention_0" {
  command = plan
  variables { backup_retention_days = 0 }
  expect_failures = [var.backup_retention_days]
}

run "refuses_backup_retention_36" {
  command = plan
  variables { backup_retention_days = 36 }
  expect_failures = [var.backup_retention_days]
}

run "refuses_storage_type_lower_case" {
  command = plan
  variables { storage_type = "cloudssd" }
  expect_failures = [var.storage_type]
}

run "refuses_database_postgres" {
  command = plan
  variables { databases = [{ name = "postgres", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_database_template1" {
  command = plan
  variables { databases = [{ name = "template1", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_database_starting_pg" {
  command = plan
  variables { databases = [{ name = "pg_shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_database_upper_case" {
  command = plan
  variables { databases = [{ name = "Shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_database_longer_than_63" {
  command = plan
  variables { databases = [{ name = "shop_abcdefghij_abcdefghij_abcdefghij_abcdefghij_abcdefghij_abcd", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_owner_root" {
  command = plan
  variables { databases = [{ name = "shop", owner = "root", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_owner_rdsadmin" {
  command = plan
  variables { databases = [{ name = "shop", owner = "rdsadmin", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_owner_starting_pg" {
  command = plan
  variables { databases = [{ name = "shop", owner = "pg_shop", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_owner_with_a_dash" {
  command = plan
  variables { databases = [{ name = "shop", owner = "shop-app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_extension_not_a_name" {
  command = plan
  variables { databases = [{ name = "shop", owner = "shop_app", extensions = ["pg_trgm; drop"], binding = { path = "mounted/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_binding_path_of_another_mount" {
  command = plan
  variables { databases = [{ name = "shop", owner = "shop_app", binding = { path = "secret/data/shop/shared/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_binding_path_epoch_0" {
  command = plan
  variables { databases = [{ name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e0" } }] }
  expect_failures = [var.databases]
}

run "refuses_binding_path_outside_shared" {
  command = plan
  variables { databases = [{ name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/private/binding-db/e1" } }] }
  expect_failures = [var.databases]
}

run "refuses_database_twice" {
  command = plan
  variables {
    databases = [
      { name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
      { name = "shop", owner = "shop_reader", binding = { path = "mounted/data/shop/shared/binding-reader/e1" } },
    ]
  }
  expect_failures = [var.databases]
}

run "refuses_owner_twice" {
  command = plan
  variables {
    databases = [
      { name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
      { name = "audit", owner = "shop_app", binding = { path = "mounted/data/audit/shared/binding-audit/e1" } },
    ]
  }
  expect_failures = [var.databases]
}

run "refuses_binding_path_twice" {
  command = plan
  variables {
    databases = [
      { name = "shop", owner = "shop_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
      { name = "audit", owner = "audit_app", binding = { path = "mounted/data/shop/shared/binding-db/e1" } },
    ]
  }
  expect_failures = [var.databases]
}

run "refuses_no_regions" {
  command = plan
  variables { regions = [] }
  expect_failures = [var.regions]
}

run "refuses_regions_of_two_cloud_regions" {
  command = plan
  variables {
    regions = [
      { code = "region-a", cloud_region = "me-east-215" },
      { code = "region-b", cloud_region = "me-east-216" },
    ]
  }
  expect_failures = [var.regions]
}

run "refuses_no_cloud_api_domain" {
  command = plan
  variables { cloud_api_domain = null }
  expect_failures = [var.cloud_api_domain]
}

run "refuses_insecure_tls_not_a_word" {
  command = plan
  variables { cloud_api_insecure_tls = "yes" }
  expect_failures = [var.cloud_api_insecure_tls]
}
