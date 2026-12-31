package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/localconfig"
	"github.com/SofiaFlux/summa42/internal/notify"
	"github.com/SofiaFlux/summa42/internal/project"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
	"github.com/SofiaFlux/summa42/internal/teb"
	"github.com/SofiaFlux/summa42/internal/wake"
)

// summa42-box serve runs the control daemon, intake, the pipeline and the worker in one process
// (development plan, card M1-T4). It adds no behavior of its own: each loop is
// the existing run-* command, started with that command's own flags. What
// serve adds is supervision: a loop that stops is logged and started again
// with a growing delay, and one loop stopping does not stop the others.
//
//	summa42-box serve [--restart-min D] [--restart-max D] \
//	    --control \
//	    --intake   <run-gh-intake flags> \
//	    --pipeline <run-gh-pipeline flags, with --interval> \
//	    --worker   <run-worker flags> \
//	    --notify   <run-notifier flags>
//
// Each section marker starts the flags of that command; a section that is not
// given does not run. Until a Project manifest replaces the flags (card
// M2-T3), this keeps every flag with the meaning it has in its own command.
//
// serve is the single coordinator of a Collective: a second serve on the same
// state directory refuses to start.

// serveLoop is one supervised command.
type serveLoop struct {
	name string
	args []string
	// validate checks the flags without starting anything, so that a
	// configuration error stops serve at startup instead of being retried.
	validate func(args []string) error
	run      func(ctx context.Context, args []string) error
	// stopsServe marks the control daemon: it returns nil without its context
	// ending only when the Owner asked the Box to shut down (POST /shutdown),
	// which stops the whole serve process instead of restarting the loop.
	stopsServe bool
}

var serveMarkers = []string{"--control", "--intake", "--pipeline", "--worker", "--notify"}

// splitServeArgs separates serve's own flags from the flags of each section.
func splitServeArgs(args []string) (own []string, sections map[string][]string, err error) {
	sections = map[string][]string{}
	current := ""
	for _, arg := range args {
		isMarker := false
		for _, marker := range serveMarkers {
			if arg == marker {
				isMarker = true
			}
		}
		switch {
		case isMarker:
			if _, seen := sections[arg]; seen {
				return nil, nil, fmt.Errorf("serve: section %s is given twice", arg)
			}
			sections[arg] = []string{}
			current = arg
		case current == "":
			own = append(own, arg)
		default:
			sections[current] = append(sections[current], arg)
		}
	}
	if len(sections) == 0 {
		return nil, nil, errors.New("serve requires at least one of --control, --intake, --pipeline, --worker, --notify; all but --control are followed by that command's flags")
	}
	return own, sections, nil
}

func serveLoops(sections map[string][]string) []serveLoop {
	known := map[string]serveLoop{
		// The local control daemon: what `summa42 status`, `mission`, `approvals`
		// and `approve` talk to. It is the Box started without a subcommand.
		"--control": {name: "control", stopsServe: true, run: func(ctx context.Context, _ []string) error { return run(ctx) }, validate: func(args []string) error {
			if len(args) != 0 {
				return fmt.Errorf("the control daemon takes no flags, got %q", args)
			}
			return nil
		}},
		"--intake": {name: "intake", run: runGHIntake, validate: func(args []string) error {
			_, _, err := parseGHIntakeFlags(args)
			return err
		}},
		"--pipeline": {name: "pipeline", run: runGHPipeline, validate: func(args []string) error {
			_, interval, err := parsePipelineFlags(args)
			if err == nil && interval == 0 {
				err = errors.New("serve runs the pipeline as a loop: give --interval, not --once")
			}
			return err
		}},
		"--notify": {name: "notifier", run: runNotifier, validate: func(args []string) error {
			webhookFile, _, once, err := parseNotifierFlags(args)
			if err == nil && once {
				err = errors.New("serve runs the notifier as a loop: remove --once")
			}
			if err == nil {
				// The same checks runNotifier makes, so a missing, readable-by-others
				// or non-Discord webhook file stops serve here, not in a restart loop.
				_, err = notify.NewDiscordSender(webhookFile)
			}
			return err
		}},
		"--worker": {name: "worker", run: runWorker, validate: func(args []string) error {
			once, _, _, _, _, _, err := parseWorkerArgs(args)
			if err == nil && once {
				err = errors.New("serve runs the worker as a loop: remove --once")
			}
			return err
		}},
	}
	var loops []serveLoop
	for _, marker := range serveMarkers {
		if args, ok := sections[marker]; ok {
			loop := known[marker]
			loop.args = args
			loops = append(loops, loop)
		}
	}
	return loops
}

