package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"wisp/internal/agentstatus"
	"wisp/internal/cli"
	"wisp/internal/docker"
	"wisp/internal/lock"
	"wisp/internal/process"
	"wisp/internal/runtimeassets"
)

func (a *App) run(ctx context.Context, request cli.RunRequest) (status int, resultErr error) {
	a.recordStartupTiming("host.run.start")
	plan, err := PlanRun(ctx, request, a.planOptions())
	if err != nil {
		return 1, err
	}
	// Scope host subprocess environments to this run without changing the App
	// used by other commands. Passthrough values belong only in the override.
	scoped := *a
	scoped.deps.Environment = withoutPassthrough(a.deps.Environment, plan.SandboxEnvironment)
	scoped.docker = docker.NewClientWithEnvironment(a.deps.Runner, scoped.deps.Environment)
	a = &scoped
	a.recordStartupTiming("host.plan.ready")
	childEnvironment := a.childEnvironment
	redact := func(err error) error {
		return a.redact(err, plan.Environment, plan.SandboxEnvironment)
	}
	for _, warning := range plan.Warnings {
		fmt.Fprintf(a.deps.Stderr, "warning: %s\n", warning)
	}

	runtimeRoot, err := lock.RuntimeRoot(a.env.XDGRuntimeDir, a.env.TempDir, plan.UID)
	if err != nil {
		return 1, err
	}
	projectLock, err := lock.Try(runtimeRoot, plan.Project.LockKey(plan.UID))
	if errors.Is(err, lock.ErrContended) {
		return 1, fmt.Errorf("a Wisp sandbox for %q is already launching or running", plan.Project.RequestedDir)
	}
	if err != nil {
		return 1, fmt.Errorf("acquire project lock: %w", err)
	}
	defer func() {
		if closeErr := projectLock.Close(); closeErr != nil {
			status, resultErr = cleanupResult(status, resultErr, fmt.Errorf("release project lock: %w", closeErr), a.deps.Stderr)
		}
	}()
	agentDataMounts, err := prepareAgentDataMounts(plan.AgentDataRoot, plan.Project.Hash, plan.UID, plan.AgentKey, plan.SharedPiProfile)
	if err != nil {
		return 1, err
	}
	if plan.AgentDataMountIndex < 0 || plan.AgentDataMountIndex > len(plan.Mounts) {
		return 1, fmt.Errorf("invalid agent data mount index")
	}
	sandboxMounts := make([]docker.Mount, 0, len(plan.Mounts)+len(agentDataMounts))
	sandboxMounts = append(sandboxMounts, plan.Mounts[:plan.AgentDataMountIndex]...)
	sandboxMounts = append(sandboxMounts, agentDataMounts...)
	sandboxMounts = append(sandboxMounts, plan.Mounts[plan.AgentDataMountIndex:]...)
	checkedMounts := append([]docker.Mount(nil), sandboxMounts...)
	if plan.LinkedWorktree != nil {
		checkedMounts = append(checkedMounts, docker.Mount{Source: plan.LinkedWorktree.commonDir})
	}
	// A run with no actions must not be able to reach another run's socket
	// through a broad workspace or extra mount of Wisp's runtime directory.
	if err := checkActionMounts(plan.ActionConfigPath, checkedMounts, runtimeRoot); err != nil {
		return 1, err
	}
	registration, err := agentstatus.Register(runtimeRoot, agentstatus.Metadata{
		Repo: plan.Project.RootDir, SandboxName: plan.Project.ContainerName,
		ProjectHash: plan.Project.Hash, ComposeProject: plan.Project.ComposeProject, UID: plan.UID,
		HostPID: os.Getpid(), Agent: plan.AgentKey,
	})
	if err != nil {
		return 1, fmt.Errorf("register agent: %w", err)
	}
	defer func() {
		status, resultErr = cleanupResult(status, resultErr, registration.Cleanup(), a.deps.Stderr)
	}()
	statusMount, err := docker.Bind(registration.StatusDir, agentstatus.MountTarget, false)
	if err != nil {
		return 1, err
	}
	sandboxMounts = append(sandboxMounts, statusMount)
	plan.Environment["WISP_RUN_ID"] = registration.RunID

	assetRoot, err := runtimeassets.Materialize(a.deps.RuntimeAssets, runtimeassets.Environment{XDGCacheHome: a.env.XDGCacheHome, Home: a.env.Home})
	if err != nil {
		return 1, err
	}
	piJITICacheRoot := ""
	if plan.AgentKey == "pi" {
		profileIdentity := plan.PiProfilePath
		if profileIdentity == "" {
			profileIdentity = "project:" + plan.Project.Hash
		}
		cacheBase := filepath.Dir(filepath.Dir(assetRoot))
		cacheMount, cacheErr := preparePiJITICacheMount(cacheBase, profileIdentity, plan.UID)
		if cacheErr != nil {
			return 1, cacheErr
		}
		sandboxMounts = append(sandboxMounts, cacheMount)
		piJITICacheRoot = cacheMount.Source
		a.recordStartupTiming("host.pi_jiti_cache.ready")
	}
	var brokerConfigSnapshot []byte
	if plan.AWSEnabled {
		brokerConfigSnapshot = plan.ConfigSnapshot
	}
	var actionDir string
	files, err := docker.CreateInvocationFiles(runtimeRoot, brokerConfigSnapshot, func(invocationDir, snapshot string) (docker.Override, error) {
		gitMounts, gitErr := plan.LinkedWorktree.mounts(invocationDir)
		if gitErr != nil {
			return docker.Override{}, gitErr
		}
		var credentials []docker.Mount
		if plan.AWSEnabled {
			credentials, err = docker.CredentialsMounts(snapshot, plan.AWSConfigPath, plan.AWSCredentialsPath, plan.AWSSSOCachePath)
			if err != nil {
				return docker.Override{}, err
			}
		}
		mounts := append(sandboxMounts, gitMounts...)
		if len(plan.Actions) != 0 {
			actionDir = filepath.Join(invocationDir, "actions")
			if _, err := actionSocketPath(actionDir); err != nil {
				return docker.Override{}, err
			}
			if err := os.Mkdir(actionDir, 0700); err != nil {
				return docker.Override{}, err
			}
			if err := os.WriteFile(filepath.Join(actionDir, "wisp-action"), []byte(actionClient), 0500); err != nil {
				return docker.Override{}, err
			}
			actionMount, err := docker.Bind(actionDir, actionMountTarget, true)
			if err != nil {
				return docker.Override{}, err
			}
			mounts = append(mounts, actionMount)
		}
		return docker.NewRunOverride(plan.Command, credentials, mounts, plan.SandboxEnvironment)
	})
	if err != nil {
		return 1, err
	}
	defer func() {
		status, resultErr = cleanupResult(status, resultErr, files.Cleanup(), a.deps.Stderr)
	}()

	a.recordStartupTiming("host.runtime.ready")
	invocation := docker.ComposeInvocation{ProjectName: plan.Project.ComposeProject, RuntimeRoot: assetRoot, Override: files.OverridePath}
	if _, err := a.docker.CheckPrerequisites(ctx); err != nil {
		return 1, err
	}
	stale, err := a.inspectProject(ctx, plan.Project.ContainerName, plan.Project.ComposeProject, plan.Project.Hash, plan.UID)
	if err != nil {
		return 1, err
	}
	if stale {
		cleanupEnvironment := cloneEnvironment(plan.Environment)
		if plan.AWSEnabled {
			// The AWS-enabled override requires this interpolation even for `down`.
			// Use a non-secret placeholder before generating the per-run token.
			cleanupEnvironment["WISP_AWS_AUTHORIZATION_TOKEN"] = cleanupAuthorizationPlaceholder
		}
		invocation.Environment = childEnvironment(cleanupEnvironment)
		if _, stderr, err := a.docker.ComposeCapture(ctx, invocation, "down", "--remove-orphans"); err != nil {
			return 1, redact(fmt.Errorf("clean stale Compose resources: %s: %w", string(stderr), err))
		}
	}
	if plan.AWSEnabled {
		if err := a.addAuthorizationToken(plan.Environment); err != nil {
			return 1, err
		}
	}
	invocation.Environment = childEnvironment(plan.Environment)
	images := []docker.Image{{Service: "sandbox", Name: plan.Images.Sandbox}}
	if plan.AWSEnabled {
		images = append(images, docker.Image{Service: "credentials", Name: plan.Images.Credentials})
	}
	a.recordStartupTiming("host.prerequisites.ready")
	if _, err := a.docker.EnsureImages(ctx, docker.BuildRequest{
		Invocation: invocation, LockRoot: runtimeRoot, UID: plan.UID, CPUs: plan.BuildCPUs, Rebuild: plan.Rebuild,
		Images: images,
	}); err != nil {
		return 1, redact(err)
	}
	a.recordStartupTiming("host.images.ready")
	if plan.AgentKey == "pi" {
		imageID, inspectErr := a.docker.InspectImageID(ctx, plan.Images.Sandbox)
		if inspectErr != nil {
			return 1, inspectErr
		}
		cacheKey, cacheErr := piJITICacheKey(imageID)
		if cacheErr != nil {
			return 1, cacheErr
		}
		if cacheErr := preparePiJITIRuntimeCache(piJITICacheRoot, cacheKey, plan.UID); cacheErr != nil {
			return 1, cacheErr
		}
		// Pin Compose to the inspected immutable image so a concurrent rebuild
		// cannot retag the service between cache selection and container creation.
		plan.Environment["WISP_IMAGE"] = imageID
		plan.Environment["WISP_PI_JITI_CACHE_KEY"] = cacheKey
		invocation.Environment = childEnvironment(plan.Environment)
		a.recordStartupTiming("host.pi_jiti_cache.keyed")
	}

	composeStarted := false
	defer func() {
		if !composeStarted {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), a.deps.CleanupTimeout)
		defer cancel()
		cleanupErr := a.cleanupComposeProject(cleanupCtx, invocation, plan.Project.Hash, plan.UID, map[string]bool{"sandbox": true, "credentials": true}, plan.Project.ContainerName)
		status, resultErr = cleanupResult(status, resultErr, redact(cleanupErr), a.deps.Stderr)
	}()

	if plan.AWSEnabled {
		fmt.Fprintln(a.deps.Stderr, "Starting AWS credential broker...")
		a.recordStartupTiming("host.credentials.start")
		composeStarted = true
		if _, _, err := a.docker.ComposeCapture(ctx, invocation, "up", "--detach", "--wait", "credentials"); err != nil {
			logCtx, cancel := context.WithTimeout(context.Background(), a.deps.CleanupTimeout)
			logs, logErrors, _ := a.docker.ComposeCapture(logCtx, invocation, "logs", "--no-color", "--tail", "100", "credentials")
			cancel()
			if len(logs)+len(logErrors) > 0 {
				_, _ = fmt.Fprint(a.deps.Stderr, a.redactText(string(append(logs, logErrors...)), plan.Environment, plan.SandboxEnvironment))
			}
			return 1, redact(fmt.Errorf("start AWS credential broker: %w; verify the configured or default AWS credential source", err))
		}
		a.recordStartupTiming("host.credentials.ready")
	}

	if actionDir != "" {
		stop, err := startActionBroker(ctx, actionDir, plan.Actions, hostActionEnvironment(a.env.Home, a.env.XDGConfigHome))
		if err != nil {
			return 1, err
		}
		defer stop()
	}

	fmt.Fprintf(a.deps.Stderr, "Starting %s...\n", plan.AgentName)
	composeStarted = true
	args := []string{"run", "--rm", "--name", plan.Project.ContainerName, "--user", fmt.Sprintf("%d:%d", plan.UID, plan.GID), "--workdir", plan.Project.Workdir(), "--no-deps"}
	if !a.deps.IsTerminal(a.deps.Stdin, a.deps.Stdout) {
		args = append(args, "--no-TTY")
	}
	args = append(args, "sandbox")
	a.recordStartupTiming("host.sandbox.run")
	err = a.docker.ComposeAttachedIO(ctx, invocation, a.deps.Stdin, a.deps.Stdout, a.deps.Stderr, args...)
	a.recordStartupTiming("host.sandbox.exit")
	if err != nil {
		return process.ExitCode(err, signalStatus(ctx, 1)), redact(err)
	}
	return 0, nil
}

