// Package sandbox builds and operates the Docker container that isolates
// the agent's shell and file-tool execution from the host.
//
// The package is intentionally narrow: it owns the container lifecycle
// inputs (image resolution, "docker run" argument construction, file
// injection) but does not know about agent tools. The cmd/odek wrapper
// composes these helpers with the tool registry — keeping the
// shellTool wiring out of this package preserves the
// "no agent tool internals" boundary.
//
// See docs/SANDBOXING.md for the user-facing security model.
package sandbox

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BackendStack21/odek/internal/pathutil"
)

// defaultDockerfile is the embedded fallback image definition; its FROM line
// is the digest-pinned reference ResolveImage returns when nothing else is
// configured.
//
//go:embed default.Dockerfile
var defaultDockerfile string

// DefaultImage is the fallback image reference used by ResolveImage: the
// FROM line of the embedded default.Dockerfile, so bumping that file (by
// Dependabot or by hand) is the only edit a new pin needs.
var DefaultImage = defaultImageFrom(defaultDockerfile)

// DockerfileName is the project-local Dockerfile name. Presence in the
// working directory triggers a cached image build via buildFromDockerfile.
const DockerfileName = "Dockerfile.odek"

// ForbiddenMountPrefixes lists host paths that volume mounts must never
// touch. A user could accidentally (or, in --task scenarios, be coaxed
// into) requesting one of these and undo the whole point of sandboxing.
// Mounts to these paths are dropped with a stderr warning.
var ForbiddenMountPrefixes = []string{
	"/", "/etc", "/proc", "/sys", "/boot", "/dev",
	"/var", "/run", "/root", "/home",
	"/var/run/docker.sock",
}

// Config is the resolved sandbox configuration for one agent run. All
// fields come from the merged config (files → env → CLI) — this struct
// has no notion of where values were sourced.
type Config struct {
	Image    string            // Docker image (e.g. "node:20-alpine"); empty triggers Dockerfile/default resolution
	Network  string            // "none" (default) | "bridge"; other values are rejected by BuildRunArgsChecked
	Readonly bool              // Mount the working directory read-only
	Memory   string            // Memory limit (e.g. "512m", "2g")
	CPUs     string            // CPU limit (e.g. "0.5", "2")
	User     string            // Container user (e.g. "1000:1000"); empty defaults to the invoking uid:gid (see BuildRunArgs)
	Env      map[string]string // Extra environment variables
	Volumes  []string          // Extra volume mounts (filtered against ForbiddenMountPrefixes)
	// PidsLimit is the container process limit as a decimal string. Empty
	// means DefaultPidsLimit; non-numeric, zero or negative values are
	// rejected by BuildRunArgsChecked with ErrInvalidPidsLimit.
	PidsLimit string
	// Networks lists existing user-defined Docker networks to attach the
	// container to (names, validated by NormalizeNetworks).
	Networks []string
	// ResolvedNetworks is the inspected form of Networks (full IDs); it is
	// filled by ResolveNetworks before the argument list is built.
	ResolvedNetworks []NetworkInfo
	// ComposeProject names a Docker Compose project whose networks are
	// attached (resolved by label, never by guessing "<project>_default").
	ComposeProject string
	// ProjectNetworks and ProjectComposeProject are the networks the project
	// config itself requested; they need operator approval.
	ProjectNetworks       []string
	ProjectComposeProject string
	// AllowedNetworkIDs, when set, limits attachment to these network IDs: a
	// sub-agent may attach only networks that still carry the IDs its
	// parent resolved.
	AllowedNetworkIDs []string
}

// ResolveImage determines the Docker image for a sandbox container.
// Resolution order:
//  1. cfg.Image is explicit → return it unchanged.
//  2. Dockerfile.odek exists in CWD → build (or reuse cached) image. The
//     caller is responsible for gating this on operator approval (see
//     cmd/odek/project_sandbox_approval.go) — the Dockerfile and its build
//     context are repo-controlled.
//  3. Otherwise → DefaultImage (digest-pinned, from default.Dockerfile).
func ResolveImage(cfg Config) (string, error) {
	if cfg.Image != "" {
		if err := validateImageName(cfg.Image); err != nil {
			return "", err
		}
		return cfg.Image, nil
	}
	if _, err := os.Stat(DockerfileName); err == nil {
		return buildFromDockerfile()
	}
	if DefaultImage == "" {
		return "", fmt.Errorf("sandbox: the embedded default.Dockerfile names no FROM image")
	}
	return DefaultImage, nil
}