// supervise runs every loop until ctx ends. A loop that returns, with or
// without an error, or panics, is started again after a delay that doubles
// from restartMin to restartMax and returns to restartMin once a run has
// lasted longer than restartMax. A stopsServe loop that returns without an
// error and without ctx ending is an Owner shutdown request: every loop is
// cancelled and supervise returns.
func supervise(parent context.Context, loops []serveLoop, restartMin, restartMax time.Duration, log io.Writer) {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	var logMu sync.Mutex
	logf := func(format string, values ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(log, format+"\n", values...)
	}
	var wg sync.WaitGroup
	for _, loop := range loops {
		wg.Add(1)
		go func(loop serveLoop) {
			defer wg.Done()
			delay := restartMin
			for {
				started := time.Now()
				err := runLoopOnce(ctx, loop)
				if ctx.Err() != nil {
					logf("serve: %s stopped", loop.name)
					return
				}
				if err == nil && loop.stopsServe {
					logf("serve: %s stopped at the Owner's request; stopping serve", loop.name)
					stop()
					return
				}
				if time.Since(started) > restartMax {
					delay = restartMin
				}
				if err == nil {
					err = errors.New("the loop returned without an error")
				}
				logf("serve: %s stopped: %v; restarting in %s", loop.name, err, delay)
				select {
				case <-ctx.Done():
					logf("serve: %s stopped", loop.name)
					return
				case <-time.After(delay):
				}
				if delay *= 2; delay > restartMax {
					delay = restartMax
				}
			}
		}(loop)
	}
	wg.Wait()
}

// runLoopOnce turns a panic in one loop into an error, so it is restarted
// like any other failure and the other loops keep running.
func runLoopOnce(ctx context.Context, loop serveLoop) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic: %v", recovered)
		}
	}()
	return loop.run(ctx, loop.args)
}

func hasServeMarker(args []string) bool {
	for _, a := range args {
		if slices.Contains(serveMarkers, a) {
			return true
		}
	}
	return false
}