func (a *App) inspectProject(ctx context.Context, containerName, composeProject, hash string, uid int) (bool, error) {
	container, err := a.docker.InspectContainer(ctx, containerName)
	if err != nil {
		return false, err
	}
	if container != nil {
		if err := docker.VerifyLabels(container.Labels, composeProjectLabels(hash, uid, "sandbox", composeProject)); err != nil {
			return false, fmt.Errorf("refusing container name collision %q: %w", containerName, err)
		}
		if container.Running {
			return false, fmt.Errorf("sandbox %q is already running; use wisp hunk or wisp exec", containerName)
		}
		if err := a.docker.RemoveContainer(ctx, containerName); err != nil {
			return false, err
		}
	}
	containers, err := a.docker.ProjectContainers(ctx, composeProject)
	if err != nil {
		return false, err
	}
	for _, current := range containers {
		expected := composeProjectLabels(hash, uid, "", composeProject)
		if err := docker.VerifyLabels(current.Labels, expected); err != nil {
			return false, fmt.Errorf("refusing stale Compose cleanup because container %q is not owned by this project: %w", current.Name, err)
		}
		if kind := current.Labels["wisp.kind"]; kind != "sandbox" && kind != "credentials" {
			return false, fmt.Errorf("refusing stale Compose cleanup because container %q has invalid Wisp kind %q", current.Name, kind)
		}
	}
	return len(containers) > 0, nil
}