// validateImageName rejects image references docker could read as an option
// (leading '-') and references carrying whitespace or control characters,
// which are never part of a valid image name.
func validateImageName(image string) error {
	if strings.HasPrefix(image, "-") {
		return fmt.Errorf("sandbox: invalid image %q: must not start with '-'", image)
	}
	for _, r := range image {
		if r <= ' ' || r == 0x7f {
			return fmt.Errorf("sandbox: invalid image %q: whitespace or control characters not allowed", image)
		}
	}
	return nil
}

// buildFromDockerfile builds (or reuses a cached) image from Dockerfile.odek.
// The tag is "odek-sandbox:<sha256[:12]>" so the cache key is content-addressed:
// changing the Dockerfile produces a new tag, identical content reuses the
// existing image instantly. Build output is piped to stderr so the user
// sees progress on first build.
//
// Callers must gate this behind operator approval before invoking it (see
// cmd/odek/project_sandbox_approval.go): Dockerfile.odek is repo-controlled,
// and docker build executes its RUN instructions outside the sandbox threat
// model with the entire working directory as build context.
func buildFromDockerfile() (string, error) {
	data, err := os.ReadFile(DockerfileName)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", DockerfileName, err)
	}
	hash := sha256.Sum256(data)
	tag := "odek-sandbox:" + hex.EncodeToString(hash[:12])

	// Image-existence probe, bounded so a stopped/starting daemon cannot
	// hang sandbox setup.
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, inspectErr := exec.CommandContext(inspectCtx, "docker", "image", "inspect", tag).CombinedOutput()
	inspectCancel()
	if inspectErr != nil {
		fmt.Fprintf(os.Stderr, "odek: building sandbox image from %s...\n", DockerfileName)
		build := exec.Command("docker", dockerBuildArgs(tag)...)
		build.Stderr = os.Stderr
		build.Stdout = os.Stderr
		if err := build.Run(); err != nil {
			return "", fmt.Errorf("docker build failed: %w", err)
		}
		fmt.Fprintf(os.Stderr, "odek: built image %s\n", tag)
	}
	return tag, nil
}

// dockerBuildArgs returns the "docker build" argument slice for the given
// tag. The build runs with --network=none by default: a repo-controlled
// Dockerfile.odek must not be able to exfiltrate build-context data (the
// entire working directory) or fetch attacker payloads during RUN steps.
// Operators who need networked builds (e.g. `RUN apk add …`) can opt in
// with ODEK_SANDBOX_BUILD_NETWORK=1 — an operator-only setting, since a
// project cannot set environment variables for the odek process.
func dockerBuildArgs(tag string) []string {
	args := []string{"build"}
	if os.Getenv("ODEK_SANDBOX_BUILD_NETWORK") != "1" {
		args = append(args, "--network=none")
	}
	return append(args, "-t", tag, "-f", DockerfileName, ".")
}