func runServe(ctx context.Context, args []string) error {
	if ctx == nil {
		return errors.New("Box context is required")
	}
	slug, rest, err := extractProjectFlag(args)
	if err != nil {
		return err
	}
	markersPresent := hasServeMarker(args)
	if slug != "" && markersPresent {
		return errors.New("serve: --project cannot be combined with section flags")
	}
	multiProjectMode := slug == "" && !markersPresent

	var own []string
	var sections map[string][]string
	if slug != "" || multiProjectMode {
		own = rest
	} else {
		own, sections, err = splitServeArgs(args)
		if err != nil {
			return err
		}
	}
	var restartMin, restartMax, projectInterval, projectTimeout time.Duration
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.DurationVar(&restartMin, "restart-min", time.Second, "first delay before a stopped loop is started again")
	flags.DurationVar(&restartMax, "restart-max", time.Minute, "longest delay before a stopped loop is started again")
	if multiProjectMode {
		flags.DurationVar(&projectInterval, "interval", 30*time.Second, "interval between multi-project round-robin passes")
		flags.DurationVar(&projectTimeout, "project-timeout", defaultProjectPassTimeout, "maximum duration for one Project pass before yielding to the next Project")
	}
	if err := flags.Parse(own); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("serve: unexpected argument %q before the first section", flags.Arg(0))
	}
	if restartMin <= 0 || restartMax < restartMin {
		return errors.New("serve requires 0 < --restart-min <= --restart-max")
	}
	if multiProjectMode && (projectInterval <= 0 || projectTimeout <= 0) {
		return errors.New("serve requires positive --interval and --project-timeout")
	}
	loadHomeCfg := func() (string, localconfig.Config, error) {
		home, err := localconfig.ResolveHome("")
		if err != nil {
			return "", localconfig.Config{}, err
		}
		cfg, err := localconfig.Load(home)
		if err != nil {
			return "", localconfig.Config{}, fmt.Errorf("load initialized Collective: %w", err)
		}
		return home, cfg, nil
	}
	var home string
	var cfg localconfig.Config
	var cfgLoaded bool
	var pinnedID domain.ID
	if slug != "" {
		home, cfg, err = loadHomeCfg()
		if err != nil {
			return err
		}
		cfgLoaded = true
		sections, pinnedID, err = singleProjectSections(ctx, home, cfg, slug)
		if err != nil {
			return err
		}
	}
	var loops []serveLoop
	if multiProjectMode {
		home, cfg, err = loadHomeCfg()
		if err != nil {
			return err
		}
		cfgLoaded = true
		coord := &multiProjectCoordinator{
			home:        home,
			cfg:         cfg,
			interval:    projectInterval,
			passTimeout: projectTimeout,
			log:         os.Stderr,
		}
		if err := coord.preflight(ctx); err != nil {
			return err
		}
		loops = append(serveLoops(map[string][]string{"--control": nil}), serveLoop{
			name:     "projects",
			validate: func([]string) error { return nil },
			run:      func(ctx context.Context, _ []string) error { return coord.run(ctx) },
		})
	} else {
		loops = serveLoops(sections)
		if slug != "" {
			// F62: the pipeline section argv was expanded once, so
			// running it as an interval loop would pin the base
			// commit (and a broken clone would have stopped serve
			// at startup). Run one manifest pass at a time instead:
			// each pass re-verifies the manifest and resolves the
			// current tip of base_branch, and a failed pass leaves
			// the other loops running.
			for i := range loops {
				if loops[i].name == "pipeline" {
					interval := pipelineIntervalFromArgs(loops[i].args)
					loops[i].run = func(ctx context.Context, _ []string) error {
						return runSingleProjectPipelineLoop(ctx, home, cfg, slug, interval)
					}
				}
			}
		}
		if slug != "" {
			// Single-project serve (thread 22): its own loops serve
			// only this Project (F05), so a "collective" loop covers
			// what the old unscoped worker used to: worker-only passes
			// for manifest-less ACTIVE Projects (project_default) and
			// the orphan-lease sweep for every Project no pass serves.
			// It never runs another manifest Project's work — that
			// needs that Project's own verified manifest pass.
			coord := &multiProjectCoordinator{
				home:     home,
				cfg:      cfg,
				pinned:   pinnedID,
				interval: defaultCollectiveInterval,
				log:      os.Stderr,
			}
			if err := coord.preflight(ctx); err != nil {
				return err
			}
			loops = append(loops, serveLoop{
				name:     "collective",
				validate: func([]string) error { return nil },
				run:      func(ctx context.Context, _ []string) error { return coord.run(ctx) },
			})
		}
	}
	for _, loop := range loops {
		if err := loop.validate(loop.args); err != nil {
			return fmt.Errorf("serve: %s flags: %w", loop.name, err)
		}
	}
	if !cfgLoaded {
		_, cfg, err = loadHomeCfg()
		if err != nil {
			return err
		}
	}
	release, err := lockServe(filepath.Join(filepath.Dir(cfg.DatabasePath), "serve.lock"))
	if err != nil {
		return err
	}
	defer release()
	for _, loop := range loops {
		fmt.Fprintf(os.Stderr, "serve: starting %s\n", loop.name)
	}
	reapOrphanSandboxesBestEffort(ctx)
	supervise(ctx, loops, restartMin, restartMax, os.Stderr)
	return nil
}

var sharedSandboxWatcherRegistry = teb.NewWatcherRegistry()

func reapOrphanSandboxesBestEffort(ctx context.Context) {
	prov := teb.NewDockerProvider("docker")
	if !prov.Available(ctx) {
		return
	}
	_, _ = teb.ReapOrphanSandboxes(ctx, "docker", sharedSandboxWatcherRegistry, nil)
}

const defaultProjectPassTimeout = 10 * time.Minute

// defaultCollectiveInterval is how often single-project serve's
// collective loop runs its manifest-less passes and orphan sweep.
const defaultCollectiveInterval = 30 * time.Second

// errNoCollectiveModelUser is why a manifest-less worker-only pass is
// skipped: with no manifest there is no model user to run as, and serve
// will not invent one (thread 21).
var errNoCollectiveModelUser = errors.New("manifest-less worker-only pass needs SUMMA42_MODEL_USER (no manifest names a model user); skipped")