func (a *App) cleanupComposeProject(ctx context.Context, invocation docker.ComposeInvocation, hash string, uid int, allowedKinds map[string]bool, deterministicName string) error {
	validate := func(containers []docker.Container) error {
		for _, container := range containers {
			expected := composeProjectLabels(hash, uid, "", invocation.ProjectName)
			if err := docker.VerifyLabels(container.Labels, expected); err != nil {
				return fmt.Errorf("container %q has mismatched labels: %w", container.Name, err)
			}
			if kind := container.Labels["wisp.kind"]; !allowedKinds[kind] {
				return fmt.Errorf("container %q has invalid Wisp kind %q", container.Name, kind)
			}
		}
		return nil
	}

	containers, err := a.docker.ProjectContainers(ctx, invocation.ProjectName)
	if err != nil {
		return err
	}
	if err := validate(containers); err != nil {
		return fmt.Errorf("refusing Compose cleanup: %w", err)
	}
	_, stderr, cleanupErr := a.docker.ComposeCapture(ctx, invocation, "down", "--remove-orphans")
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("Compose cleanup: %s: %w", string(stderr), cleanupErr)
	}

	survivors, discoverErr := a.docker.ProjectContainers(ctx, invocation.ProjectName)
	if discoverErr != nil {
		return errors.Join(cleanupErr, discoverErr)
	}
	if err := validate(survivors); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("surviving resources were not removed because labels mismatch: %w", err))
	}
	seen := make(map[string]bool, len(survivors))
	for _, survivor := range survivors {
		seen[survivor.Name] = true
		cleanupErr = errors.Join(cleanupErr, a.docker.RemoveContainer(ctx, survivor.Name))
	}
	if deterministicName != "" && !seen[deterministicName] {
		survivor, inspectErr := a.docker.InspectContainer(ctx, deterministicName)
		if inspectErr != nil {
			return errors.Join(cleanupErr, inspectErr)
		}
		if survivor != nil {
			if labelErr := docker.VerifyLabels(survivor.Labels, composeProjectLabels(hash, uid, "sandbox", invocation.ProjectName)); labelErr != nil {
				return errors.Join(cleanupErr, fmt.Errorf("surviving container %q was not removed because its labels mismatch: %w", deterministicName, labelErr))
			}
			cleanupErr = errors.Join(cleanupErr, a.docker.RemoveContainer(ctx, deterministicName))
		}
	}
	return cleanupErr
}

func projectLabels(hash string, uid int, kind string) map[string]string {
	labels := map[string]string{"wisp.managed": "true", "wisp.owner-uid": strconv.Itoa(uid), "wisp.project-hash": hash}
	if kind != "" {
		labels["wisp.kind"] = kind
	}
	return labels
}

func composeProjectLabels(hash string, uid int, kind, composeProject string) map[string]string {
	labels := projectLabels(hash, uid, kind)
	labels["com.docker.compose.project"] = composeProject
	return labels
}

func cleanupResult(status int, primary, cleanup error, stderr interface{ Write([]byte) (int, error) }) (int, error) {
	if cleanup == nil {
		return status, primary
	}
	if primary != nil || status != 0 {
		_, _ = fmt.Fprintf(stderr, "warning: cleanup failed: %v\n", cleanup)
		return status, primary
	}
	return 1, cleanup
}

func signalStatus(ctx context.Context, fallback int) int {
	if errors.Is(ctx.Err(), context.Canceled) {
		return 130
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 143
	}
	return fallback
}
