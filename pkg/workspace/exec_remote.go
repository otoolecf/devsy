package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"al.essio.dev/pkg/shellescape"
	"github.com/devsy-org/devsy/pkg/client"
	"github.com/devsy-org/devsy/pkg/config"
	devcconfig "github.com/devsy-org/devsy/pkg/devcontainer/config"
	"github.com/devsy-org/devsy/pkg/provider"
	devssh "github.com/devsy-org/devsy/pkg/ssh"
	"github.com/devsy-org/devsy/pkg/tunnel"
	"golang.org/x/crypto/ssh"
)

type remoteContainerRunFunc func(
	ctx context.Context,
	user, command string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error

// RemoteRuntime executes inside a machine-provider workspace through Devsy's
// existing host-to-container tunnel.
type RemoteRuntime struct {
	client client.WorkspaceClient
	run    remoteContainerRunFunc
}

func NewRemoteRuntime(
	devsyConfig *config.Config,
	workspaceClient client.WorkspaceClient,
) *RemoteRuntime {
	runtime := &RemoteRuntime{client: workspaceClient}
	runtime.run = func(
		ctx context.Context,
		user, command string,
		stdin io.Reader,
		stdout, stderr io.Writer,
	) error {
		return tunnel.NewContainerTunnel(workspaceClient).RunWithOptions(
			ctx,
			func(ctx context.Context, containerClient *ssh.Client) error {
				return devssh.Run(ctx, devssh.RunOptions{
					Client: containerClient, Command: command, Stdin: stdin,
					Stdout: stdout, Stderr: stderr,
				})
			},
			tunnel.ContainerTunnelRunOptions{
				Config: devsyConfig,
				User:   user,
			},
		)
	}
	return runtime
}

func (r *RemoteRuntime) Command() string       { return "" }
func (r *RemoteRuntime) Environment() []string { return nil }

func (r *RemoteRuntime) FindRunning(
	ctx context.Context,
	workspaceID string,
	_ []string,
) (*devcconfig.ContainerDetails, error) {
	status, err := r.client.Status(ctx, client.StatusOptions{ContainerStatus: true})
	if err != nil {
		return nil, fmt.Errorf("find remote container: %w", err)
	}
	if status != client.StatusRunning {
		return nil, fmt.Errorf(
			"remote container for workspace %q is not running (status: %s)",
			workspaceID, status,
		)
	}
	workspace := r.client.WorkspaceConfig()
	if workspace != nil {
		result, loadErr := provider.LoadWorkspaceResult(workspace.Context, workspace.ID)
		if loadErr == nil && result != nil && result.ContainerDetails != nil {
			return result.ContainerDetails, nil
		}
	}
	return &devcconfig.ContainerDetails{
		ID: workspaceID,
		State: devcconfig.ContainerDetailsState{
			Status: devcconfig.ContainerStatusRunning,
		},
	}, nil
}

func (r *RemoteRuntime) Exec(ctx context.Context, req ExecRequest) (int, error) {
	stdout := req.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := req.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	err := r.run(ctx, req.Target.User, buildRemoteExecCommand(req), req.Stdin, stdout, stderr)
	if err == nil {
		return 0, nil
	}
	var exitErr *devssh.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode, nil
	}
	return -1, fmt.Errorf("exec in remote workspace container: %w", err)
}

func (r *RemoteRuntime) ProbeEnv(
	ctx context.Context,
	target ContainerTarget,
	probe string,
) map[string]string {
	userEnvProbe, err := devcconfig.NewUserEnvProbe(probe)
	if err != nil {
		userEnvProbe = devcconfig.DefaultUserEnvProbe
	}
	if userEnvProbe == devcconfig.NoneProbe {
		return map[string]string{}
	}

	var stdout bytes.Buffer
	command := shellescape.QuoteCommand(
		[]string{"sh", probeShellFlag(userEnvProbe), "cat /proc/self/environ"},
	)
	if err := r.run(ctx, target.User, command, nil, &stdout, io.Discard); err == nil {
		return parseEnvOutput(stdout.Bytes(), 0)
	}
	stdout.Reset()
	command = shellescape.QuoteCommand([]string{"sh", probeShellFlag(userEnvProbe), "printenv"})
	if err := r.run(ctx, target.User, command, nil, &stdout, io.Discard); err != nil {
		return map[string]string{}
	}
	return parseEnvOutput(stdout.Bytes(), '\n')
}

func buildRemoteExecCommand(req ExecRequest) string {
	argv := make([]string, 0, len(req.Env)+len(req.Argv)+1)
	if len(req.Env) > 0 {
		argv = append(argv, "env")
		keys := make([]string, 0, len(req.Env))
		for key := range req.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			argv = append(argv, key+"="+req.Env[key])
		}
	}
	argv = append(argv, req.Argv...)
	command := shellescape.QuoteCommand(argv)
	if req.Workdir != "" {
		command = "cd " + shellescape.Quote(req.Workdir) + " && exec " + command
	}
	return command
}
