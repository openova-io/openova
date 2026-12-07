# Bootstrap unit provisioner-access (CLD-176): provider versions and the
# provider configuration.
#
# The provisioning engine applies this unit right after the bootstrap module
# (pack.yaml, spec.bootstrapUnits), in its own folder and with its own state,
# tofu-state/provisioner-access/terraform.tfstate of the deployment's folder.
# The unit never declares a back end: the engine keeps the state on its disk
# and the hand-over moves it (SOV-437).
#
# The provider is configured as the bootstrap module's (../../versions.tf):
# every service endpoint is https://<service>.<cloud region>.<cloud_api_domain>,
# the cloud region of var.regions; the unit calls only the identity and the
# network services.
terraform {
  required_version = ">= 1.6.0"

  required_providers {
    huaweicloud = {
      source  = "huaweicloud/huaweicloud"
      version = "~> 1.65"
    }
  }
}

provider "huaweicloud" {
  region     = var.regions[0].cloud_region
  access_key = var.huawei_access_key
  secret_key = var.huawei_secret_key
  project_id = var.huawei_project_id

  endpoints = {
    iam = "https://iam.${var.regions[0].cloud_region}.${var.cloud_api_domain}"
    vpc = "https://vpc.${var.regions[0].cloud_region}.${var.cloud_api_domain}"
  }

  insecure = var.cloud_api_insecure_tls == "true"
}
