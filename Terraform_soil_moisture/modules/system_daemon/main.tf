terraform {
  required_providers {
    fog = {
      source  = "saathvikk/fog"
      version = "0.1.0"
    }
  }
}

# 1. Edge Payload: Tracks the live upstream Gist and local disk state
resource "fog_remote_file" "python_script" {
  node_address = var.node_ip
  node_user    = var.node_user
  source_url   = var.script_url
  destination  = "/home/${var.node_user}/services/${var.service_name}.py"
  
  # Idempotent dependency resolution prior to file payload delivery
  dependencies = "sudo apt-get update && sudo apt-get install -y python3-pip && sudo pip3 install paho-mqtt RPi.GPIO --break-system-packages || sudo pip3 install paho-mqtt RPi.GPIO"
}

# 2. Daemon Controller: State-reconciled systemd unit
resource "fog_systemd_service" "daemon" {
  depends_on   = [fog_remote_file.python_script]
  
  node_address = var.node_ip
  node_user    = var.node_user
  service_name = var.service_name
  exec_start   = "/usr/bin/python3 /home/${var.node_user}/services/${var.service_name}.py"

  environment = {
    MQTT_BROKER = split(":", var.broker_url)[0]
    MQTT_PORT   = split(":", var.broker_url)[1]
    
    # CASCADING LINK: Injects the script's cryptographic hash into the daemon.
    # If the Gist updates, the file_hash changes. Terraform cascades this to the
    # systemd environment graph, forcing an in-place update and daemon restart.
    SCRIPT_HASH = fog_remote_file.python_script.file_hash 
  }
}
