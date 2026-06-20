package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"text/template"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.Resource = (*systemdServiceResource)(nil)
var _ resource.ResourceWithModifyPlan = (*systemdServiceResource)(nil)

type systemdServiceResource struct { provider *fogProvider }

type systemdServiceResourceModel struct {
	ID               types.String `tfsdk:"id"`
	NodeAddress      types.String `tfsdk:"node_address"`
	NodeUser         types.String `tfsdk:"node_user"`
	ServiceName      types.String `tfsdk:"service_name"`
	ExecStart        types.String `tfsdk:"exec_start"`
	Environment      types.Map    `tfsdk:"environment"`
	WorkingDirectory types.String `tfsdk:"working_directory"`
	UnitFileHash     types.String `tfsdk:"unit_file_hash"`
	ServiceState     types.String `tfsdk:"service_state"` // NEW: Telemetry check
}

func (r *systemdServiceResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_systemd_service"
}

func (r *systemdServiceResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"id":                schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"node_address":      schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"node_user":         schema.StringAttribute{Optional: true},
			"service_name":      schema.StringAttribute{Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"exec_start":        schema.StringAttribute{Required: true},
			"environment":       schema.MapAttribute{Optional: true, ElementType: types.StringType},
			"working_directory": schema.StringAttribute{Optional: true},
			"unit_file_hash":    schema.StringAttribute{Computed: true},
			"service_state":     schema.StringAttribute{Computed: true},
		},
	}
}

func (r *systemdServiceResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil { r.provider = req.ProviderData.(*fogProvider) }
}

const unitTemplate = `[Unit]
Description={{.ServiceName}}
[Service]
Type=simple
ExecStart={{.ExecStart}}
{{- if .WorkingDirectory }}
WorkingDirectory={{.WorkingDirectory}}
{{- end }}
{{- range .Environment }}
Environment={{.}}
{{- end }}
Restart=on-failure
[Install]
WantedBy=multi-user.target
`

func renderUnitFile(svc, exec, dir string, envMap map[string]string) (string, string) {
	var envList []string
	for k, v := range envMap { envList = append(envList, fmt.Sprintf("%s=%s", k, v)) }
	sort.Strings(envList)

	tmpl, _ := template.New("unit").Parse(unitTemplate)
	var buf bytes.Buffer
	tmpl.Execute(&buf, struct {
		ServiceName, ExecStart, WorkingDirectory string
		Environment                              []string
	}{svc, exec, dir, envList})
	
	content := buf.String()
	sum := sha256.Sum256([]byte(content))
	return content, hex.EncodeToString(sum[:])
}

func (r *systemdServiceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan systemdServiceResourceModel
	req.Plan.Get(ctx, &plan)

	env := make(map[string]string)
	if !plan.Environment.IsNull() && !plan.Environment.IsUnknown() {
		plan.Environment.ElementsAs(ctx, &env, false)
	}

	content, hash := renderUnitFile(plan.ServiceName.ValueString(), plan.ExecStart.ValueString(), plan.WorkingDirectory.ValueString(), env)

	client, err := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	if err != nil { resp.Diagnostics.AddError("SSH Error", err.Error()); return }
	defer client.Close()

	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", plan.ServiceName.ValueString())
	sshWriteFile(client, unitPath, content)
	sshExec(client, "sudo systemctl daemon-reload")
	sshExec(client, fmt.Sprintf("sudo systemctl enable --now %s", plan.ServiceName.ValueString()))

	plan.UnitFileHash = types.StringValue(hash)
	plan.ServiceState = types.StringValue("active")
	plan.ID = types.StringValue(fmt.Sprintf("%s::%s", plan.NodeAddress.ValueString(), plan.ServiceName.ValueString()))
	resp.State.Set(ctx, plan)
}

func (r *systemdServiceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state systemdServiceResourceModel
	req.State.Get(ctx, &state)

	parts := strings.Split(state.ID.ValueString(), "::")
	if len(parts) != 2 { return }

	client, err := r.provider.getSSHClient(parts[0], state.NodeUser.ValueString())
	if err != nil { return }
	defer client.Close()

	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", parts[1])
	stdout, _, _ := sshExec(client, fmt.Sprintf("sudo cat %s 2>/dev/null || echo '__FILE_MISSING__'", unitPath))
	
	if strings.TrimSpace(stdout) == "__FILE_MISSING__" {
		resp.State.RemoveResource(ctx)
		return
	}

	sum := sha256.Sum256([]byte(stdout))
	state.UnitFileHash = types.StringValue(hex.EncodeToString(sum[:]))

	// Read runtime daemon state
	statusOut, _, _ := sshExec(client, fmt.Sprintf("systemctl is-active %s || echo 'inactive'", parts[1]))
	state.ServiceState = types.StringValue(strings.TrimSpace(statusOut))

	resp.State.Set(ctx, state)
}

func (r *systemdServiceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state systemdServiceResourceModel
	req.State.Get(ctx, &state)

	var plan systemdServiceResourceModel
	req.Plan.Get(ctx, &plan)
	plan.ID = state.ID

	env := make(map[string]string)
	if !plan.Environment.IsNull() && !plan.Environment.IsUnknown() { plan.Environment.ElementsAs(ctx, &env, false) }

	content, hash := renderUnitFile(plan.ServiceName.ValueString(), plan.ExecStart.ValueString(), plan.WorkingDirectory.ValueString(), env)
	client, _ := r.provider.getSSHClient(plan.NodeAddress.ValueString(), plan.NodeUser.ValueString())
	defer client.Close()

	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", plan.ServiceName.ValueString())
	sshWriteFile(client, unitPath, content)
	sshExec(client, "sudo systemctl daemon-reload")
	sshExec(client, fmt.Sprintf("sudo systemctl restart %s", plan.ServiceName.ValueString()))

	plan.UnitFileHash = types.StringValue(hash)
	plan.ServiceState = types.StringValue("active")
	resp.State.Set(ctx, plan)
}

func (r *systemdServiceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state systemdServiceResourceModel
	req.State.Get(ctx, &state)

	parts := strings.Split(state.ID.ValueString(), "::")
	if len(parts) == 2 {
		if client, _ := r.provider.getSSHClient(parts[0], state.NodeUser.ValueString()); client != nil {
			defer client.Close()
			sshExec(client, fmt.Sprintf("sudo systemctl stop %s || true", parts[1]))
			sshExec(client, fmt.Sprintf("sudo systemctl disable %s || true", parts[1]))
			sshExec(client, fmt.Sprintf("sudo rm -f /etc/systemd/system/%s.service", parts[1]))
			sshExec(client, "sudo systemctl daemon-reload")
		}
	}
	resp.State.RemoveResource(ctx)
}

func (r *systemdServiceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { return }

	var plan systemdServiceResourceModel
	req.Plan.Get(ctx, &plan)

	env := make(map[string]string)
	if !plan.Environment.IsNull() && !plan.Environment.IsUnknown() { plan.Environment.ElementsAs(ctx, &env, false) }
	
	_, expectedHash := renderUnitFile(plan.ServiceName.ValueString(), plan.ExecStart.ValueString(), plan.WorkingDirectory.ValueString(), env)
	plan.UnitFileHash = types.StringValue(expectedHash)
	
	// Force the plan to require the daemon to be 'active'. If it crashed, this triggers a restart update.
	plan.ServiceState = types.StringValue("active") 
	resp.Plan.Set(ctx, &plan)
}
