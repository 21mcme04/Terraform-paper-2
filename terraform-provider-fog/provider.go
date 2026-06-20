package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time" // <- ADDED for timeout handling

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var _ provider.Provider = (*fogProvider)(nil)

func New() provider.Provider {
	return &fogProvider{}
}

type fogProvider struct {
	config providerConfig
}

type providerConfig struct {
	SSHUser       types.String `tfsdk:"ssh_user"`
	SSHPrivateKey types.String `tfsdk:"ssh_private_key"`
	SSHPort       types.Int64  `tfsdk:"ssh_port"`
}

func (p *fogProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "fog"
}

func (p *fogProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"ssh_user":        schema.StringAttribute{Optional: true},
			"ssh_private_key": schema.StringAttribute{Optional: true, Sensitive: true},
			"ssh_port":        schema.Int64Attribute{Optional: true},
		},
	}
}

func (p *fogProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config providerConfig
	diags := req.Config.Get(ctx, &config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() { return }
	p.config = config
	resp.ResourceData = p
	resp.DataSourceData = p
}

func (p *fogProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &systemdServiceResource{} },
		func() resource.Resource { return &remoteFileResource{} },
		func() resource.Resource { return &k3sNodeResource{} },
	}
}

func (p *fogProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		func() datasource.DataSource { return &remoteFileDataSource{} },
	}
}

// ---- SHARED SECURE SSH UTILITIES ----
func (p *fogProvider) getSSHClient(nodeAddress, nodeUserOverride string) (*ssh.Client, error) {
	user := p.config.SSHUser.ValueString()
	if nodeUserOverride != "" { user = nodeUserOverride }
	if user == "" { return nil, fmt.Errorf("ssh_user must be set") }

	port := p.config.SSHPort.ValueInt64()
	if port == 0 { port = 22 }

	key := p.config.SSHPrivateKey.ValueString()
	if key == "" { return nil, fmt.Errorf("ssh_private_key must be set") }

	signer, err := ssh.ParsePrivateKey([]byte(key))
	if err != nil { return nil, err }

	homeDir, err := os.UserHomeDir()
	if err != nil { return nil, err }

	knownHostsPath := filepath.Join(homeDir, ".ssh", "known_hosts")
	hostKeyCallback, err := knownhosts.New(knownHostsPath)
	if err != nil { return nil, err }

	// BUILLETPROOF FIX: Prevent infinite hangs on dropped edge networks
	config := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second, 
	}
	return ssh.Dial("tcp", fmt.Sprintf("%s:%d", nodeAddress, port), config)
}

func sshExec(client *ssh.Client, cmd string) (string, string, error) {
	session, err := client.NewSession()
	if err != nil { return "", "", err }
	defer session.Close()
	var stdout, stderr bytes.Buffer
	session.Stdout, session.Stderr = &stdout, &stderr
	err = session.Run(cmd)
	return stdout.String(), stderr.String(), err
}

func sshWriteFile(client *ssh.Client, path, content string) error {
	session, err := client.NewSession()
	if err != nil { return err }
	defer session.Close()
	session.Stdin = bytes.NewBufferString(content)
	return session.Run(fmt.Sprintf("sudo tee %s > /dev/null", path))
}
