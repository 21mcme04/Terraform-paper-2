package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ datasource.DataSource = (*remoteFileDataSource)(nil)

type remoteFileDataSource struct {
	provider *fogProvider
}

type remoteFileDataSourceModel struct {
	NodeAddress types.String `tfsdk:"node_address"`
	NodeUser    types.String `tfsdk:"node_user"`
	Path        types.String `tfsdk:"path"`
	Content     types.String `tfsdk:"content"`
}

func (d *remoteFileDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_remote_file"
}

func (d *remoteFileDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads the contents of a file on a remote fog node.",
		Attributes: map[string]schema.Attribute{
			"node_address": schema.StringAttribute{Required: true},
			"node_user":    schema.StringAttribute{Optional: true},
			"path":         schema.StringAttribute{Required: true},
			"content":      schema.StringAttribute{Computed: true, Sensitive: true},
		},
	}
}

func (d *remoteFileDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData != nil {
		d.provider = req.ProviderData.(*fogProvider)
	}
}

func (d *remoteFileDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config remoteFileDataSourceModel
	req.Config.Get(ctx, &config)

	client, err := d.provider.getSSHClient(config.NodeAddress.ValueString(), config.NodeUser.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("SSH Connection Error", err.Error())
		return
	}
	defer client.Close()

	// Securely read the file contents
	cmd := fmt.Sprintf("sudo cat %s 2>/dev/null", config.Path.ValueString())
	stdout, stderr, err := sshExec(client, cmd)
	if err != nil || stdout == "" {
		resp.Diagnostics.AddError("File Read Error", fmt.Sprintf("Could not read %s. Error: %s", config.Path.ValueString(), stderr))
		return
	}

	config.Content = types.StringValue(strings.TrimSpace(stdout))
	resp.State.Set(ctx, &config)
}
