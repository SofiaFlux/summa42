package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/project"
	"github.com/SofiaFlux/summa42/internal/purpose"
	summa42runtime "github.com/SofiaFlux/summa42/internal/runtime"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

func runInboxIntake(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	flags := flag.NewFlagSet("run-inbox-intake", flag.ContinueOnError)
	var slug string
	var once bool
	var pollInterval time.Duration
	flags.StringVar(&slug, "project", "", "Project slug whose $SUMMA42_HOME/projects/<slug>/inbox/ is observed")
	flags.BoolVar(&once, "once", false, "run one inbox observation pass and exit")
	flags.DurationVar(&pollInterval, "poll-interval", 30*time.Second, "interval between inbox polls")
	if err := flags.Parse(args); err != nil {
		return err
	}
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return errors.New("run-inbox-intake requires --project <slug>")
	}
	if !once && pollInterval <= 0 {
		return errors.New("run-inbox-intake requires a positive --poll-interval")
	}
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	cfg, err := localconfig.Load(home)
	if err != nil {
		return fmt.Errorf("load initialized Collective: %w", err)
	}
	material, err := loadStartupMaterial(ctx, cfg)
	if err != nil {
		return err
	}
	box, err := openGHIntakeBox(ctx, summa42runtime.Config{
		StatePath:        cfg.DatabasePath,
		EvidencePath:     cfg.EvidencePath,
		CollectiveID:     cfg.CollectiveID,
		OwnerPrincipalID: cfg.OwnerPrincipalID,
		PolicyEngine:     material.policyEngine,
	})
	if err != nil {
		return fmt.Errorf("open read-only Box runtime: %w", err)
	}
	defer box.Close()

	obsCfg, err := inboxConfigForProject(ctx, box.Store, home, slug)
	if err != nil {
		return err
	}
	if once {
		pollInterval = 0
	}
	return project.RunInbox(ctx, box.WorkflowCases(), box.Execution, box.Evidence, obsCfg, pollInterval)
}

func observeProjectInboxOnce(ctx context.Context, slug string) error {
	home, err := localconfig.ResolveHome("")
	if err != nil {
		return err
	}
	// Fast path: skip opening a second runtime when the project has no inbox directory yet.
	if _, statErr := os.Lstat(project.InboxDir(home, slug)); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	return runInboxIntake(ctx, []string{"--project", slug, "--once"})
}

func inboxConfigForProject(ctx context.Context, store *state.Store, home, slug string) (project.InboxObserveConfig, error) {
	eng, _, err := project.LoadActivePolicyEngine(ctx, store)
	if err != nil {
		return project.InboxObserveConfig{}, err
	}
	proj, m, _, err := project.New(store, clock.System{}).VerifyActiveManifest(ctx, home, slug, eng)
	if err != nil {
		return project.InboxObserveConfig{}, err
	}
	missionID, _, err := purpose.New(store, clock.System{}).ActiveMission(ctx)
	if err != nil {
		return project.InboxObserveConfig{}, fmt.Errorf("read active Mission: %w", err)
	}
	return project.InboxObserveConfig{
		Home:               home,
		Slug:               proj.Slug,
		MissionID:          domain.ID(missionID),
		ProjectID:          proj.ID,
		ResourceEnvelopeID: proj.EnvelopeID,
		MaxSteps:           m.Limits.MaxSteps,
		RemainingBudget:    m.Limits.RemainingBudget,
	}, nil
}