// BuildRunArgs returns the "docker run" argument slice for the given
// config — it does not execute Docker. Caller is expected to pass the
// already-resolved image (ResolveImage) so the same argument list can be
// regenerated for diagnostics without re-running the resolution.
//
// Security defaults applied unconditionally:
//
//	--rm, --detach, --cap-drop ALL, --security-opt no-new-privileges,
//	--init, --pids-limit, --tmpfs /tmp:noexec,nosuid, --network none (bridge only when explicitly
//	requested), and --user <invoking uid:gid> when no user is configured.
//
// Volume mounts are filtered against ForbiddenMountPrefixes. An invalid
// network mode, or attached networks that were not resolved, yield nil: the
// builder never downgrades or widens silently. Only ODEK_SANDBOX_NETWORK_LENIENT=1
// turns an invalid mode into "none" (with a warning). Prefer
// BuildRunArgsChecked, which reports the reason as an error.
func BuildRunArgs(cfg Config, containerName, workdir, image string) []string {
	pids, err := ParsePidsLimit(cfg.PidsLimit)
	if err != nil {
		pids = DefaultPidsLimit
	}
	args := []string{
		"run",
		"--rm",
		"--detach",
		"--name", containerName,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--init",
		"--pids-limit", strconv.Itoa(pids),
	}

	network, nerr := ValidateNetwork(cfg.Network)
	if nerr != nil {
		if os.Getenv(LenientNetworkEnv) != "1" {
			return nil
		}
		fmt.Fprintf(os.Stderr, "odek: WARNING: --sandbox-network %q is not allowed; %s=1 forces 'none'.\n", cfg.Network, LenientNetworkEnv)
		network = "none"
	}
	if len(cfg.Networks) > 0 && len(cfg.ResolvedNetworks) != len(cfg.Networks) {
		return nil
	}
	if len(cfg.ResolvedNetworks) > 0 && network == "none" {
		// Attached networks replace "none"; the rest connect after start.
		network = cfg.ResolvedNetworks[0].ID
	}
	args = append(args, "--network", network)

	volume := workdir + ":/workspace"
	if cfg.Readonly {
		volume += ":ro"
	}
	args = append(args, "-v", volume)
	args = append(args, "--tmpfs", "/tmp:noexec,nosuid")

	if cfg.Memory != "" {
		args = append(args, "--memory", cfg.Memory)
	}
	if cfg.CPUs != "" {
		args = append(args, "--cpus", cfg.CPUs)
	}

	// Run as the invoking user's uid:gid instead of the image default
	// (root). A root container user can chown/chmod the rw /workspace bind
	// mount and plant root-owned files on the host; mapping the host
	// identity keeps workspace writes owned by the real user. Platforms
	// without a numeric uid (Windows) keep the image default. The numeric
	// user has no passwd entry, so HOME points at the writable tmpfs /tmp
	// unless the config supplies one.
	user := cfg.User
	home := ""
	if user == "" {
		if uid, gid := os.Getuid(), os.Getgid(); uid >= 0 && gid >= 0 {
			user = fmt.Sprintf("%d:%d", uid, gid)
			if _, ok := cfg.Env["HOME"]; !ok {
				home = "/tmp"
			}
		}
	}
	if user != "" {
		args = append(args, "--user", user)
	}
	if home != "" {
		args = append(args, "-e", "HOME="+home)
	}

	for k, v := range cfg.Env {
		args = append(args, "-e", k+"="+v)
	}

	for _, vol := range cfg.Volumes {
		sanitized, ok := sanitizeVolumeMountWithReadonly(vol, workdir, cfg.Readonly)
		if !ok {
			continue
		}
		args = append(args, "-v", sanitized)
	}

	args = append(args, image, "sleep", "infinity")
	return args
}

// allowedVolumeOptions is the strict allowlist of Docker bind-mount options
// permitted on user-configured sandbox volumes. Mount propagation flags
// (shared, rshared, slave, rslave) and arbitrary flags are rejected.
var allowedVolumeOptions = map[string]bool{
	"ro":         true,
	"rw":         true,
	"cached":     true,
	"delegated":  true,
	"consistent": true,
	"z":          true,
	"Z":          true,
	"nocopy":     true,
}

// sanitizeVolumeMount validates and canonicalises a user-supplied docker -v
// string. It returns the canonical mount string and true if the mount is
// allowed, or an empty string and false if it should be dropped.
//
// Security rules:
//   - The host path must be absolute or a local path under workdir.
//   - Any ".." component is rejected.
//   - The resolved host path must be inside workdir.
//   - The resolved host path must not match ForbiddenMountPrefixes.
//   - Symlinks (including dangling or inaccessible ancestor symlinks) are rejected.
//   - Container destination (when present) must be absolute without "..", and
//     mount options must come from allowedVolumeOptions.
//
// The returned string uses the resolved absolute host path so Docker does not
// interpret a relative path relative to the daemon's working directory.
func sanitizeVolumeMount(vol, workdir string) (string, bool) {
	return sanitizeVolumeMountWithReadonly(vol, workdir, false)
}

