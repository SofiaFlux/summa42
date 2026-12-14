package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/ghtriage/climodel"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/resources"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func init() {
	subcommands["agentic-probe"] = runAgenticProbe
}

func runAgenticProbe(ctx context.Context, args []string) error {
	return executeAgenticProbe(ctx, args, os.Stdout)
}

func executeAgenticProbe(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("agentic-probe", flag.ContinueOnError)
	projectSlug := flags.String("project", "", "Project slug whose manifest supplies sandbox_image and sandbox_limits")
	imageFlag := flags.String("image", "", "explicit OCI image@sha256:... (overrides manifest)")
	workspaceFlag := flags.String("workspace", "", "workspace directory to bind at /workspace (defaults to fresh temp dir)")
	dockerBinary := flags.String("docker-binary", "docker", "Docker CLI binary path")
	entrypoint := flags.String("entrypoint", "/usr/local/bin/s42-entrypoint", "audited container entrypoint")
	attemptID := flags.String("attempt-id", "", "optional Attempt ID (defaults to ephemeral probe ID)")
	harnessProfile := flags.String("harness-profile", "", "optional climodel profile name to validate agentic write_args under ENFORCED sandbox")
	modelName := flags.String("model", "", "model ID passed to --harness-profile write_args resolution")
	pidsFlag := flags.Int("pids", 0, "override PID limit")
	memFlag := flags.Int64("memory-bytes", 0, "override memory limit in bytes")
	cpusFlag := flags.Float64("cpus", 0, "override CPU limit")
	tmpfsFlag := flags.Int64("tmpfs-bytes", 0, "override /tmp tmpfs size in bytes")
	wallSeconds := flags.Int("wall-seconds", 0, "optional container wall-time limit in seconds")
	if err := flags.Parse(args); err != nil {
		return err
	}

	image := strings.TrimSpace(*imageFlag)
	limits := teb.ResourceLimits{
		PIDs:         128,
		MemoryBytes:  1024 << 20,
		CPUs:         1.0,
		TmpfsBytes:   256 << 20,
		ShmSizeBytes: 64 << 20,
	}

	box, err := openOwnerBox(ctx)
	if err != nil {
		return fmt.Errorf("open Box runtime: %w", err)
	}
	defer box.Close()

	slug := strings.TrimSpace(*projectSlug)
	if slug != "" {
		home, err := localconfig.ResolveHome("")
		if err != nil {
			return err
		}
		eng, _, err := project.LoadActivePolicyEngine(ctx, box.Store)
		if err != nil {
			return err
		}
		_, m, _, err := project.New(box.Store, clock.System{}).VerifyActiveManifest(ctx, home, slug, eng)
		if err != nil {
			return err
		}
		if image == "" {
			image = strings.TrimSpace(m.SandboxImage)
		}
		eff := m.EffectiveSandboxLimits()
		limits.PIDs = eff.PIDs
		limits.MemoryBytes = eff.MemoryBytes
		limits.CPUs = eff.CPUs
		limits.TmpfsBytes = eff.TmpfsBytes
	}
	if *pidsFlag > 0 {
		limits.PIDs = *pidsFlag
	}
	if *memFlag > 0 {
		limits.MemoryBytes = *memFlag
	}
	if *cpusFlag > 0 {
		limits.CPUs = *cpusFlag
	}
	if *tmpfsFlag > 0 {
		limits.TmpfsBytes = *tmpfsFlag
	}
	if image == "" {
		return errors.New("agentic-probe requires --image or a Project manifest with sandbox_image")
	}

	ws := strings.TrimSpace(*workspaceFlag)
	if ws == "" {
		tmpWs, err := os.MkdirTemp("", "s42-probe-ws-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpWs)
		ws = tmpWs
	}

	probeBase, err := os.MkdirTemp("", "s42-probe-run-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(probeBase)
	proxyDir := filepath.Join(probeBase, "proxy")
	if err := os.MkdirAll(proxyDir, 0o711); err != nil {
		return err
	}

	attID := domain.ID(strings.TrimSpace(*attemptID))
	if attID == "" {
		attID = domain.NewID("probe")
	}
	upstream, _ := url.Parse("https://api.anthropic.com")
	proxy, err := teb.NewAgenticProxy(teb.AgenticProxyConfig{
		AttemptID:   attID,
		SocketPath:  filepath.Join(proxyDir, "proxy.sock"),
		CostControl: string(resources.CostPrepaidQuota),
		UsageSink:   box.ProxyUsageSink(),
		// The probe only needs /s42/probe; it never sends model traffic.
		// F11: its provider route is an explicit NoCredential route that
		// allows no path, so it cannot forward anything upstream.
		Routes: []teb.ProxyRoute{{
			Prefix:       "/provider/anthropic",
			Provider:     "anthropic",
			Upstream:     upstream,
			NoCredential: true,
		}},
	})
	if err != nil {
		return err
	}
	if err := proxy.Start(ctx); err != nil {
		return err
	}
	defer proxy.Close()
	_ = os.Chmod(filepath.Join(proxyDir, "proxy.sock"), 0o666)

	prov := teb.NewDockerProvider(*dockerBinary)
	if !prov.Available(ctx) {
		return teb.ErrProviderUnavailable
	}
	// The probe has no Attempt lease (attID is an invented probe ID), so
	// CheckAlive stays nil; the watcher still kills the scan container
	// when ctx is cancelled (F14).
	auditReport, err := prov.AuditImage(ctx, teb.ImageAuditRequest{
		AttemptID:          attID,
		Image:              image,
		ExpectedEntrypoint: strings.TrimSpace(*entrypoint),
		CheckAlive:         nil,
	})
	if err != nil {
		return err
	}
	entrypointPath := strings.TrimSpace(*entrypoint)

	// F01: the egress assessment comes from the pre-start negative egress
	// probe (a public IP and the host must be unreachable, the mediated
	// proxy path must answer), not from the inspect. The probe runs in
	// its own container before the main run, under the same enforced
	// proxy profile.
	probeRes, probeErr := prov.ProbeEgress(ctx, teb.EgressProbeRequest{
		AttemptID:  attID,
		Image:      image,
		Workspace:  ws,
		ProxyDir:   proxyDir,
		Entrypoint: entrypointPath,
		Limits:     limits,
	}, proxy)
	if probeErr != nil {
		return probeErr
	}
	egress := probeRes.Assessment()

	cmdArgs := flags.Args()
	if len(cmdArgs) == 0 {
		cmdArgs = []string{"true"}
	}
	res, err := prov.Execute(ctx, teb.ExecutionRequest{
		AttemptID:     attID,
		ContainerName: "s42-attempt-" + string(attID),
		CIDFile:       filepath.Join(probeBase, "probe.cid"),
		Role:          "probe",
		Image:         image,
		Workspace:     ws,
		ProxyDir:      proxyDir,
		Entrypoint:    entrypointPath,
		Command:       cmdArgs,
		Profile:       teb.EnforcedProxyProfile(),
		Limits:        limits,
		Environment: map[string]string{
			"ANTHROPIC_AUTH_TOKEN": teb.PlaceholderCredential,
		},
		WallTime: time.Duration(*wallSeconds) * time.Second,
	})
	if err != nil {
		return err
	}

	// The main run's inspect stays the reported inspect evidence; the
	// egress assessment itself comes from the probe above.
	egress.Evidence = append(egress.Evidence, res.Evidence...)
	verifiedLevel, verifyErr := teb.VerifyEnforcedExecution(res, egress)

	var resolvedWriteArgv []string
	if profName := strings.TrimSpace(*harnessProfile); profName != "" {
		homeDir, hErr := localconfig.ResolveHome("")
		if hErr != nil {
			return hErr
		}
		prof, fErr := climodel.FindProfile(profName, filepath.Join(homeDir, "model-profiles"))
		if fErr != nil {
			return fErr
		}
		writeArgv, wErr := prof.AgenticWriteArgs(strings.TrimSpace(*modelName), res.InspectVerified, verifiedLevel == domain.EnforcementEnforced && egress.Verified())
		if wErr != nil {
			return wErr
		}
		resolvedWriteArgv = writeArgv
	}

	return json.NewEncoder(out).Encode(map[string]any{
		"project":             slug,
		"attempt_id":          attID,
		"image":               image,
		"image_audit_passed":  auditReport.Passed,
		"egress_verified":     egress.Verified(),
		"inspect_verified":    res.InspectVerified,
		"enforcement_level":   verifiedLevel,
		"enforcement_problem": errorString(verifyErr),
		"exit_code":           res.ExitCode,
		"evidence":            egress.Evidence,
		"write_argv":          resolvedWriteArgv,
	})
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