// singleProjectSections builds the serve sections for one Project from its
// signed manifest (card M2-T3): the control daemon plus the intake, pipeline
// and worker loops with that Project's manifest argv.
func singleProjectSections(ctx context.Context, home string, cfg localconfig.Config, slug string) (map[string][]string, domain.ID, error) {
	// No base-commit resolution here (F62): a missing base branch must
	// fail the pipeline pass, not stop serve before control, intake and
	// worker start. The pipeline loop re-expands the manifest per pass
	// (runSingleProjectPipelineLoop), which is where --source-sha is
	// resolved; the pipeline argv below only carries the poll interval
	// and the Project scope into validation.
	intake, pipeline, worker, projID, err := manifestArgs(ctx, home, cfg, slug, false, false)
	if err != nil {
		return nil, "", err
	}
	// The worker argv carries no Project scope of its own, so pass the id
	// of the Project whose manifest was just verified explicitly:
	// single-project serve must lease only this Project's tasks (F05).
	// Same pattern as runRound: --project-id is a plain worker flag, not
	// the --project slug, because the slug would re-expand the manifest
	// argv and reject the flags already in it. The id comes from the
	// verified manifest lookup, not a second lookup that could resolve
	// the slug to a different Project. The pipeline argv gets the same
	// id: its worker and recovery stages would otherwise run unscoped.
	worker = append(worker, "--project-id="+string(projID))
	pipeline = append(pipeline, "--project-id="+string(projID))
	return map[string][]string{
		"--control":  nil,
		"--intake":   intake,
		"--pipeline": pipeline,
		"--worker":   worker,
	}, projID, nil
}

// pipelineIntervalFromArgs reads --interval=<duration> out of a pipeline
// argv, defaulting to the manifest poll default when absent or unreadable.
func pipelineIntervalFromArgs(args []string) time.Duration {
	for _, a := range args {
		if val, ok := strings.CutPrefix(a, "--interval="); ok {
			if d, err := time.ParseDuration(val); err == nil && d > 0 {
				return d
			}
		}
	}
	return 30 * time.Second
}

