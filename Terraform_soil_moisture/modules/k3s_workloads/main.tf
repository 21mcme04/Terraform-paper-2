terraform {
  required_providers {
    http = {
      source  = "hashicorp/http"
      version = "~> 3.4"
    }
  }
}

# 1. Declarative Drift Detection
# Terraform fetches the live file from GitHub during the Plan phase.
data "http" "manifest_raw" {
  url = var.manifest_url
}

# 2. Deferred Execution Bridge
resource "terraform_data" "deploy_k3s_stack" {
  # We store the config path so the destroy provisioner can access it later
  input = var.kubeconfig_path 

  # CASCADING LINK: If you update the YAML in your Gist, the HTTP body changes.
  # This mathematically forces Terraform to trigger a replacement (update)!
  triggers_replace = [
    data.http.manifest_raw.response_body,
    var.manifest_url
  ]

  # Because Kubernetes 'apply' is inherently declarative, wrapping it in an
  # imperative local-exec is perfectly acceptable and bypasses the DAG boundary.
  provisioner "local-exec" {
    command = "export KUBECONFIG=${var.kubeconfig_path} && kubectl apply -f ${var.manifest_url}"
  }

  # Safe Stateful Cleanup: Filters out PVCs before deletion!
  provisioner "local-exec" {
    when    = destroy
    command = "export KUBECONFIG=${self.input} && kubectl get -f ${self.triggers_replace[1]} -o name | grep -v 'persistentvolumeclaim' | xargs -r kubectl delete --ignore-not-found=true"
  }
}