func sanitizeVolumeMountWithReadonly(vol, workdir string, forceReadonly bool) (string, bool) {
	// Docker volume format: host[:container[:options]].
	parts := strings.Split(vol, ":")
	if len(parts) > 3 {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting malformed volume mount %q (too many colon-separated segments)\n", vol)
		return "", false
	}
	host := strings.TrimSpace(parts[0])
	if host == "" {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting malformed volume mount %q (empty host path)\n", vol)
		return "", false
	}

	// Reject paths with traversal attempts before resolving them.
	if hasDotDotComponent(host) {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (contains ..)\n", vol)
		return "", false
	}

	// Validate optional container destination and mount options.
	var dest string
	var opts []string
	if len(parts) >= 2 {
		dest = strings.TrimSpace(parts[1])
		hasDestDotDot := false
		for _, seg := range strings.Split(dest, "/") {
			if seg == ".." {
				hasDestDotDot = true
				break
			}
		}
		if dest == "" || !strings.HasPrefix(dest, "/") || hasDestDotDot {
			fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting malformed volume mount %q (container target must be an absolute path without ..)\n", vol)
			return "", false
		}
	}
	if len(parts) == 3 {
		rawOpts := strings.TrimSpace(parts[2])
		if rawOpts == "" {
			fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting malformed volume mount %q (empty mount options)\n", vol)
			return "", false
		}
		for _, opt := range strings.Split(rawOpts, ",") {
			opt = strings.TrimSpace(opt)
			if !allowedVolumeOptions[opt] {
				fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (disallowed mount option %q)\n", vol, opt)
				return "", false
			}
			opts = append(opts, opt)
		}
	}
	if forceReadonly {
		filtered := make([]string, 0, len(opts)+1)
		hasRO := false
		for _, opt := range opts {
			if opt == "rw" {
				continue
			}
			if opt == "ro" {
				hasRO = true
			}
			filtered = append(filtered, opt)
		}
		if !hasRO {
			filtered = append(filtered, "ro")
		}
		opts = filtered
	}

	// Resolve to an absolute path. Relative paths are interpreted relative to
	// the current working directory, which should be the project root.
	absHost := host
	if !filepath.IsAbs(absHost) {
		absHost = filepath.Join(workdir, absHost)
	}
	absHost = filepath.Clean(absHost)

	absWorkdir, err := filepath.Abs(workdir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (cannot resolve workdir: %v)\n", vol, err)
		return "", false
	}
	absWorkdir = filepath.Clean(absWorkdir)

	// The host path must stay inside the working directory.
	if !isPathUnder(absHost, absWorkdir) {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (host path %s is outside working directory %s)\n", vol, absHost, absWorkdir)
		return "", false
	}

	// Inspect every component under absWorkdir with Lstat so a symlink
	// (including a dangling symlink or one pointing into a root-only directory
	// that yields EACCES) or any non-ENOENT stat failure inside an accessible
	// working directory fails closed.
	_, workdirStatErr := os.Lstat(absWorkdir)
	if workdirStatErr == nil {
		if rel, relErr := filepath.Rel(absWorkdir, absHost); relErr == nil && rel != "." {
			cur := absWorkdir
			for _, comp := range strings.Split(rel, string(filepath.Separator)) {
				if comp == "" || comp == "." {
					continue
				}
				cur = filepath.Join(cur, comp)
				info, lerr := os.Lstat(cur)
				if lerr != nil {
					if os.IsNotExist(lerr) {
						break
					}
					fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (cannot stat %s: %v)\n", vol, cur, lerr)
					return "", false
				}
				if info.Mode()&os.ModeSymlink != 0 {
					fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (symlinks are not allowed)\n", vol)
					return "", false
				}
			}
		} else if info, lerr := os.Lstat(absHost); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (symlinks are not allowed)\n", vol)
				return "", false
			}
		} else if !os.IsNotExist(lerr) {
			fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (cannot stat %s: %v)\n", vol, absHost, lerr)
			return "", false
		}
	}

	// Resolve symlinks in the parent chain and re-check containment so an
	// intermediate symlinked directory cannot escape the working directory
	// (e.g. workdir/link -> /etc, requested as workdir/link/passwd: the final
	// component "passwd" is not itself a symlink, so the Lstat check above
	// passes, but the resolved path is outside workdir). Both sides are
	// resolved so platforms where the workdir contains symlinks (macOS
	// /var -> /private/var) compare canonical paths. When the parent does not
	// exist yet, ResolveDirSymlinks resolves the nearest existing ancestor
	// before appending the missing suffix, preserving the confinement check.
	resolvedHost := pathutil.ResolveDirSymlinks(absHost)
	if !pathutil.WithinRoot(absWorkdir, resolvedHost) {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (resolved host path %s escapes working directory %s)\n", vol, resolvedHost, absWorkdir)
		return "", false
	}

	// Reject forbidden host paths. Skip any forbidden prefix that the working
	// directory itself sits at or under: the confinement check above already
	// bounds the mount to the working directory, and the broad system roots
	// (/home, /root, /var, /run) are the normal parents of a project directory.
	// Without this exemption every legitimate in-workdir mount on a typical
	// Linux host (cwd under /home/<user>) would be rejected, while paths that
	// genuinely escape into a forbidden area are still caught — either by the
	// confinement check above or by a forbidden prefix the workdir is not under.
	//
	// Every comparison runs on both the raw and the symlink-resolved spelling
	// of the host path, the working directory and the prefix itself: on macOS
	// /etc and /var are symlinks into /private, so a resolved host path never
	// starts with the literal prefix, and a raw host path never starts with
	// the resolved one.
	if underForbiddenPrefix(absWorkdir, absHost, resolvedHost) {
		fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting forbidden volume mount %q (host path %s)\n", vol, resolvedHost)
		return "", false
	}

	// Rebuild the mount with the canonical absolute host path.
	if dest == "" {
		if len(opts) > 0 {
			// A bare host path without a container destination cannot carry
			// options in docker -v syntax; reject when readonly is forced.
			fmt.Fprintf(os.Stderr, "odek: WARNING: rejecting volume mount %q (missing container destination under readonly sandbox)\n", vol)
			return "", false
		}
		return absHost, true
	}
	if len(opts) > 0 {
		return absHost + ":" + dest + ":" + strings.Join(opts, ","), true
	}
	return absHost + ":" + dest, true
}

