package main

import (
	"context"
	"fmt"
	"strings"
	"time" // <- ADDED for robust polling

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.Resource = (*k3sNodeResource)(nil)
var _ resource.ResourceWithModifyPlan = (*k3sNodeResource)(nil)
var _ resource.ResourceWithImportState = (*k3sNodeResource)(nil)

type k3sNodeResource struct { provider *fogProvider }

type k3sNodeResourceModel struct {
	ID          types.String `tfsdk:"id"`
	NodeAddress types.String `tfsdk:"node_address"`
	NodeUser    types.String `tfsdk:"node_user"`
	Role        types.String `tfsdk:"role"`
	MasterIP    types.String `tfsdk:"master_ip"`
	TokenInput  types.String `tfsdk:"token_input"`  
	NodeToken   types.String `tfsdk:"node_token"`   
	State       types.String `tfsdk:"state"`
}

func (r *k3sNodeResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_k3s_node"
}

func (r *k3sNodeResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"id":           schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"node_address": schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"node_user":    schema.StringAttribute{Optional: true},
			"role":         schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			
			// BULLETPROOF FIX: If Master IP or Token changes, FORCE worker rebuild.
			"master_ip":    schema.StringAttribute{Optional: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"token_input":  schema.StringAttribute{Optional: true, Sensitive: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			
			"node_token":   schema.StringAttribute{Computed: true, Sensitive: true},
			"state":        schema.StringAttribute{Computed: true},
		},
	}
}

func (r *k3sNodeResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil { r.provider = req.ProviderData.(*fogProvider) }
}

func (r *k3sNodeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan k3sNodeResourceModel
	req.Plan.Get(ctx, &plan)

	client, err := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	if err != nil { resp.Diagnostics.AddError("SSH Error", err.Error()); return }
	defer client.Close()

	role := plan.Role.ValueString()
	var installCmd string

	if role == "master" {
		installCmd = "curl -sfL https://get.k3s.io | sh -"
	} else {
		installCmd = fmt.Sprintf("curl -sfL https://get.k3s.io | K3S_URL=https://%s:6443 K3S_TOKEN=%s sh -",
			plan.MasterIP.ValueString(), plan.TokenInput.ValueString())
	}

	if _, stderr, err := sshExec(client, installCmd); err != nil {
		resp.Diagnostics.AddError("K3s Install Error", stderr)
		return
	}

	if role == "master" {
		// BULLETPROOF FIX: Polling loop to guarantee token generation on slow edge nodes
		var tokenOut string
		for i := 0; i < 12; i++ { // Try for up to 60 seconds (12 * 5s)
			time.Sleep(5 * time.Second)
			out, _, err := sshExec(client, "sudo cat /var/lib/rancher/k3s/server/node-token 2>/dev/null")
			if err == nil && strings.TrimSpace(out) != "" {
				tokenOut = strings.TrimSpace(out)
				break
			}
		}
		
		if tokenOut == "" {
			resp.Diagnostics.AddError("Token Generation Timeout", "Master node failed to generate node-token within 60 seconds. K3s may have failed to start.")
			return
		}
		plan.NodeToken = types.StringValue(tokenOut)
	} else {
		plan.NodeToken = types.StringNull()
	}

	plan.State = types.StringValue("active")
	plan.ID = types.StringValue(fmt.Sprintf("%s::%s", plan.NodeAddress.ValueString(), role))
	resp.State.Set(ctx, plan)
}

func (r *k3sNodeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state k3sNodeResourceModel
	req.State.Get(ctx, &state)

	parts := strings.Split(state.ID.ValueString(), "::")
	if len(parts) != 2 { return }

	client, err := r.provider.getSSHClient(parts[0], state.NodeUser.ValueString())
	if err != nil { 
		resp.Diagnostics.AddWarning("SSH Timeout", "Node unreachable. Leaving in state for next retry.")
		return 
	}
	defer client.Close()

	daemonName := "k3s"
	if parts[1] == "worker" { daemonName = "k3s-agent" }

	checkCmd := fmt.Sprintf("if [ -f /usr/local/bin/%s ] && systemctl is-active --quiet %s; then echo 'active'; else echo 'missing'; fi", daemonName, daemonName)
	stdout, _, _ := sshExec(client, checkCmd)

	if strings.TrimSpace(stdout) == "missing" {
		resp.State.RemoveResource(ctx) 
		return
	}

	if parts[1] == "master" {
		tokenOut, _, _ := sshExec(client, "sudo cat /var/lib/rancher/k3s/server/node-token 2>/dev/null")
		state.NodeToken = types.StringValue(strings.TrimSpace(tokenOut))
	} else {
		state.NodeToken = types.StringNull()
	}

	state.State = types.StringValue("active")
	resp.State.Set(ctx, state)
}

func (r *k3sNodeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan k3sNodeResourceModel
	req.Plan.Get(ctx, &plan)

	client, err := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("SSH Error", err.Error())
		return
	}
	defer client.Close()

	role := plan.Role.ValueString()
	var installCmd string

	if role == "master" {
		installCmd = "curl -sfL https://get.k3s.io | sh -"
	} else {
		installCmd = fmt.Sprintf("curl -sfL https://get.k3s.io | K3S_URL=https://%s:6443 K3S_TOKEN=%s sh -",
			plan.MasterIP.ValueString(), plan.TokenInput.ValueString())
	}

	if _, stderr, err := sshExec(client, installCmd); err != nil {
		resp.Diagnostics.AddError("K3s Install Error", stderr)
		return
	}

	if role == "master" {
		var tokenOut string
		for i := 0; i < 12; i++ { 
			time.Sleep(5 * time.Second)
			out, _, err := sshExec(client, "sudo cat /var/lib/rancher/k3s/server/node-token 2>/dev/null")
			if err == nil && strings.TrimSpace(out) != "" {
				tokenOut = strings.TrimSpace(out)
				break
			}
		}
		if tokenOut == "" {
			resp.Diagnostics.AddError("Token Generation Timeout", "Failed to retrieve token")
			return
		}
		plan.NodeToken = types.StringValue(tokenOut)
	} else {
		plan.NodeToken = types.StringNull()
	}

	plan.State = types.StringValue("active")
	plan.ID = types.StringValue(fmt.Sprintf("%s::%s", plan.NodeAddress.ValueString(), role))
	
	// Explicitly setting the UpdateResponse state
	resp.State.Set(ctx, plan)
}

func (r *k3sNodeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state k3sNodeResourceModel
	req.State.Get(ctx, &state)

	client, _ := r.provider.getSSHClient(state.NodeAddress.ValueString(), state.NodeUser.ValueString())
	if client != nil {
		defer client.Close()
		script := "k3s-uninstall.sh"
		if state.Role.ValueString() == "worker" { script = "k3s-agent-uninstall.sh" }
		sshExec(client, fmt.Sprintf("if [ -f /usr/local/bin/%s ]; then /usr/local/bin/%s; fi", script, script))
	}
	resp.State.RemoveResource(ctx)
}

func (r *k3sNodeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { return }
	var plan k3sNodeResourceModel
	req.Plan.Get(ctx, &plan)
	plan.State = types.StringValue("active")
	resp.Plan.Set(ctx, &plan)
}

func (r *k3sNodeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
