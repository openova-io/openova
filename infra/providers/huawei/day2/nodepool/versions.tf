# Unit module nodepool of the Huawei provider pack (contract C6, section Unit
# module contract, docs/contracts/c6-crossplane-conventions.md). The Workspace
# that runs it, which the Composition nodepool-native makes of a NodePool
# (clusters/_template/providers/huawei/compositions/nodepool-native.yaml),
# gives the state: no back end.

terraform {
  required_version = ">= 1.8.0"

  required_providers {
    huaweicloud = {
      source  = "huaweicloud/huaweicloud"
      version = "~> 1.65"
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
    ecs = "https://ecs.${local.cloud_region}.${var.cloud_api_domain}"
    vpc = "https://vpc.${local.cloud_region}.${var.cloud_api_domain}"
    evs = "https://evs.${local.cloud_region}.${var.cloud_api_domain}"
    ims = "https://ims.${local.cloud_region}.${var.cloud_api_domain}"
    elb = "https://elb.${local.cloud_region}.${var.cloud_api_domain}"

    # The scaling group of a pool with bounds (scaling.tf).
    autoscaling = "https://as.${local.cloud_region}.${var.cloud_api_domain}"
  }

  insecure = var.cloud_api_insecure_tls == "true"
}