// underForbiddenPrefix reports whether the requested host path (raw or
// symlink-resolved) sits at or under a ForbiddenMountPrefixes entry (raw or
// symlink-resolved), unless the working directory itself sits at or under
// that entry in either spelling.
func underForbiddenPrefix(absWorkdir, absHost, resolvedHost string) bool {
	resolvedWorkdir := pathutil.ResolveDirSymlinks(absWorkdir)
	for _, forbidden := range ForbiddenMountPrefixes {
		prefixes := []string{forbidden}
		// The prefix itself may be a symlink (macOS: /etc -> /private/etc),
		// so it is fully evaluated, not only its parent chain.
		if r, err := filepath.EvalSymlinks(forbidden); err == nil && r != forbidden {
			prefixes = append(prefixes, r)
		} else if r := pathutil.ResolveDirSymlinks(forbidden); r != forbidden {
			prefixes = append(prefixes, r)
		}
		exempt := false
		for _, f := range prefixes {
			if pathAtOrUnder(absWorkdir, f) || pathAtOrUnder(resolvedWorkdir, f) {
				exempt = true
				break
			}
		}
		if exempt {
			continue
		}
		for _, f := range prefixes {
			if pathAtOrUnder(absHost, f) || pathAtOrUnder(resolvedHost, f) {
				return true
			}
		}
	}
	return false
}

// pathAtOrUnder reports whether p equals prefix or lies beneath it.
func pathAtOrUnder(p, prefix string) bool {
	if p == prefix {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	return strings.HasPrefix(p, prefix)
}

// hasDotDotComponent reports whether p contains a ".." path component after
// cleaning. It allows names that merely contain ".." as a substring (e.g.
// "foo..bar") but rejects any traversal attempt.
func hasDotDotComponent(p string) bool {
	clean := filepath.Clean(p)
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if part == ".." {
			return true
		}
	}
	return false
}

