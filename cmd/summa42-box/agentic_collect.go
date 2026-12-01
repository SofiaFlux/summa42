package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"strings"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"github.com/SofiaFlux/summa42/internal/teb"
)

func init() {
	subcommands["agentic-collect"] = runAgenticCollect
}

func runAgenticCollect(ctx context.Context, args []string) error {
	return executeAgenticCollect(ctx, args, os.Stdout)
}

func executeAgenticCollect(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("agentic-collect", flag.ContinueOnError)
	sourceRepo := flags.String("source-repo", "", "trusted Box source repository path")
	baseSHA := flags.String("base-sha", "", "pinned BaseSHA commit")
	workspace := flags.String("workspace", "", "optional agent workspace path to run Step-2 bundle export")
	exportDir := flags.String("export-dir", "", "directory containing (or receiving) candidate.bundle")
	workRepo := flags.String("work-repo", "", "clean Box repository directory for collecting candidate")
	image := flags.String("image", "", "sandbox OCI image used when --workspace runs Step-2 export")
	dockerBinary := flags.String("docker-binary", "docker", "Docker CLI binary path")
	attemptID := flags.String("attempt-id", "", "Attempt ID label for Step-2 export container")
	allowedPaths := flags.String("allowed-path", "", "comma-separated allowed file paths")
	allowedPrefixes := flags.String("allowed-prefix", "", "comma-separated allowed directory prefixes")
	pipelinePaths := flags.String("pipeline-path", "", "comma-separated protected pipeline path patterns")
	allowExec := flags.Bool("allow-executable-edits", false, "allow 100755 executable mode additions/changes")
	greenfield := flags.Bool("greenfield", false, "enable greenfield mode refusing only protected/pipeline paths")
	if err := flags.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*sourceRepo) == "" || strings.TrimSpace(*baseSHA) == "" || strings.TrimSpace(*exportDir) == "" || strings.TrimSpace(*workRepo) == "" {
		return errors.New("agentic-collect requires --source-repo, --base-sha, --export-dir, and --work-repo")
	}

	if strings.TrimSpace(*workspace) != "" {
		if strings.TrimSpace(*image) == "" {
			return errors.New("--image is required when exporting from --workspace")
		}
		prov := teb.NewDockerProvider(*dockerBinary)
		if !prov.Available(ctx) {
			return teb.ErrProviderUnavailable
		}
		expRes, err := prov.ExportWorkspaceBundle(ctx, teb.BundleExportRequest{
			AttemptID: domain.ID(strings.TrimSpace(*attemptID)),
			Sequence:  1,
			Image:     strings.TrimSpace(*image),
			Workspace: strings.TrimSpace(*workspace),
			ExportDir: strings.TrimSpace(*exportDir),
			BaseSHA:   strings.TrimSpace(*baseSHA),
		})
		if err != nil {
			return err
		}
		if !expRes.Created {
			return errors.New("agent workspace produced no commit changes to collect")
		}
	}

	collected, err := repoworkspace.CollectBundleCandidate(ctx, repoworkspace.CollectBundleOptions{
		SourceRepo:           strings.TrimSpace(*sourceRepo),
		BaseSHA:              strings.TrimSpace(*baseSHA),
		ExportDir:            strings.TrimSpace(*exportDir),
		WorkRepoDir:          strings.TrimSpace(*workRepo),
		AllowedPaths:         splitCSV(*allowedPaths),
		AllowedPrefixes:      splitCSV(*allowedPrefixes),
		ExtraPipelinePaths:   splitCSV(*pipelinePaths),
		AllowExecutableEdits: *allowExec,
		Greenfield:           *greenfield,
	})
	if err != nil {
		return err
	}
	if err := repoworkspace.VerifyCandidate(ctx, strings.TrimSpace(*workRepo), collected.Candidate); err != nil {
		return err
	}
	deps, err := repoworkspace.AnalyzeDependencyChanges(ctx, strings.TrimSpace(*workRepo), strings.TrimSpace(*baseSHA), collected.Candidate.CandidateSHA)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		repoworkspace.CollectBundleResult
		DependencyChanges []repoworkspace.DependencyChange `json:"dependency_changes,omitempty"`
	}{
		CollectBundleResult: collected,
		DependencyChanges:   deps,
	})
}
