package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/sandbox"
)

// errSandboxConfig marks a sandbox failure caused by configuration (as
// opposed to Docker being unavailable). It must never degrade to unsandboxed
// host execution.
var errSandboxConfig = errors.New("sandbox configuration error")

// setupSandboxFn is the sandbox starter used by ensureSandbox; tests replace
// it to inject setup outcomes.
var setupSandboxFn = setupSandbox

// sandboxPostureLine renders the one-line startup summary of the effective
// sandbox posture from validated values.
func sandboxPostureLine(cfg sandboxConfig, image string) string {
	network, err := sandbox.ValidateNetwork(cfg.Network)
	if err != nil {
		network = "none"
	}
	pids, err := sandbox.ParsePidsLimit(cfg.PidsLimit)
	if err != nil {
		pids = sandbox.DefaultPidsLimit
	}
	// Attached networks replace "none", so the line names what the
	// container actually has.
	if len(cfg.Networks) > 0 || len(cfg.ResolvedNetworks) > 0 {
		if network == "bridge" {
			network = "bridge+attached"
		} else {
			network = "attached"
		}
	}
	line := fmt.Sprintf("odek: sandbox network=%s pids=%d image=%s", network, pids, danger.SanitizeInline(image))
	if len(cfg.Networks) > 0 {
		line += " networks=" + danger.SanitizeInline(strings.Join(cfg.Networks, ","))
	}
	return line
}

// sandboxPostureView reports the effective sandbox network, pids limit and
// image for config_view and the diagnostics surface.
func sandboxPostureView(resolved config.ResolvedConfig) map[string]any {
	network, err := sandbox.ValidateNetwork(resolved.SandboxNetwork)
	if err != nil {
		network = resolved.SandboxNetwork
	}
	pids, err := sandbox.ParsePidsLimit(resolved.SandboxPidsLimit)
	if err != nil {
		pids = sandbox.DefaultPidsLimit
	}
	return map[string]any{"network": network, "pids_limit": pids, "image": resolved.SandboxImage}
}

// sandboxConfigFromResolved builds the container settings for one run from
// the merged configuration. Every surface (run, continue, repl, serve,
// sub-agents, mcp) starts its sandbox from this single mapping.
func sandboxConfigFromResolved(resolved config.ResolvedConfig) sandboxConfig {
	return sandboxConfig{
		Image:          resolved.SandboxImage,
		Network:        resolved.SandboxNetwork,
		Readonly:       resolved.SandboxReadonly,
		Memory:         resolved.SandboxMemory,
		CPUs:           resolved.SandboxCPUs,
		PidsLimit:      resolved.SandboxPidsLimit,
		Networks:       resolved.SandboxNetworks,
		ComposeProject: resolved.SandboxComposeProject,
		// The project's own request, which the approval gate covers.
		ProjectNetworks:       projectNetworkRequest(resolved.ProjectSandboxOverride),
		ProjectComposeProject: projectComposeRequest(resolved.ProjectSandboxOverride),
		AllowedNetworkIDs:     resolved.SandboxAllowedNetworkIDs,
		User:                  resolved.SandboxUser,
		Env:                   resolved.SandboxEnv,
		Volumes:               resolved.SandboxVolumes,
	}
}

// dockerReachable reports whether the Docker daemon answers. It is a
// variable so tests can decide the outcome without a daemon.
var dockerReachable = func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Run() == nil
}

// sandboxStartError classifies a failure to resolve the image or start the
// container. When the daemon answers, the failure came from the
// configuration (image, limits, user, networks), so it is marked as a
// configuration error and never falls back to host execution; only an
// unreachable daemon keeps the error as "Docker unavailable".
func sandboxStartError(err error) error {
	if errors.Is(err, errSandboxConfig) || !dockerReachable() {
		return err
	}
	return fmt.Errorf("%w: %w", errSandboxConfig, err)
}

// sandboxImagePresent reports whether image is in the local image store.
var sandboxImagePresent = func(image string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image).Run() == nil
}

// sandboxPullImage pulls image; the pull output is not shown.
var sandboxPullImage = func(image string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "pull", "--quiet", image).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w (%s)", err, strings.TrimSpace(danger.SanitizeInline(string(out))))
	}
	return nil
}

// ensureSandboxImage pulls the image when it is not cached. A failed pull
// (offline machine, registry outage) is a reachability problem, not a
// configuration error, so it is returned unmarked and implicit mode keeps
// its loud fallback; once the image is local, a docker run failure can only
// come from the configuration.
func ensureSandboxImage(image string) error {
	if sandboxImagePresent(image) {
		return nil
	}
	if err := sandboxPullImage(image); err != nil {
		return fmt.Errorf("cannot pull sandbox image %s: %w", danger.SanitizeInline(image), err)
	}
	return nil
}

// projectNetworkRequest returns the network names the project config itself
// requested.
func projectNetworkRequest(o config.ProjectSandboxOverride) []string {
	if !o.HasNetworks {
		return nil
	}
	return o.Networks
}

// projectComposeRequest returns the Compose project the project config
// itself requested.
func projectComposeRequest(o config.ProjectSandboxOverride) string {
	if !o.HasComposeProject {
		return ""
	}
	return o.ComposeProject
}

// sandboxSetupError marks an agent that could not be built because its
// sandbox did not start, so an interactive surface can tell the operator
// what the choices are.
type sandboxSetupError struct{ err error }

func (e *sandboxSetupError) Error() string { return "sandbox: " + e.err.Error() }
func (e *sandboxSetupError) Unwrap() error { return e.err }