// isPathUnder reports whether path is inside root. Both paths must be clean
// absolute paths. A path equal to root is considered under root.
func isPathUnder(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	// Outside root means the first component is exactly "..", not merely a
	// name that begins with two dots.
	slash := filepath.ToSlash(rel)
	return slash != ".." && !strings.HasPrefix(slash, "../")
}

// InjectFiles copies each file under cwd into a running container via
// `docker cp`. Files inside cwd preserve their relative path; absolute
// paths outside cwd are placed by basename at /workspace/. Nested paths
// trigger an in-container `mkdir -p` for the parent so docker cp succeeds.
//
// Returns the number of files actually injected. Missing files are
// skipped with a stderr warning (not errors), since --ctx is best-effort.
// Returns an error only when Docker itself fails.
func InjectFiles(containerName string, files []string, cwd string) (int, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return 0, fmt.Errorf("resolve cwd: %w", err)
	}
	absCwd = filepath.Clean(absCwd)

	injected := 0
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}

		absPath := f
		if !filepath.IsAbs(absPath) {
			absPath = filepath.Join(absCwd, absPath)
		}
		absPath = filepath.Clean(absPath)

		// Use Lstat (not Stat) so symlinks are not followed. A symlink inside
		// cwd can point at arbitrary host files; following it would copy the
		// target into the container and bypass workspace confinement.
		info, err := os.Lstat(absPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "odek: warning: ctx file %q not found, skipping sandbox injection\n", f)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			fmt.Fprintf(os.Stderr, "odek: warning: ctx file %q is a symlink, skipping sandbox injection\n", f)
			continue
		}
		if info.IsDir() {
			fmt.Fprintf(os.Stderr, "odek: warning: ctx path %q is a directory, skipping sandbox injection\n", f)
			continue
		}

		// Lstat covers only the final component. A directory symlink inside
		// cwd that points elsewhere would otherwise let a lexically in-cwd
		// path name a file outside it, so resolve directory components first.
		if isPathUnder(absPath, absCwd) {
			resolvedCwd := pathutil.ResolveDirSymlinks(absCwd)
			if !isPathUnder(pathutil.ResolveDirSymlinks(absPath), resolvedCwd) {
				fmt.Fprintf(os.Stderr, "odek: warning: ctx file %q resolves outside the working directory, skipping sandbox injection\n", f)
				continue
			}
		}

		dest := filepath.Base(absPath)
		if isPathUnder(absPath, absCwd) {
			if rel, err := filepath.Rel(absCwd, absPath); err == nil {
				dest = rel
			}
		}

		// Containers are always Linux; flip to forward slashes for the
		// in-container path so Windows hosts producing "subdir\nested.txt"
		// still write to /workspace/subdir/nested.txt.
		destSlash := filepath.ToSlash(dest)
		if parent := filepath.ToSlash(filepath.Dir(destSlash)); parent != "." && parent != "/" {
			mkdir := exec.Command("docker", "exec", containerName,
				"mkdir", "-p", "/workspace/"+parent)
			if output, err := mkdir.CombinedOutput(); err != nil {
				return injected, fmt.Errorf("mkdir -p /workspace/%s: %w\n%s", parent, err, string(output))
			}
		}

		containerDest := fmt.Sprintf("%s:/workspace/%s", containerName, destSlash)
		cpCmd := exec.Command("docker", "cp", absPath, containerDest)
		if output, err := cpCmd.CombinedOutput(); err != nil {
			return injected, fmt.Errorf("docker cp %q: %w\n%s", f, err, string(output))
		}
		injected++
	}
	return injected, nil
}

// defaultImageFrom returns the image named by the first FROM line of a
// Dockerfile, or "" when there is none.
func defaultImageFrom(dockerfile string) string {
	for _, line := range strings.Split(dockerfile, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.EqualFold(f[0], "FROM") {
			return f[1]
		}
	}
	return ""
}
