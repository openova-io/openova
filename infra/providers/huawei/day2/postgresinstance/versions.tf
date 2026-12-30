# Unit module postgresinstance of the Huawei provider pack (contract C6,
# section Unit module contract, docs/contracts/c6-crossplane-conventions.md).
# The Workspace that runs it, which the Composition postgresinstance-native
# makes of a PostgresInstance
# (clusters/_template/providers/huawei/compositions/postgresinstance-native.yaml),
# gives the state: no back end.

terraform {
  required_version = ">= 1.8.0"

  required_providers {
    huaweicloud = {
      source  = "huaweicloud/huaweicloud"
      version = "~> 1.65"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.9"
    }
    vault = {
      source  = "hashicorp/vault"
      version = "~> 5.14"
    }
  }
}

# As the provider of the pack's bootstrap module: every service endpoint is
# https://<service>.<cloud region>.<cloud_api_domain>, and the cloud region is
# the same in every entry of var.regions.
provider "huaweicloud" {
  region     = local.cloud_region
  access_key = var.huawei_access_key
  secret_key = var.huawei_secret_key
  project_id = var.huawei_project_id

  endpoints = {
    iam = "https://iam.${local.cloud_region}.${var.cloud_api_domain}"
    vpc = "https://vpc.${local.cloud_region}.${var.cloud_api_domain}"
    rds = "https://rds.${local.cloud_region}.${var.cloud_api_domain}"
  }

  insecure = var.cloud_api_insecure_tls == "true"
}

# OpenBao of the cluster, as the producer provider-opentofu (the producers of
# platform/openbao/chart/values.yaml): the engine pod's service account logs in
# with its projected token of audience openbao, which
# clusters/_template/infrastructure/providers/base/provider-opentofu.yaml mounts
# at this path. The producer's policy may write a binding and delete its
# metadata, nothing else: no child token is made, the version of OpenBao is not
# asked, and the binding is never read back (main.tf). The address and the CA
# are the engine pod's too, VAULT_ADDR and VAULT_CACERT, so they follow the
# listener stage of OpenBao (SEC-330).
provider "vault" {
  skip_child_token       = true
  skip_get_vault_version = true

  auth_login {
    path = "auth/kubernetes/login"
    parameters = {
      role = "producer-provider-opentofu"
      jwt  = trimspace(file(var.openbao_token_file))
    }
  }
}
