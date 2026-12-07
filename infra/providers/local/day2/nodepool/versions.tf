# Unit module nodepool of the local provider pack (contract C6, section Unit
# module contract, docs/contracts/c6-crossplane-conventions.md). The Workspace
# that runs it, which the Composition nodepool-native makes of a NodePool
# (clusters/_template/providers/local/compositions/nodepool-native.yaml),
# gives the state: no back end.

terraform {
  required_version = ">= 1.8.0"

  required_providers {
    docker = {
      source  = "kreuzwerker/docker"
      version = "~> 3.9"
    }
  }
}

provider "docker" {
  host = var.runner_socket
}
