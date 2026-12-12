# Unit module waf of the Huawei provider pack (contract C6, section Unit
# module contract, docs/contracts/c6-crossplane-conventions.md): the cloud's
# native web application firewall in front of one region's gateway load
# balancer (ADR-0038, WF5, implementation waf-native). The Workspace that runs
# it gives the state: no back end. Its plain form is ../../workspaces/waf.yaml;
# the Composition waf-native that makes it of a WebApplicationFirewall is
# written by NET-257.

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
# the same in every entry of var.regions. The unit calls the identity, the
# network, the compute (to read the edge nodes), the load balancer and the
# firewall services, and no other: the provider's default endpoint of a service
# is on the public cloud, which a private installation of the cloud cannot
# reach.
provider "huaweicloud" {
  region     = local.cloud_region
  access_key = var.huawei_access_key
  secret_key = var.huawei_secret_key
  project_id = var.huawei_project_id

  endpoints = {
    iam = "https://iam.${local.cloud_region}.${var.cloud_api_domain}"
    vpc = "https://vpc.${local.cloud_region}.${var.cloud_api_domain}"
    ecs = "https://ecs.${local.cloud_region}.${var.cloud_api_domain}"
    elb = "https://elb.${local.cloud_region}.${var.cloud_api_domain}"
    waf = "https://waf.${local.cloud_region}.${var.cloud_api_domain}"
  }

  insecure = var.cloud_api_insecure_tls == "true"
}
