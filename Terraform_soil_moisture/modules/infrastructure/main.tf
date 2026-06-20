terraform {
  required_providers {
    fog = {
      source  = "saathvikk/fog"
      version = "0.1.0"
    }
    local = {
      source  = "hashicorp/local"
      version = "~> 2.0"
    }
  }
}

# 1. Base Layer: The Master Node
resource "fog_k3s_node" "master" {
  node_address = var.master_node.ip
  node_user    = var.master_node.user
  role         = "master"
}

# 2. Declarative Config Extraction: Read via SSH, manipulate locally
data "fog_remote_file" "kubeconfig_raw" {
  depends_on   = [fog_k3s_node.master]
  node_address = var.master_node.ip
  node_user    = var.master_node.user
  path         = "/etc/rancher/k3s/k3s.yaml"
}

resource "local_sensitive_file" "kubeconfig" {
  content  = replace(data.fog_remote_file.kubeconfig_raw.content, "127.0.0.1", var.master_node.ip)
  filename = "${path.root}/kubeconfig.yaml"
}

# 3. Cascading Workers: Directly linked to the Master's token graph
resource "fog_k3s_node" "workers" {
  for_each = var.worker_nodes

  node_address = each.value.ip
  node_user    = each.value.user
  role         = "worker"
  master_ip    = var.master_node.ip
  
  # CASCADING LINK: If the master token changes, workers are forced to replace.
  token_input  = fog_k3s_node.master.node_token 
}