// runSingleProjectPipelineLoop is single-project serve's pipeline loop:
// one manifest pass per interval, each expanding the signed manifest
// afresh so the base commit is resolved per pass (F62). A failed pass is
// logged and retried at the next interval; it never stops the other
// loops.
func runSingleProjectPipelineLoop(ctx context.Context, home string, cfg localconfig.Config, slug string, interval time.Duration) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	for {
		_, pipeline, _, projID, err := manifestArgsForProject(ctx, home, cfg, slug, true)
		if err == nil {
			pipeline = append(pipeline, "--project-id="+string(projID))
			err = runGHPipeline(ctx, pipeline)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "serve: pipeline pass for project %s failed: %v\n", slug, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// projectStepRunner runs one Project's pass. intake and pipeline are nil
// for a manifest-less Project's worker-only pass (thread 15); the worker
// argv is always set.
type projectStepRunner func(ctx context.Context, slug string, intake, pipeline, worker []string) error

// manifestlessWorkerArgs builds the worker argv for a manifest-less ACTIVE
// Project's worker-only pass (thread 15). There is no manifest to supply a
// workspace root, a model user, or a mission, so the pass uses the
// collective defaults: attempt workspaces under <home>/ws/<slug> (created
// on demand by the worker), the operator's SUMMA42_MODEL_USER, and the
// worker's default model (codex exec). The model user is never invented
// (thread 21): with SUMMA42_MODEL_USER unset it returns
// errNoCollectiveModelUser and the coordinator skips the pass, as
// run-worker itself refuses to start without a model user. The opt-in to
// run a manifest-less Project is not in this argv: the coordinator sets it
// on the pass context (withManifestlessOptIn, thread 23), and runWorker
// refuses a manifest-less Project on any CLI --project-id. No intake or
// pipeline argv exists for such a Project — both need a manifest — so the
// caller passes nil for those stages and runProjectOncePass runs the
// worker alone. A Project that later gets a manifest applied joins the
// full passes automatically.
func manifestlessWorkerArgs(home string, proj project.Project) ([]string, error) {
	user := strings.TrimSpace(os.Getenv("SUMMA42_MODEL_USER"))
	if user == "" {
		return nil, errNoCollectiveModelUser
	}
	return []string{
		"--once",
		"--workspace-root=" + filepath.Join(home, "ws", proj.Slug),
		"--model-user=" + user,
		"--project-id=" + string(proj.ID),
	}, nil
}

// multiProjectCoordinator serves every ACTIVE Project in fair round-robin
// order so one busy or failing Project cannot starve peers. Projects with
// an applied manifest get a full pass (intake, pipeline, worker);
// manifest-less ACTIVE ones get a worker-only pass (thread 15).
//
// With pinned set, the coordinator is single-project serve's collective
// loop (thread 22): the pinned Project is served by serve's own loops, so
// the coordinator runs no manifest Project's pass at all — only the
// manifest-less worker-only passes — and counts the pinned Project as
// served, so the orphan sweep recovers every other Project's expired
// leases but never the pinned one's.
type multiProjectCoordinator struct {
	home        string
	cfg         localconfig.Config
	interval    time.Duration
	passTimeout time.Duration
	log         io.Writer
	runner      projectStepRunner
	pinned      domain.ID

	mu       sync.Mutex
	lastSlug string
	// skipLogged holds, per slug, when its manifest-less pass was last
	// reported as skipped for want of a model user. The line repeats at
	// most every skipLogInterval: often enough that a stalled Project is
	// not a single line lost in the log, rarely enough that a 30s round
	// does not flood it.
	skipLogged map[string]time.Time
	// unservedLogged holds the slugs of manifest Projects single-project
	// serve already reported as not served by this process.
	unservedLogged map[string]bool
}

// skipLogInterval is how often a still-skipped manifest-less pass is
// reported again.
const skipLogInterval = 10 * time.Minute

func (c *multiProjectCoordinator) run(ctx context.Context) error {
	interval := c.interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if err := c.runRound(ctx); err != nil && ctx.Err() == nil && c.log != nil {
		fmt.Fprintf(c.log, "serve: projects round error: %v\n", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := c.runRound(ctx); err != nil && ctx.Err() == nil && c.log != nil {
				fmt.Fprintf(c.log, "serve: projects round error: %v\n", err)
			}
		}
	}
}

func (c *multiProjectCoordinator) runRound(ctx context.Context) error {
	if c.pinned == "" {
		// Single-project serve reaps once at startup; its worker loop
		// runs concurrently with this one, so the collective loop
		// leaves sandbox reaping alone.
		reapOrphanSandboxesBestEffort(ctx)
	}
	runnable, manifestless, err := c.listServableProjects(ctx)
	if err != nil {
		return err
	}
	if c.pinned != "" {
		// The pinned Project is served by serve's own loops; no other
		// manifest Project runs here (F05: its work needs its own
		// verified manifest pass). Say so once per Project, so its
		// stalled tasks are not a silent mystery to the operator.
		for _, p := range runnable {
			if p.ID != c.pinned {
				c.logUnservedOnce(p.Slug)
			}
		}
		runnable = nil
		manifestless = slices.DeleteFunc(manifestless, func(p project.Project) bool { return p.ID == c.pinned })
	}
	c.mu.Lock()
	last := c.lastSlug
	c.mu.Unlock()

	stepRunner := c.runner
	if stepRunner == nil {
		stepRunner = runProjectOncePass
	}
	timeout := c.passTimeout
	if timeout <= 0 {
		timeout = defaultProjectPassTimeout
	}
	// One round-robin rotation over every Project this round serves:
	// manifest Projects get a full pass, manifest-less ACTIVE ones a
	// worker-only pass (thread 15), so a busy Project cannot starve
	// the collective's own work.
	ordered := roundRobinProjects(append(slices.Clone(runnable), manifestless...), last)
	// served is the set of Projects whose pass this round completed
	// without error, and so ran its own scoped lease recovery. A
	// Project whose manifest verification failed, or whose pass failed
	// (possibly before run-worker reached recovery), is not in it: the
	// orphan sweep below recovers its expired leases (thread 16).
	// Passes run one after another, so a failed pass holds no live
	// lease the sweep could steal, and the sweep only touches expired
	// leases anyway.
	served := make([]domain.ID, 0, len(ordered)+1)
	if c.pinned != "" {
		served = append(served, c.pinned)
	}
	for _, proj := range ordered {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.mu.Lock()
		c.lastSlug = proj.Slug
		c.mu.Unlock()

		var intake, pipeline, worker []string
		var passErr error
		var passID domain.ID
		passParent := ctx
		if strings.TrimSpace(proj.ManifestSHA256) != "" {
			var verifiedID domain.ID
			intake, pipeline, worker, verifiedID, passErr = manifestArgsForProject(ctx, c.home, c.cfg, proj.Slug, true)
			if passErr != nil {
				if c.log != nil {
					fmt.Fprintf(c.log, "serve: skip project %s: %v\n", proj.Slug, passErr)
				}
				continue
			}
			// The worker argv carries no Project scope of its own, so pass the
			// id of the Project whose manifest was just verified explicitly: a
			// pass for this Project must lease only this Project's tasks (F05).
			// --project-id is a plain worker flag, not the --project slug,
			// because the slug would re-expand the manifest argv and reject the
			// flags already in it. The pipeline argv gets the same id: its
			// worker and recovery stages would otherwise run unscoped.
			worker = append(worker, "--project-id="+string(verifiedID))
			pipeline = append(pipeline, "--project-id="+string(verifiedID))
			passID = verifiedID
		} else {
			// No manifest, so no intake or pipeline: a worker-only
			// pass under the collective defaults.
			worker, passErr = manifestlessWorkerArgs(c.home, proj)
			if passErr != nil {
				// Not served: the orphan sweep below recovers its
				// expired leases instead.
				c.logSkipOnce(proj.Slug, passErr)
				continue
			}
			// The coordinator's explicit, non-CLI opt-in to run a
			// manifest-less Project (thread 23).
			passParent = withManifestlessOptIn(ctx)
			passID = proj.ID
		}
		passCtx, cancel := context.WithTimeout(passParent, timeout)
		passErr = stepRunner(passCtx, proj.Slug, intake, pipeline, worker)
		cancel()
		if passErr == nil {
			served = append(served, passID)
		} else if ctx.Err() == nil && c.log != nil {
			fmt.Fprintf(c.log, "serve: project %s pass error: %v\n", proj.Slug, passErr)
		}
	}
	// Orphan recovery (thread 16): one sweep per round for the expired
	// leases no pass served. A failing sweep is logged, not fatal —
	// the next round retries it, and the served Projects' work is
	// already done.
	if recovered, err := c.recoverOrphanLeases(ctx, served); err != nil {
		if c.log != nil && ctx.Err() == nil {
			fmt.Fprintf(c.log, "serve: orphan lease recovery error: %v\n", err)
		}
	} else if recovered > 0 && c.log != nil {
		fmt.Fprintf(c.log, "serve: orphan lease recovery: recovered %d expired lease(s) for Projects with no pass this round\n", recovered)
	}
	return nil
}

// preflight refuses to start serve when an ACTIVE manifest-less Project
// (the seeded project_default, or one created but never applied) would get
// no worker pass because SUMMA42_MODEL_USER is unset. Its tasks — Control
// API and feedback work among them — would otherwise stay ELIGIBLE while
// serve looks healthy. Failing at startup surfaces the misconfiguration
// at once; the per-round skip in runRound stays as the fallback for a
// Project that turns manifest-less while serve runs.
func (c *multiProjectCoordinator) preflight(ctx context.Context) error {
	if strings.TrimSpace(os.Getenv("SUMMA42_MODEL_USER")) != "" {
		return nil
	}
	_, manifestless, err := c.listServableProjects(ctx)
	if err != nil {
		return err
	}
	var slugs []string
	for _, p := range manifestless {
		if p.ID != c.pinned {
			slugs = append(slugs, p.Slug)
		}
	}
	if len(slugs) == 0 {
		return nil
	}
	return fmt.Errorf("serve: SUMMA42_MODEL_USER is not set, so the tasks of ACTIVE Projects without a manifest (%s) would never run; set SUMMA42_MODEL_USER to the model user that runs collective work, or pause those Projects", strings.Join(slugs, ", "))
}

// logSkipOnce reports a skipped manifest-less pass, at most once per
// skipLogInterval per slug: the Project's tasks stay ELIGIBLE while it is
// skipped, so the operator must keep seeing why.
func (c *multiProjectCoordinator) logSkipOnce(slug string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.log == nil {
		return
	}
	now := time.Now()
	if last, ok := c.skipLogged[slug]; ok && now.Sub(last) < skipLogInterval {
		return
	}
	if c.skipLogged == nil {
		c.skipLogged = map[string]time.Time{}
	}
	c.skipLogged[slug] = now
	fmt.Fprintf(c.log, "serve: skip project %s: %v (its tasks are not run until this is fixed)\n", slug, err)
}

// logUnservedOnce reports, once per slug, a manifest Project that
// single-project serve does not serve: its tasks are neither leased nor
// expired by this process, only its expired leases are swept.
func (c *multiProjectCoordinator) logUnservedOnce(slug string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.log == nil || c.unservedLogged[slug] {
		return
	}
	if c.unservedLogged == nil {
		c.unservedLogged = map[string]bool{}
	}
	c.unservedLogged[slug] = true
	fmt.Fprintf(c.log, "serve: project %s is ACTIVE but not served by single-project serve; its tasks are not run here (serve it with its own `serve --project %s` or with multi-project serve)\n", slug, slug)
}

// recoverOrphanLeases expires the stale leases of Projects no pass served
// this round: manifest verification failed, or the task's project_id names
// a Project row that no longer exists (thread 16). It never touches a
// served Project's leases — those belong to that Project's own pass —
// nor project-less work, which every pass already recovers. Single-project
// serve runs the same sweep from its collective loop, with its own Project
// counted as served (thread 22).
func (c *multiProjectCoordinator) recoverOrphanLeases(ctx context.Context, served []domain.ID) (int, error) {
	store, err := state.Open(ctx, c.cfg.DatabasePath)
	if err != nil {
		return 0, err
	}
	defer store.DB().Close()
	return wake.New(store, clock.System{}, nil).RecoverExpiredLeasesForUnserved(ctx, served)
}

func (c *multiProjectCoordinator) listServableProjects(ctx context.Context) (runnable, manifestless []project.Project, err error) {
	store, err := state.Open(ctx, c.cfg.DatabasePath)
	if err != nil {
		return nil, nil, err
	}
	defer store.DB().Close()
	all, err := project.New(store, clock.System{}).List(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range all {
		if p.State != project.StateActive {
			continue
		}
		if strings.TrimSpace(p.ManifestSHA256) != "" {
			runnable = append(runnable, p)
		} else {
			// ACTIVE with no applied manifest: the seeded
			// project_default, or a Project created but never
			// applied. It gets a worker-only pass (thread 15),
			// not a full one — intake and pipeline need a manifest.
			manifestless = append(manifestless, p)
		}
	}
	return runnable, manifestless, nil
}

func roundRobinProjects(projects []project.Project, lastSlug string) []project.Project {
	sorted := slices.Clone(projects)
	slices.SortFunc(sorted, func(a, b project.Project) int {
		return strings.Compare(a.Slug, b.Slug)
	})
	if len(sorted) <= 1 || lastSlug == "" {
		return sorted
	}
	idx := len(sorted)
	for i, p := range sorted {
		if p.Slug > lastSlug {
			idx = i
			break
		}
	}
	if idx == len(sorted) {
		return sorted
	}
	out := make([]project.Project, 0, len(sorted))
	out = append(out, sorted[idx:]...)
	out = append(out, sorted[:idx]...)
	return out
}

func runProjectOncePass(ctx context.Context, slug string, intake, pipeline, worker []string) error {
	var errs []error
	// A nil stage argv means the stage does not apply to this pass: a
	// manifest-less Project's worker-only pass has no intake or
	// pipeline (both need a manifest), so the inbox observation —
	// which also needs one — is skipped with them (thread 15).
	if intake != nil {
		if err := observeProjectInboxOnce(ctx, slug); err != nil {
			errs = append(errs, fmt.Errorf("inbox(%s): %w", slug, err))
		}
	}
	for _, stage := range []struct {
		name string
		fn   func(context.Context, []string) error
		args []string
	}{
		{"intake", runGHIntake, intake},
		{"pipeline", runGHPipeline, pipeline},
		{"worker", runWorker, worker},
	} {
		if stage.args == nil {
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := stage.fn(ctx, stage.args); err != nil {
			errs = append(errs, fmt.Errorf("%s(%s): %w", stage.name, slug, err))
		}
	}
	return errors.Join(errs...)
}
