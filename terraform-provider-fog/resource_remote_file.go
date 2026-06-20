package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.Resource = (*remoteFileResource)(nil)
var _ resource.ResourceWithModifyPlan = (*remoteFileResource)(nil)

type remoteFileResource struct { provider *fogProvider }

type remoteFileResourceModel struct {
	ID           types.String `tfsdk:"id"`
	NodeAddress  types.String `tfsdk:"node_address"`
	NodeUser     types.String `tfsdk:"node_user"`
	SourceURL    types.String `tfsdk:"source_url"`
	Destination  types.String `tfsdk:"destination"`
	Dependencies types.String `tfsdk:"dependencies"`
	FileHash     types.String `tfsdk:"file_hash"`
}

func (r *remoteFileResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_remote_file"
}

func (r *remoteFileResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"id":           schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"node_address": schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"node_user":    schema.StringAttribute{Optional: true},
			"source_url":   schema.StringAttribute{Required: true},
			"destination":  schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"dependencies": schema.StringAttribute{Optional: true},
			"file_hash":    schema.StringAttribute{Computed: true},
		},
	}
}

func (r *remoteFileResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil { r.provider = req.ProviderData.(*fogProvider) }
}

func (r *remoteFileResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan remoteFileResourceModel
	req.Plan.Get(ctx, &plan)

	client, err := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	if err != nil { resp.Diagnostics.AddError("SSH Error", err.Error()); return }
	defer client.Close()

	if !plan.Dependencies.IsNull() { sshExec(client, plan.Dependencies.ValueString()) }

	dest := plan.Destination.ValueString()
	sshExec(client, fmt.Sprintf("mkdir -p $(dirname %s)", dest))
	if _, stderr, err := sshExec(client, fmt.Sprintf("wget -qO %s %s", dest, plan.SourceURL.ValueString())); err != nil {
		resp.Diagnostics.AddError("Download Error", stderr)
		return
	}

	stdout, _, _ := sshExec(client, fmt.Sprintf("sha256sum %s | awk '{print $1}'", dest))
	plan.FileHash = types.StringValue(strings.TrimSpace(stdout))
	plan.ID = types.StringValue(fmt.Sprintf("%s::%s", plan.NodeAddress.ValueString(), dest))
	resp.State.Set(ctx, plan)
}

func (r *remoteFileResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state remoteFileResourceModel
	req.State.Get(ctx, &state)

	parts := strings.Split(state.ID.ValueString(), "::")
	if len(parts) != 2 { return }

	client, err := r.provider.getSSHClient(parts[0], state.NodeUser.ValueString())
	if err != nil { return }
	defer client.Close()

	stdout, _, _ := sshExec(client, fmt.Sprintf("sha256sum %s 2>/dev/null | awk '{print $1}' || echo '__MISSING__'", parts[1]))
	clean := strings.TrimSpace(stdout)

	if clean == "__MISSING__" || clean == "" {
		resp.State.RemoveResource(ctx)
		return
	}

	state.FileHash = types.StringValue(clean)
	resp.State.Set(ctx, state)
}

func (r *remoteFileResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan remoteFileResourceModel
	req.Plan.Get(ctx, &plan)

	client, err := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("SSH Error", err.Error())
		return
	}
	defer client.Close()

	if !plan.Dependencies.IsNull() {
		sshExec(client, plan.Dependencies.ValueString())
	}

	dest := plan.Destination.ValueString()
	sshExec(client, fmt.Sprintf("sudo mkdir -p $(dirname %s)", dest))

	// Added SUDO to ensure we can forcibly overwrite files even if their permissions were tampered with
	downloadCmd := fmt.Sprintf("sudo wget -qO %s %s", dest, plan.SourceURL.ValueString())
	if _, stderr, err := sshExec(client, downloadCmd); err != nil {
		resp.Diagnostics.AddError("Download Error", stderr)
		return
	}

	stdout, _, _ := sshExec(client, fmt.Sprintf("sha256sum %s | awk '{print $1}'", dest))
	
	plan.FileHash = types.StringValue(strings.TrimSpace(stdout))
	plan.ID = types.StringValue(fmt.Sprintf("%s::%s", plan.NodeAddress.ValueString(), dest))
	
	// This now correctly saves to the ACTUAL UpdateResponse state, not a copy!
	resp.State.Set(ctx, plan)
}

func (r *remoteFileResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state remoteFileResourceModel
	req.State.Get(ctx, &state)
	parts := strings.Split(state.ID.ValueString(), "::")
	if len(parts) == 2 {
		if client, _ := r.provider.getSSHClient(parts[0], state.NodeUser.ValueString()); client != nil {
			defer client.Close()
			sshExec(client, fmt.Sprintf("rm -f %s", parts[1]))
		}
	}
	resp.State.RemoveResource(ctx)
}

func (r *remoteFileResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { return }

	var plan remoteFileResourceModel
	req.Plan.Get(ctx, &plan)

	// Fetch live code from GitHub/Gist to ensure local edge node matches upstream!
	httpResp, err := http.Get(plan.SourceURL.ValueString())
	if err != nil { return }
	defer httpResp.Body.Close()

	bodyBytes, _ := io.ReadAll(httpResp.Body)
	sum := sha256.Sum256(bodyBytes)
	plan.FileHash = types.StringValue(hex.EncodeToString(sum[:]))
	resp.Plan.Set(ctx, &plan)
}
