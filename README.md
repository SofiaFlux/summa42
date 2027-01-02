# Summa42

Summa42 is an experimental local-first agent orchestration runtime. The project distinguishes the runtime (Summa42 / Cube / Box) from the **Summand** (the task-scoped cognitive worker). The current **Minimal Viable Collective (MVC)** is intentionally one Cube: one trusted Box daemon owns canonical state, policy, authority checks, scheduling semantics, external-operation commit boundaries, verification, memory, audit and resource accounting.

Read [the Vision](docs/VISION.md) for the durable Collective this MVC is meant
to validate and where it is meant to lead, the
[Company OS profile](docs/COMPANY_OS.md) for the optional layer above the
kernel, and the [design specification](docs/superpowers/specs/2026-09-14-summa42-design.md)
for the detailed technical model. [What runs today](#what-runs-today) separates
what a running Box executes from what exists only as a library.

> **Experimental status:** Summa42 is local-first, single-Cube software under active development. It is not production-ready and must not be used for unmanaged consequential workloads. Run it only where you can review its authority, policy, evidence, and containment boundaries.

## Prerequisites

- Go 1.27
- Linux and Docker only when running the optional OCI enforcement gate

## Build and start locally

Build the two binaries explicitly:

```bash
mkdir -p ./bin
go build -o ./bin/summa42 ./cmd/summa42
go build -o ./bin/summa42-box ./cmd/summa42-box
```

Initialize the local Collective once, start the Box in one terminal, then query it from another:

```bash
./bin/summa42 init
./bin/summa42-box
./bin/summa42 status
./bin/summa42 mission create "Maintain this repository safely"
./bin/summa42 mission show
```

| Command | Purpose |
| --- | --- |
| `./bin/summa42 init` | Create the local Collective home and initial state. |
| `./bin/summa42-box` | Start the single local Box daemon. |
| `./bin/summa42 status` | Query the local Box status. |
| `./bin/summa42 mission create "..."` | Set the first active Mission with an Owner signature; prints its ID for Mission-rooted Tasks. |
| `./bin/summa42 mission show` | Show the active Mission and its ID. |
| `./bin/summa42 envelope create <id> --limit N --reason "..."` | Give the Collective a budget: create a resource envelope (units are bounded requests, not money). Signed with the Owner key; the grant is recorded with its signature. `envelope set-limit` changes the limit (never below what is committed), `envelope list` shows limit and what is available. |
| `./bin/summa42 backup create <dir>` | Write a backup into an empty directory while the Box runs: a consistent database snapshot, the evidence it refers to, a manifest of hashes signed with the Owner key. Never keys, `config.json` or tokens. `backup verify <dir> --owner-public-key HEX` checks it; `backup restore <dir> --into <empty home> --owner-public-key HEX` restores it and leaves the Collective FROZEN (note: restore does not yet invalidate `PREPARED` operations or consumed approvals automatically; open card `F43`). |
| `./bin/summa42 cases [--state S]` | List workflow cases: state, current work, steps, last assessment. Reads the local database directly; `--json` for JSON. |
| `./bin/summa42 case report <case-id>` | What one case cost: assessed stages with their evidence, model calls and tokens from the call ledger, wall time, Owner interventions. Interventions are the Owner's approvals and rejections of the case's operations and Owner evidence the case cites (a manual block); cancels and restarts are not counted, and the output says so. |
| `./bin/summa42 --version` | Print the version. |
| `go test ./... -count=1` | Run the normal Go test suite. |

`summa42 init` creates `~/.summa42` by default, including the local SQLite database, evidence directory, local-development Owner/Cube keys and a `config.json` file with mode `0600`. The config contains a randomly generated 256-bit bearer token used only for the local control transport. Set `SUMMA42_HOME` to select another Collective home. `SUMMA42_CONTROL_ENDPOINT` and `SUMMA42_CONTROL_TOKEN` can override the automatically resolved endpoint/token.

The Box never loads the Owner private key during normal startup. The CLI uses it only for explicit Owner actions such as approvals and Mission creation. Only one Mission can be active; replacing or adjusting one is not yet exposed by the MVC CLI.

### Optional Azure DevOps MCP reads

The Box has **no ambient Copilot or MCP discovery**. To enable its narrowly scoped Azure DevOps read provider, install and authenticate Microsoft's local Azure DevOps MCP server separately, then set both `SUMMA42_ADO_MCP_COMMAND` (path to an executable that starts that server with the organization as its sole argument) and `SUMMA42_ADO_ORGANIZATION` before starting `summa42-box`. A small wrapper executable can be used if the installation needs fixed flags. Do not put credentials in the repository or `config.json`.

At startup, the Box checks the configured server for `core_list_projects` and `wit_work_item` and records durable capability assessments. It advertises eight read-only capabilities (`ado.projects.list`, `ado.work_item.read`, `ado.pr.list`, `ado.pr.get`, `ado.pr.org_active`, `ado.pr.threads`, `ado.pr.file`, `ado.build.status`), each with an action and parameter allowlist; `ado.work_item.read` accepts only documented read actions (`get`, `get_batch`, `list_comments`, `my`, `list_revisions`, `list_for_iteration`, `get_type`). A Task that needs one must declare that semantic name in both `RequiredCapabilities` and `AuthorityCeiling`, with a compatible enforcement level. A discovered server tool never grants Task authority by itself. This local-process integration is rated `PARTIAL`, not `ENFORCED`. ADO review votes are bound to the reviewer (`run-driver --reviewer <ado-reviewer-id>`) and to the reviewed commit.

This is a **capability primitive**, not automatic Mission execution. The default Box daemon serves local control; `summa42-box run-worker --workspace-root <directory>` explicitly starts the scheduler/executor worker with configured adapters. A Task declaration alone will not call ADO or hand an MCP session to Codex. External writes remain outside this provider and must use the protected External Operation path.

`summa42-box serve` runs the control daemon, intake, the pipeline and the worker in one process: `summa42-box serve --control --intake <run-gh-intake flags> --pipeline <run-gh-pipeline flags with --interval> --worker <run-worker flags>` (the pipeline runs a worker pass itself, so `--worker` is for a Box without the pipeline). [Running Summa42 unattended](docs/operations/running-serve.md) is the step-by-step setup with a systemd unit and a start script in `deploy/`. Each marker starts the flags of that command, unchanged; a section that is not given does not run. serve adds supervision only: a loop that stops or panics is logged and started again after a delay that doubles from `--restart-min` (1s) to `--restart-max` (1m), and the other loops keep running. Wrong flags stop serve at startup. A second serve on the same state directory refuses to start (`serve.lock`, Unix only). The supervisor, the lock and the flag checks are tested; `serve --control` was run once on a fresh Collective together with the Owner commands; serve has not yet been run against GitHub with real models, and no test here shows that two coordinators cannot publish twice (that rests on the existing effect slots).

Worker capacity comes from executor contracts: one executor must support the Task class, every required capability and the required enforcement level. A registry name does not invent semantic capabilities. Model-based GitHub issue triage is currently `UNENFORCED`; the native Copilot adapter is `PARTIAL`. Tasks demanding stronger containment remain unclaimed. An explicit Task-class route never falls back to an unrelated executor.

Reported executor usage is saved as `executor.usage.v1` evidence linked to its Attempt, including on execution failure. Missing token reports remain unknown; usage evidence does not settle monetary budgets or substitute for execution evidence.

The [self-development roadmap](docs/superpowers/plans/2026-10-07-self-development-roadmap.md) records the audited baseline and remaining stages. The [executor eligibility design](docs/superpowers/specs/2026-10-07-executor-eligibility-design.md) describes the first foundation slice. [Grounded planning](docs/superpowers/specs/2026-10-07-grounded-planning-design.md) adds pinned source preparation and independent plan review; supervised local implementation, independent candidate review and protected draft-PR publication are described below. There is no merge stage: the Owner merges.

### Grounded GitHub issue plans

Before the first planning model call, a deterministic estimator records a shadow large-work verdict (`small`, `large` or `unknown`) as evidence for calibration; it runs in shadow mode and holds nothing, measures the signed manifest scope even for a Project with `agentic: off` (the planning and review gates still ignore that scope), and `summa42-box large-work-report --mission <mission-id>` prints the estimates beside each case's recorded facts, with a case that has no record shown as a gap. `run-gh-plan` without source flags keeps the v1 planning recipe. To create a v2 plan, supply an absolute local Git repository, its GitHub identity, a full commit SHA, exact context files and allowed paths, and validation commands as JSON argument arrays. For example, after configuring the existing model flags and mission:

```bash
./bin/summa42-box run-gh-plan --mission <mission-id> \
  --model-binary <planner-wrapper> \
  --source-repo /absolute/path/to/summa42 --source-repository SofiaFlux/summa42 \
  --source-sha <full-commit-sha> --context-file internal/version/version.go \
  --allowed-path internal/version/version.go --allowed-path internal/version/version_test.go \
  --validation-command-json '["go","test","./internal/version","-count=1"]'
./bin/summa42-box run-gh-plan-review --mission <mission-id> --model-binary <reviewer-wrapper>
```

These are supervised one-shot commands using the existing CLI model protocol. The reviewer gets the original issue, exact plan and hash-bound code projection through a separate invocation. It materializes a review Task and claims a fenced Attempt before calling the model, preventing overlapping ticks from paying for the same review twice. Its attempt lease is the model timeout plus two minutes (never a fixed ceiling under the model timeout) and the call is bounded to one minute under the lease, leaving time for cleanup. A completed verdict resumes from its exact Task/Attempt manifest after interruption; normal runtime wake processing handles expired claims. ACCEPT can propose `github.issue.implement` only if the existing case grant permits both `workspace.repo.write` and `workspace.test` capabilities/actions. BLOCK holds the case. REVISE holds it too unless repairs are enabled (see [Bounded repair after REVISE](#bounded-repair-after-revise)); a legacy v1 plan must be re-planned before implementation. Review does not execute the validation commands or materialize an implementation Task. Native model invocations remain UNENFORCED; monetary accounting and worker-based model composition remain future work.

`internal/repoworkspace.Checkout` is the pinned, detached source-preparation primitive for supervised local implementation; the current general worker still creates an empty attempt workspace. Selected context files must be regular tracked UTF-8 files; symlinks, submodules, path traversal and context exceeding 32 files or 256 KiB are rejected. Allowed paths are exact file names, including explicitly permitted new files.

### Command Code backend

Command Code (`cmd`, plan Go: CLI only, no API) is selected with `--model-commandcode=<model id>` (or `--review-model-commandcode`); the binary defaults to `cmd`. The adapter builds the whole argv itself (`--skip-onboarding -t -p -m <id> --output-format json --permission-mode plan --max-turns 4 --no-session --safe-mode --no-skills --no-auto-update`; the first two stop cmd asking, in the fresh scratch directory of a fresh model user, whether to trust the location and whether to run taste analysis) and refuses `--model-arg` with it, because `cmd` takes the last of repeated options and accepts unknown ones, so operator arguments could drop plan mode or name a second model. A `cmd`-like binary (`cmd`, `cmdc`, `commandcode`, `command-code`) without `--model-commandcode` is refused. Each call runs in a fresh scratch directory under the model user's `~/tmp`, so one call cannot leave project config for the next. The prompt goes on stdin. The adapter reads the last NDJSON `result` line; an error result, a missing or empty answer, a rate limit or a non-zero exit fails the stage closed. Model output is capped at 64 MiB. Token usage is logged. The login is `~/.commandcode/auth.json`, the only Command Code file `scripts/setup-model-user.sh` offers to copy. **Plan mode is not a sandbox:** the model can still read files the model user can read (including the copied CLI logins) and fetch web pages. What keeps the Box's secrets away from it is the separate OS user, not plan mode.

### Harness profiles

`--model-profile=<name> --model-name=<id>` (and `--review-model-profile`/`--review-model-name`) run any other harness through a *profile*: the whole argv, how the prompt is delivered (stdin, one stdin JSON line, or argv up to 100 KiB) and how the answer is read (text, one JSON object, or the last matching JSON line). `--model-arg`, `--model-commandcode`, `--model-zdr` and `--model-allow-paid` are refused with a profile, for the reason given for Command Code below. Built in: `agy`, `claude`, `codex`, `copilot`, `opencode`, `ollama`. Each profile declares the argument run that keeps the harness read-only (`read_only`) or that it has no tools (`no_tools`), and a validator refuses auto-approve style options (`yolo`, `allow-all`, `bypass`, accept-edits modes). That is a tripwire; the boundary is still the separate OS user. Confirmed live on 2026-10-26: `claude`, `copilot` (`--model-name=auto`), `opencode`, `ollama`. `agy`'s success result and `codex` (over its limit until 2026-11-21) are unconfirmed. The model user cannot run CLIs installed under a 0750 home: only `ollama` ran as `summa42-model` here.

A profile may set `max_prompt` (bytes): a longer prompt is refused before the call. `agy` has 110000 because it silently truncates long input (about 119 KB kept, with a note telling the model to fetch the rest with commands, which plan mode denies, so the answer comes back empty). Keep the prompt under it by lowering the planner context with `--context-max-bytes` (e.g. `80000`; default is the 256 KiB maximum).

Adding a harness is data, not code. `summa42-box model-profile-draft --binary=<tool> [--help-args=<sub>]` runs `<tool> --help` as the model user, asks the configured model for a profile, validates it and stores it in `$SUMMA42_HOME/model-profiles/pending/` (inert). Read it, then run `summa42-box model-probe --model-profile=<name> --model-profile-dir=<pending dir> --model-name=<id>` (one live request, answer parsed), a passing probe leaves `<name>.probed` (a hash of the profile bytes) beside the draft, and `summa42-box model-profile-adopt --name=<name> --yes` installs the profile in `$SUMMA42_HOME/model-profiles/` only if that stamp matches the file as it is now (an edit after the probe means probing again). Profile files there must be regular files owned by the Box user and not writable by others, may not reuse a built-in name, and reject unknown fields. A drafted profile is never active until you adopt it.

Free models only by default: `poolside/laguna-s-2.1-free`, `reflection/beam:free`, and `stealth/glyph-cluster:free` (100 requests a day, reset at 02:00). Any other id spends the plan's monthly pool and needs `--model-allow-paid` / `--review-model-allow-paid` (env `SUMMA42_ALLOW_PAID_MODELS=1`). `--model-zdr` (env `SUMMA42_MODEL_ZDR=1`) sets `CMD_ZDR=1`; the free models have no zero data retention, so it is refused with them. Use a paid ZDR model for private sources such as ADO. `scripts/call-worker.py --backend commandcode --model <id>` applies the same rules with `--allow-paid-models` and `--zdr`. Run directly from a shell, `call-worker.py` is not isolated: it runs as you and sees your files and logins. Isolation applies only when the Box launches it as the model user.

Suggested mapping: producer (triage, plan, implementation) `reflection/beam:free`; reviewer (triage review, plan review, code review) `poolside/laguna-s-2.1-free`. Glyph Cluster's daily limit runs out within hours of a live loop. The reviewer must be a different model from the producer. The free deals last "while capacity lasts" and change without notice (MiniMax M3.1 Flash was withdrawn on 2026-10-23). A quota, rate limit or withdrawn model fails the call as "unavailable": the case stays ACTIVE and the next pass retries, so a withdrawn model stalls the loop until you change it.

Source preparation sets `GIT_NO_LAZY_FETCH=1`, so missing partial-clone objects fail offline instead of being fetched; a recent Git (2.45 or newer) is not required. Checkout copies and dissociates object storage; it does not borrow writable objects from the source. These Git controls prepare data and do not provide an execution sandbox for future tests or implementation tools.

### Supervised local implementation

After an authorized ACCEPT from `run-gh-plan-review`, `run-gh-implement` can prepare an actual local candidate:

```sh
mkdir -p /absolute/path/to/attempts
./bin/summa42-box run-gh-implement --case <case-id> \
  --source-repo /absolute/path/to/summa42 \
  --workspace-root /absolute/path/to/attempts --model-binary <implementation-wrapper>
```

The wrapper follows the existing stdin/stdout JSON protocol and returns `{"summary":"…","edits":[{"path":"file.go","content":"complete UTF-8 contents","delete":false}]}`. Models propose complete-file edits; deterministic code enforces the owner-selected paths, prepares a fresh pinned checkout and creates a local commit. Each claimed Task/Attempt records the exact plan/review/source citations, candidate/tree/diff identity and real results of owner-supplied validation argv. Concurrent calls return busy; completed calls return the same saved evidence. Execution results are indexed before completion, so a failed completion save resumes under the same live fence without another model/test call; an expired staged run requires operator recovery. The source repository’s observed Git/data state must remain unchanged during execution. Validation failure stays visible in the record and CLI exit status. Task completion remains awaiting independent code verification.

Validation commands execute model-written code (for example a test the model added runs under `go test`), so they run as a second dedicated OS user, **`summa42-validate`**, never as the Box user and never as the model user. The validation user has no credentials and no CLI logins, and it cannot read the model user's home (mode 0700), so candidate code can neither steal the model CLIs' logins nor poison their configuration for the independent code review. Configure it with `--validation-user` or `SUMMA42_VALIDATION_USER`; it is required, and `run-gh-implement` (and the pipeline's implement stage) refuses to run without it. It must exist and differ from the model user, the Box user and root. The Box streams the committed candidate (`git archive <candidate sha>`, no `.git`; the Box first writes `* -export-ignore -export-subst` into the checkout's `.git/info/attributes`, so an in-tree `.gitattributes` cannot hide or rewrite files) to the validation user through the same launcher as every model call (`internal/modelrun`). The streaming limit is 5 minutes. A script running as that user unpacks it into a private scratch directory under `~summa42-validate/tmp/run.XXXXXX` (created with `mktemp`, removed afterwards, stale ones swept on the next run) and runs each command there with a clean environment (private HOME, TMPDIR and GOMODCACHE inside the scratch directory, `GOPROXY=off`, `GOTOOLCHAIN=local`, no inherited variables), a 2 GiB file-size limit (only a guard against a runaway single file; the compiler's package archives alone are several MiB) and a per-command timeout, **10 minutes by default**, set with `--validation-timeout` or `SUMMA42_VALIDATION_TIMEOUT` (the overall run is still bounded by the implementation lease). It prints one JSON document with per-command exit code, timeout flag, duration and the first 16 KiB of combined output. The Go build cache is per-run, inside the scratch directory, and removed with it; no persistent cache is shared across candidates. The Box validates the reply strictly (exactly one document with nothing but whitespace after it, one result per command) and keeps recording the evidence. If a validation is cancelled, the script kills the running command's process group before removing the scratch; and after every validation run, whatever the outcome or cancel, the Box runs `sudo -n -u summa42-validate /bin/kill -KILL -1` (best effort, logged) and removes that user's scratch directories, so nothing the candidate left running survives (validation runs are serialized across Box processes by an exclusive file lock, `--validation-lock` / `SUMMA42_VALIDATION_LOCK`, default `validation.lock` next to the state DB, so one Box's sweep never kills another's run; Boxes with different state directories that share `summa42-validate` must point at the same `--validation-lock`). **Toolchain:** `SUMMA42_VALIDATION_TOOLCHAIN_DIRS` (colon-separated absolute directories, put in front of the fixed PATH `/usr/local/bin:/usr/bin:/bin`) must point at a Go toolchain that `summa42-validate` can execute. Because validation uses `GOTOOLCHAIN=local`, it has to be the version the repository needs; for this repository that is go1.27.x, for example installed under `/usr/local/go1.27` (`SUMMA42_VALIDATION_TOOLCHAIN_DIRS=/usr/local/go1.27/bin`). `/usr/bin/go` is usually older, and the Box owner's toolchain under their home is not reachable by the validation user. `scripts/setup-model-user.sh --toolchain-dirs DIRS` (or the variable) checks that `go version` works as `summa42-validate`. The Box's own PATH is never used. Go module downloads are disabled and the module cache starts empty: a repository that needs dependencies should vendor them (`vendor/` is used automatically), because an owner-supplied module cache under the Box home is not readable by the validation user. A prepopulated cache that the validation user can read can still be supplied by an explicit argv, for example `["env","GOMODCACHE=/srv/gomodcache","go","test","./..."]`. Commands cannot run `git` against the candidate (the tree has no `.git`). The scratch copy is separate from the Box's checkout, so a command cannot change the committed candidate. Residual risk: candidate code can tamper with its own validation result (never with the Box's files or the model's logins). Recorded validation results are therefore not proof: the code-review prompt tells the reviewer so, and a pass counts only together with the reviewer's own reading of the tests and changed code. The independent code review and the Owner's approval are the real controls. This slice does not accept code or publish; publication is a separate step. **Agentic OCI mode (`M1A`, partly wired):** when a Project manifest enables `agentic: required|preferred` with an audited `@sha256:` sandbox image, Step-1 implementation attempts to run inside an `--network=none` + Unix-socket-proxy container whose writes are intended to stay confined to `/workspace` and `/tmp` and whose commits return via offline Step-2 `/out/candidate.bundle` + `git fsck --strict`. The agent receives the accepted plan as a read-only file mounted at `/task/plan.md` (named by `SUMMA42_PLAN_PATH`), and so do fan-out children; on a repair after a code review REVISE, that file instead holds one JSON document with the plan, the untrusted-data note and the reviewer's reasons as `prior_reviews`, so the agentic repair sees why the earlier candidate was sent back. Model requests leave only through the proxy's `api.anthropic.com` route (`/v1/messages` and `/v1/messages/count_tokens`), which injects the Box-held OAuth token and `anthropic-beta: oauth-2025-04-20`. Set `SUMMA42_OAUTH_CRED_FILE` to that private (`0600`) OAuth credential JSON, the same file `agentic-proxy-serve --oauth-cred-file` takes; for an agentic Project, `run-gh-implement` and the pipeline's implement stage refuse to start when it is unset, missing or not private, in `required` and `preferred` mode alike. The proxy refuses any provider route without a credential (only the `agentic-probe` and `agentic-proxy-check` diagnostics run an explicit no-credential route), and `agentic-proxy-serve` requires `--oauth-cred-file`. Agentic candidates still run host validation (`summa42-validate`) until `M9-T1`. Workspace ownership handoff and cleanup for the agent UID are implemented. A real-daemon end-to-end test suite (`F12`: the agent builds, tests and commits a Go module through a scripted provider route, no credential is reachable inside, and only allowlisted hosts are reachable) runs under `-tags=oci` in the `oci-acceptance` CI job, against a real Docker daemon and the sandbox image built from the tree, together with the egress probe. No run against a live model provider has been recorded, and `realhost` verification for `teb` / agentic paths remains open (`C5`/`C6`). The `F12` tests do not cover the registry or mediated-fetch paths. Other unit tests use a fake `docker`.

### Independent local code review

After `run-gh-implement` records a candidate, run a separately configured reviewer:

```sh
./bin/summa42-box run-gh-code-review --case <case-id> \
  --source-repo /absolute/path/to/repository --model-binary <review-wrapper>
```

The wrapper receives the original issue, exact accepted plan/context, implementation evidence and complete before/after contents and modes for every changed file. It returns only `{"verdict":"ACCEPT","reason":"…"}` (or `REVISE` / `BLOCK`). Projection is limited to 64 changed paths and 512 KiB total file contents; oversized or non-text changes are rejected rather than truncated. Configure a reviewer independently from the implementation wrapper; the system provides a separate invocation and Task/Attempt, not proof of different provider identity.

A plan, an implementation (its summary and every file it changes), a triage stage-2 rationale and a review reason are refused when they contain invisible or bidirectional control characters, control characters other than tab and line breaks, or invalid UTF-8 (`internal/texthygiene`); such a character must be written as an escape sequence. This also refuses an emoji joined with a zero-width joiner. The check is a tripwire against text that displays one thing and contains another. Reviewer prompts pass producer text as separate JSON data fields declared untrusted by `question`, and `texthygiene.ScanRoleDirectives` scans producer text (triage rationale, plans, implementation summaries, command outputs, and changed files) against a deterministic pattern list (`RoleDirectiveRules`, bounded to 8 findings), surfacing matches in `hygiene_findings` for the reviewer to answer and recording a `reviewer_directed_instruction` containment signal (`StepWarn`). This is a tripwire, not a proof.

A claimed authority-free review Task shares the original Mission/resource envelope. Its attempt lease is the model timeout plus two minutes, so a slow but healthy model call is never cut off by its own lease. Verdict evidence binds the exact Case/Work, implementation evidence/hash and candidate, and review Task/Attempt/fence. Interrupted completion/acceptance resumes the saved result; an expired staged review requires operator recovery. Completed reviews are reused, and tests are not rerun. Source/candidate drift or a changed issue revision/grant blocks completion/acceptance.

Only `ACCEPT` together with all passing recorded owner validations accepts the implementation Task. `REVISE` / `BLOCK` or failed validation returns a held JSON result and a nonzero CLI status, keeping implementation awaiting verification. The Case stays on the implementation Work, so a future publication stage must explicitly consume its exact acceptance. No automatic reimplementation or publication is performed by this command. Native wrappers remain trusted and UNENFORCED; drift checks do not provide an atomic filesystem lock or a hostile-host sandbox.

### Bounded repair after REVISE

`run-gh-plan-review` and `run-gh-code-review` take `--max-repairs N` (default 0: every REVISE holds the case, as before). `run-gh-pipeline` passes its own `--max-repairs` to both, default 2. With repairs left, a REVISE continues the case instead of holding it:

- a plan review REVISE moves the case to plan repair work (`github.issue.plan.repair`); the planner writes a new plan for that work and gets the reviewer's reasons as `prior_reviews`; the new plan gets a new plan review;
- a code review REVISE moves the case to new implementation work; the implementer produces a new candidate from the same accepted plan, with the reviewer's reasons as `prior_reviews`; the new candidate gets a new validation and a new code review.

Repairs are counted per case over both kinds; with the default the third REVISE holds the case. A repair is an ordinary step: the case's step limit and budget stop it like any other continuation. BLOCK always holds, and so does a replacement reviewer's verdict. Every repair is new work with a new work ID, and Tasks, candidates, validation results and verdicts are bound to their work ID, so nothing recorded for the rejected attempt counts for the new one (`TestRepairCannotReuseOldAcceptance`). The reviewer's reasons reach the producer as data that the question declares untrusted; they passed the hidden-character check when the verdict was recorded. This was tested with scripted model answers over the real services; it has not yet run with real models. `scripts/requeue-revise.py` remains for a case that is held after its repairs.

### Supervised candidate publication

After the independent code review accepts the passing candidate, an owner may explicitly grant both `github.repo.publish` and `github.pr.create` capabilities **and actions** on the current Case, then invoke:

```sh
./bin/summa42-box run-gh-publish --case <case-id> \
  --source-repo /absolute/path/to/source --base-branch main \
  --repository owner/repo --credential-file /absolute/path/to/private-token
```

The token file must be a regular private file (0600 on Unix). Repository selection must match the Case and accepted plan. Publication runs through policy, approvals and resource reservations, using separate protected branch and PR effect slots. Costs are bounded GitHub write-request units (three for branch objects/ref, one for the PR), not a currency charge. No approval is fabricated by this command.

The managed branch is `summa42/issue-<number>-<work-hash>`. The per-file API path exports at most 64 regular UTF-8 files and 256 KiB of new contents, preserving executable modes and deletions; a larger candidate in a Project configured for `auto` publication, or any candidate in a Project configured for `git_push` publication or greenfield work, has a create-only `git push` publication path (`--force-with-lease` with an all-zero expected value, so a branch created concurrently is refused rather than fast-forwarded); `api` and unset modes never fall back to push (greenfield work always pushes, whatever the mode says). Implement and review share one candidate cap (64 paths / 512 KiB by default) and one byte measure (contents before plus after, so `max_diff_bytes` means review bytes). A signed manifest may raise `max_diff_bytes` to at most 2 MiB; above 512 KiB the candidate is reviewed in deterministic whole-file chunks (at most 15) plus one integration call, the Box computes the verdict from the chunk verdicts, and ACCEPT requires every chunk and the integration call. Raising the limit is not consent to push. In multi-Project `serve` the 10-minute pass timeout still cuts a long chunked review until `F32`. Greenfield grounding pins the whole tree of an empty or scaffold-only repository (at most 32 entries and 256 KiB of readable contents; sensitive, binary and non-regular entries are listed without content), the plan names its own allowed paths within the Owner's prefixes or exact paths; plan review re-checks only the manifest's greenfield mark, while implement, code review and publication re-check both the pinned tree and the mark. Only ordinary unsigned single-parent commits are supported; a conflicting branch is held. The base branch must remain at the accepted base SHA. A deterministic marker binds the draft PR to the exact head, base, repository and evidence.

Policy-required approval produces `held: true` with the exact operation and approval IDs and a nonzero exit. Approve that bound request while it is open (24 hours), then rerun the command. Within the live lease it resumes the same Attempt and prepared operation; after the lease is lost, the next Attempt prepares a new operation in the same effect slot that can adopt the same approval (`F38`–`F40` track edge cases where an `APPROVED` request with under 15 minutes left is replaced, or an approval outlives its Task up to 24 hours). Branch and PR may require separate approvals. Concurrent dispatch claims still permit one write.

A lost write acknowledgement yields `pending: true` and a nonzero exit. Outcome lookup is read-only; an absent branch/PR does not prove that a delayed write cannot appear. Repeated calls retain the live claim (`busy: true`); after lease recovery, protected slots reconcile uncertain effects without blindly duplicating them. Confirmed effects are staged as an immutable receipt before completion. Interrupted completion can resume under the same live fence; expired staged receipts need operator recovery. Completed replay returns the historical receipt under current authority, rather than asserting ongoing remote PR health.

The publication Task stays `AWAITING_VERIFICATION` and the case moves to `READY_FOR_VERIFICATION`. There is no merge stage: the Owner reviews and merges the draft PR. The adapters mediate their own GitHub effects as ENFORCED; they do not sandbox hostile repository execution. No live Summa publication was used to validate this slice.

### Holding cases by hand

`./bin/summa42-box block-cases --reason <why> <case-id>...` is the Owner's manual stop. It moves ACTIVE cases to BLOCKED through the same assessment path a stage uses (one `workflow_assessments` row per case). It first stores one `summa42.owner.case_block` evidence object with the reason and the case list, and every assessment cites it. It prints one JSON line per case and exits non-zero if any case was not ACTIVE or could not be blocked. A case that belongs to an inactive mission cannot be assessed, so it cannot be blocked this way.

`./bin/summa42-box cancel-tasks <task-id>...` moves ELIGIBLE tasks to CANCELLED with a `TASK_CANCELLED` execution event, one JSON line per task. A task that is not ELIGIBLE is reported and left alone, and the command then exits non-zero.

### Automated GitHub pipeline

`run-gh-intake` observes issues and creates cases; it stays a separate command. `--once` runs a single observe pass; otherwise it polls. `--grant-capability` and `--grant-action` define what each case is granted (each `--grant-action` must also be a `--grant-capability`, and `github.issue.read` is required). `--bot-login` names the GitHub App login whose comments must not create new issue revisions. Once an issue has a recorded revision, a new one is opened only when a `--maintainer` login comments on it or its content changes (title, body, labels, assignees). A comment by anyone else, a deleted comment or a reference from another issue moves GitHub's `updated_at` but not the revision. To send an issue through again, a maintainer comments on it or edits it; reopening alone does not. Prefer `--credential-file` over the deprecated `SUMMA42_GITHUB_TOKEN_FILE`.

`run-gh-pipeline` replaces the former reconciler. It advances the mission's cases through triage, plan, plan review, implementation, code review and draft-PR publication, either once (`--once`) or repeatedly (`--interval`):

```bash
./bin/summa42-box run-gh-pipeline --mission <mission-id> --interval 1m \
  --model-binary <producer-wrapper> --review-model-binary <reviewer-wrapper> \
  --source-repo /absolute/path/to/summa42 --source-repository owner/repo \
  --source-sha <full-commit-sha> --workspace-root /absolute/path/to/attempts \
  --allowed-prefix internal/ --validation-command-json '["go","test","./...","-count=1"]' \
  --repository owner/repo --base-branch main --credential-file /absolute/path/to/private-token
```

- The producer (`--model-*`) and reviewer (`--review-model-*`) are configured separately.
- Model answers can take minutes: `--model-timeout` / `--review-model-timeout` default to 30m. Every lease that wraps a model call is derived from it (plan/code review: timeout + 2m; implementation: timeout + every validation command's timeout and kill grace + the 5m archive cap + a margin; triage worker: timeout + 5m), as are the pipeline stage timeouts, so a slow but healthy call is not cut off. `scripts/call-worker.py` defaults `--timeout` to 25m across all fallbacks, inside the Box timeout. Crash recovery of a stuck attempt therefore waits up to the derived lease.
- `--allowed-prefix DIR/` lets the model select files per issue within a directory; it excludes `--allowed-path`, which fixes exact files for every issue. `--context-file` supplies exact context.
- `--greenfield` requests greenfield grounding for an empty or scaffold-only repository: the whole tree at `--source-sha` is pinned as the context and the plan names its own allowed paths (1 to 64), narrowed by `--allowed-prefix` or fixed by `--allowed-path` when those are given. The flag alone grants nothing: planning refuses unless the signed manifest marks the repository `sandbox.greenfield`, and manifest mode emits the flag from that mark, and manifest mode (`--project`, `serve`) supplies the base commit itself (below), so greenfield planning runs there too. A tree that outgrows the scaffold bounds falls back to a configured prefix or exact selection, or refuses.
- **Manifest mode base commit.** With `--project <slug>` (and in `serve`), the pipeline's `--source-sha` is the tip of the manifest repository's `base_branch` in its `local_path`, resolved fresh on every pass; there is no fetch and no `HEAD` fallback, so keeping that clone's `base_branch` up to date stays the Owner's job. A missing branch or an unreadable clone fails that Project's pipeline pass only: other Projects, and in single-Project `serve` the control, intake and worker loops, keep running.
- **Model and reviewer users (required).** Model processes never run as the Box owner. Producer commands (`run-worker`, `run-gh-plan`, `run-gh-implement`, and `run-repo-*` aliases) need `--model-user <user>` or `SUMMA42_MODEL_USER`. Reviewer commands (`run-gh-triage-review`, `run-gh-plan-review`, `run-gh-code-review`, and `--review-model-user` on `run-gh-pipeline`, plus the worker's Copilot reviewer) run as a **distinct** reviewer user (`SUMMA42_REVIEW_MODEL_USER`), pairwise distinct by username, UID, and `HomeDir` from the producer user, `SUMMA42_VALIDATION_USER`, the Box owner, and `root` (`summa42-box` itself has no default for these accounts and fails closed when `SUMMA42_MODEL_USER` is set; standalone review commands, `serve` global probe registration, and `COPILOT_GITHUB_TOKEN` env scope checks have open hardening cards `F35`–`F37`; `scripts/setup-model-user.sh` and `deploy/serve.env.example` default to `summa42-model`, `summa42-review`, and `summa42-validate`). Before launch, `internal/modelrun` probes secret paths and cross-role home unreadability (`test -r` and `test -x`). Every model call runs with `Scratch: true` inside a Box-chosen scratch directory under that role's `~/tmp/run.s42.<hex>`; under systemd with `Delegate=yes` in `deploy/systemd/summa42-serve.service`, calls run in per-call cgroup v2 subtrees so descendants are killed cleanly and scratch directories are removed immediately on exit or cancel (hosts without cgroup v2 delegation fall back to per-call `-pgid` + `/proc` checks, where `setsid()` + `cd /` + `env -i` daemons are contained only under delegated cgroup v2, and if the Box itself is killed with `SIGKILL` scratch cleanup waits for the day-old sweep). Run `sudo scripts/setup-model-user.sh` once (open card `F34` for allowlist scope auditing; pass `--summa-home DIR` if your Summa42 home is not `~/.summa42`, `--db` / `--evidence` override `config.json`) to create `summa42-model`, `summa42-review`, and `summa42-validate` (`0700` homes, validated `/etc/sudoers.d/summa42-{model,review,validate}` with `!log_allowed`), lock `~/.summa42` and `~/.config/gh` to `0700`, audit copied login JSON payloads and Copilot `gho_` GitHub OAuth scopes via `X-OAuth-Scopes` (dropping write-scoped or unverified logins and purging stale over-scoped files on re-run without blocking `.copilot/mcp-config.json`), and prove no dedicated user can read Box secrets or cross-role homes. Root never reads, writes, or changes anything inside any dedicated user home after `useradd`.
- **sudo log and `ps`.** The drop-ins contain `Defaults>summa42-model !log_allowed`, `Defaults>summa42-review !log_allowed`, and `Defaults>summa42-validate !log_allowed`, so commands run as these users are not written to the sudo log (journal), and allowlisted variable values travel in the environment (`--preserve-env`), never on argv. The Copilot and `agy` prompts are still process arguments, visible in `ps` to local users for the duration of a call; use a single-user host.
- **WSL.** On WSL the isolation is incomplete while Windows interop is on and `/mnt/c` is world-readable: the model user can read Windows files (for example the Windows `gh` token) and start Windows executables. The setup script detects WSL and prints a clear warning; it neither refuses nor edits `/etc/wsl.conf`. To close the gap set `[interop] enabled=false`, `appendWindowsPath=false` and `[automount] options="metadata,umask=077,fmask=077"` in `/etc/wsl.conf`, then `wsl --shutdown`. That also turns interop off for your own shell. To keep interop for yourself (browser logins), run the Box in a systemd unit that cannot see Windows instead: `sudo systemd-run --unit=summa42-loop --uid=$USER -p InaccessiblePaths=/mnt/c -p InaccessiblePaths=/run/WSL <Box command>`. The model users are started by the Box inside the unit and inherit the hidden paths; verified on 2026-10-26 (both users: `/mnt/c` unreadable, `cmd.exe` not startable, with `/run/WSL` hidden because its interop sockets are world-writable). Plain Linux with the dedicated user is the supported target.
- Model processes get a minimal environment (PATH, LANG, the model user's own HOME and TMPDIR plus the names you list with `--model-env` / `--review-model-env`); GitHub and `SUMMA42_` credentials are rejected as variables and, because the model runs as another user, the Box's credential files are unreadable to it. Allowlisted values are passed in the launcher's environment, not on argv, but the model can read them, so list only variables meant for the model. Prompts are sent on stdin. The optional router `scripts/call-worker.py` fails closed (non-zero exit, empty stdout) and uses OpenRouter only when opted in (`--allow-remote` or `SUMMA42_ALLOW_REMOTE_MODELS=1`); it runs as the model command, so its `~` paths are the model user's.
- The pipeline ends at a published **draft PR**; the case moves to `READY_FOR_VERIFICATION` and the Owner merges. No merge or issue-closure stage exists.
- Each tick first runs recovery (lease handling and external-operation reconciliation), skipping foreign and in-flight operations. Policy-required approvals still hold the case until the Owner approves.

Every `run-gh-*` command also has a `run-repo-*` alias (for example `run-repo-pipeline`, `run-repo-intake`).

### Operational notes

- Several `summa42-box` processes may share one local SQLite database (`_txlock=immediate`); recovery runs at worker start and on every pipeline tick.
- Validation runs as the `summa42-validate` user with a private module cache and a per-run Go build cache, both inside its scratch directory and removed with it, and a per-command timeout of 10 minutes by default (see above).
- Git source preparation uses `GIT_NO_LAZY_FETCH=1`.
- Supervised publication always creates **draft** pull requests. Nothing in Summa42 marks them ready or merges them.
- Native execution (including model wrappers) is UNENFORCED. OCI TEB is partly wired into `run-gh-implement` (proven in CI against a real Docker daemon with a scripted model provider, not with a live model; open cards below), while the MCP adapter and capability Session remain primitives that are not wired into execution.

### Verify isolation on a real host

The tests use fakes. After `sudo scripts/setup-model-user.sh` on the real host, check the isolation yourself, as the Box owner (needs real sudo; the Windows/WSL gap is warning-only):

Steps 3–6 and the probe check of step 8 are automated (as the Box owner, after the setup script): `S42_TOOLCHAIN=/usr/local/go1.27/bin go test -tags realhost -run RealHost -v ./internal/repoworkspace`. Under delegated cgroup v2, model calls clean up child processes and remove scratch directories on exit or cancel; in `-pgid` fallback a `setsid() + cd / + env -i` child can escape, and if the Box itself is killed with `SIGKILL`, scratch cleanup waits for the day-old sweep and the `call-*` cgroup directory remains. No `realhost` test exists yet for `teb` or agentic implementation. One real model call (Command Code, free model, as `summa42-model`): `S42_CMD=/opt/summa42-node/bin/cmd go test -tags realhost -run RealHost -v ./internal/ghtriage/climodel`. Model binaries must be outside your home and executable by the model user, for example root-owned copies under `/opt` with `node` linked into `/usr/local/bin` (the model PATH is fixed).

1. Run `sudo scripts/setup-model-user.sh` and confirm it exits 0. Then, for all three dedicated users (`summa42-model`, `summa42-review`, `summa42-validate`), confirm each secret is unreadable. Each of these prints `1`:
   ```sh
   for u in summa42-model summa42-review summa42-validate; do
     for f in ~/.summa42/keys/owner.key ~/.summa42/config.json ~/.summa42/github_token ~/.summa42/gh-app.pem \
              ~/.summa42/discord_auth.json ~/.config/gh/hosts.yml "$DB" "$DB-wal" "$DB-shm" "$EVIDENCE_DIR"; do
       [ -e "$f" ] && { sudo -n -u "$u" -- /usr/bin/test -r "$f"; echo "$u $f $?"; }
     done
   done
   ```
2. Cross-role homes are unreadable: `sudo -n -u summa42-validate -- /usr/bin/test -r /var/lib/summa42-model`, `/var/lib/summa42-review`, `summa42-review` reading `/var/lib/summa42-model`, and `summa42-model` reading `/var/lib/summa42-review` all print exit `1`. `ls -ld /var/lib/summa42-model /var/lib/summa42-review /var/lib/summa42-validate` show `drwx------`. `sudo ls -A /var/lib/summa42-validate` shows no `.claude`, `.codex`, `.gemini`, `.copilot` or `.config`.
3. Run one model call and confirm the first stderr line is `__S42_PGID=<n>` and is stripped from the output (for example run `summa42-box run-repo-triage-review` on a test case with `strace -f -e trace=write` or a debug log). Confirm `sudo` prints no warning before it (hostname resolution); if it does, the warning is passed through and the marker is still found.
4. Start a long model call, cancel it (Ctrl-C or kill the Box process), and confirm `ps -u summa42-model` is empty within about 15 s.
5. Run validation with a real `go test ./...` on a small Go repository. With `SUMMA42_VALIDATION_TOOLCHAIN_DIRS` set to a Go 1.27 bin directory that `summa42-validate` can execute, it must pass; the cache is per-run and removed afterwards.
6. Kill the Box during a long validation command (for example `sleep 600` as the command) and confirm `ps -u summa42-validate` is empty and `/var/lib/summa42-validate/tmp` has no `run.*` directory afterwards. Also let a validation finish and confirm the sudo-driven `kill -KILL -1` left nothing behind.
7. Copilot executor: runs as `summa42-review` with MCP config loaded from `/var/lib/summa42-review/.copilot/mcp-config.json`; confirm the cwd is `/var/lib/summa42-review/tmp/run.*` and the directory is removed immediately afterwards.
8. Probe negative control: `chmod 0755 ~/.summa42 ~/.summa42/keys` temporarily, then confirm the next model command refuses with "user ... can read". Restore 0700 afterwards. Repeat with `chmod 0755 /var/lib/summa42-model` and `chmod 0755 /var/lib/summa42-review`.
9. `sudo -l -U "$USER"` shows only `(summa42-model)`, `(summa42-review)` and `(summa42-validate)`. As the Box user, `sudo -n -u root true` fails.


## Emergency controls

The Owner has two controls that do not depend on a running Box. Like `summa42 policy upgrade` they write the local state directly, so they work when only `run-*` workers are running or when the Box hangs. Every change is signed with the Owner key, checked against the Owner's stored public key, accepted only within five minutes of signing, and recorded once in an immutable audit trail together with its signature.

| Command | Effect |
| --- | --- |
| `summa42 emergency status` | Show the break glass state, the dead man switch state, the last Owner heartbeat and when safe mode would begin. |
| `summa42 emergency freeze --reason "..."` | Break glass: revoke every active Attempt lease and capability session and refuse new ones. Each revoked lease gets a `LEASE_REVOKED` execution event. |
| `summa42 emergency resume --reason "..."` | Lift break glass. Revoked Attempts stay revoked; their Tasks are ELIGIBLE again. |
| `summa42 emergency heartbeat [--timeout 168h]` | Record that the Owner is present. `--timeout` sets the Owner horizon. |

**Break glass** refuses new Attempt leases inside the leasing transaction and refuses the prepare and dispatch of external operations and every capability call. It does not signal processes: a model or validation command that is already running ends by its own timeout, and whatever it then tries to record or commit is refused.

**Dead man switch.** The Owner horizon is how long the Collective works without a heartbeat. The default is seven days. It is the Owner's setting: it does not depend on lease durations, and starting a process never changes it. Past the horizon the Collective is in safe mode: no new Attempt leases and no new external operations, while expired-lease recovery and read-only reconciliation of operations already in flight continue. `summa42 emergency heartbeat` ends safe mode.

Upgrading from a version that derived the timeout from the lease duration: the migration sets the horizon to seven days, clears a safe mode that the derived timeout caused, and counts the upgrade as a heartbeat.

Limits to know:

- With `LOCAL_DEV_FILE` custody the Owner key is in `~/.summa42`, so a native executor running as the Box user could sign these commands. Model and validation processes run as other OS users and cannot read the key.
- Safe-mode notifications (`safe-mode` and `safe-mode-soon`) are emitted only through the optional Discord webhook (`internal/notify`) and are off unless `run-notifier` or `serve --notify` is running; `safe-mode` and `frozen` are the only two messages sent past the external-operation boundary, because a stopped Collective dispatches no operation (Owner decision, `F44`). Otherwise run `summa42 emergency status` or watch for stages failing with "safe mode".
- There are no commands yet to quarantine a Cube or to clear an Attempt's contained state; both exist only as library calls.

## What runs today

On the autonomy ladder in the [Vision](docs/VISION.md#where-this-leads) the implementation is at **A1**: it takes a maintainer's GitHub issue to a draft pull request, and the Owner approves each publication and merges. Since the 2026-10-21 remediation one issue has completed that path (#115, pull request #131). A2 (merge under a standing delegation) was implemented once and reverted on 2026-10-21; A3 is not started.

| Area | State |
| --- | --- |
| Task/Attempt leasing and fencing, external-operation boundary, approvals, policy, resource ledger, evidence, verification, audit | Runs |
| GitHub issue intake, triage, plan, plan review, implementation, validation, code review, draft-PR publication | Runs (supervised) |
| Collective work queue board (`internal/board`, `summa42 board`) | Runs: synced by GitHub intake and local Markdown inbox (`$SUMMA42_HOME/projects/<slug>/inbox/`, `summa42-box run-inbox-intake`), moved by pipeline transitions with assessment evidence (no external effects) |
| Projects (`internal/project`, `summa42 project`): Owner-signed manifests, child envelopes, scoped pause/archive, fair multi-Project `serve` | Partly wired: manifest mode (`--project`, `serve`) resolves the base commit per pass from the local clone (below); a case belongs to the Project that registered it, and a pipeline scoped with `--project-id` picks and accepts only its own Project's cases (`F50`); multi-project `serve` has more open cards: a long step is cut by the pass timeout (`F32`), and `PAUSED` enforcement, the signing prompt and board sync have gaps (`F29`, `F31`, `F33`); legacy rootless envelopes belong to the default Project (`F30`) |
| Azure DevOps PR observation, review and reviewer vote | Runs (supervised) |
| Field feedback collection, sanitization and governed emission | Runs, off by default |
| Break glass and dead man switch | Run; Owner commands above. Break glass is checked when an Attempt is leased, on every external operation and capability call, and by the model launcher: no model or validation process starts while the Collective is FROZEN, and one that is running is killed within the launcher's 5-second check plus the kill grace. A launcher whose emergency state cannot be read starts nothing |
| Attempt containment ladder and rogue-signal detection | Run for five signals: ungranted capability, reuse of a revoked session, denied operation, denied sandbox egress (agentic, registry and fetch proxies; the signal can be lost when the client disconnects, open card `F59`), and reviewer-directed instructions (`reviewer_directed_instruction` via `output_hygiene` in review paths). No command clears a contained Attempt |
| Cube quarantine | Checked on every operation and capability call; no command sets or lifts it |
| OCI TEB agentic implementation (M1A): audited `@sha256:` image, `--network=none`, Unix-socket egress proxy, offline bundle export + `git fsck` | Partly wired: CI runs the agent end to end in the real sandbox image on a real Docker daemon, with a scripted model provider; not shown to complete a task with a live model. Open cards: workspaces of failed Attempts not collected (`F60`). Fan-out into child sandboxes exists but no planner prompt asks for it, and its retries do not resume (`F61`) |
| New-dependency gate (M1A-T7) | Partly wired: a candidate that adds a dependency is held with its exact bundle stored in evidence, the case stays ACTIVE with its board card HELD, and the command exits 4 while it waits for `summa42 dependency approve\|reject <packet-id> --reason ...` (see `summa42 dependency list`). The Owner-signed decision is consulted per repository and major on later runs; once every packet is approved the held candidate resumes from its stored bundle under a new Attempt, without a sandbox, and a rejection blocks the case |
| MCP adapter and capability Session primitives; Context Projection | Library only: the adapter and primitives exist but are not wired into execution; there is no Context Projection subsystem, only an unused compiler in `internal/runmanifest/compiler.go` that tests call |
| Company OS: `internal/company`, `obligation`, `invariant`, `attention` | Library only: constructed or present, never called by a running path. See [Company OS](docs/COMPANY_OS.md) |
| Mission/goal research, decision engine, digital twin, replay, learning, inter-Collective delegation, OpenShell and MAF adapters | Parked, not on `main`. See [parked spikes](docs/superpowers/research/2026-11-10-parked-spikes.md) |

Owner notifications exist as an optional Discord webhook (`summa42-box run-notifier`, or the `--notify` section of `serve`): each event is queued once and delivered at most once, and a message carries identifiers and reason codes from a fixed list, never model text. A message counts as delivered only when Discord returns its ID. `summa42 status` lists the messages whose arrival is unknown (a timeout, a server error, a crash, a restored backup) or that Discord refused, and the waiting ones whose last try failed; only the waiting ones are tried again unless you ask: `summa42 notifications settle <event-key> --arrived` closes one, `--missing` sends it once more. A failed `summa42 backup create` is reported too. Each message is an external operation with its own Task, policy decision and budget; only `frozen` and `safe-mode` are sent directly, and the others wait until the Collective runs again. The notifier refuses to start until the Owner creates its budget, one unit a message: `summa42 envelope create envelope_owner_notice --limit 1000 --reason "Owner notifications"`. When it is used up, messages wait until you raise it with `summa42 envelope set-limit envelope_owner_notice`. Sending was tested against a local HTTPS server, not against Discord.

Backups are local only: nothing pushes one to another host or encrypts it, and nothing schedules one.

Not built at all: budgets in a currency, a watchdog outside the process, CI observation, merge, issue closure, self-upgrade.

## What is authoritative

SQLite is the sole MVC source of truth and must live on a **local filesystem**. It runs in WAL mode with `synchronous=FULL`, foreign keys enabled and a busy timeout. The database is not supported on NFS/SMB or as shared multi-Cube state. The Box and the `run-*` subcommands may run concurrently as separate processes on one local DB; correctness comes from guarded `BEGIN IMMEDIATE` transactions, not process exclusivity.

Canonical semantics distinguish:

- Collective, Cube, Box, and Summand (the task-scoped cognitive worker);
- Task from Attempt;
- Attempt completion from independent Task acceptance;
- Summand cognition from deterministic scripts/workers and interchangeable executors;
- compiled task context (Context Projection) from ambient model context windows;
- reusable Skills from active Capabilities and Executors;
- Summand proposals/evidence from canonical Collective truth;
- PREPARED external operations from the DISPATCHED commitment boundary;
- durable effect-slot identity from mutable intent fingerprints;
- settled cost from unresolved exposure;
- operational telemetry from the canonical audit trail.

The Box rejects stale/revoked/expired Attempts even when their fence value still matches. Unknown external outcomes are reconciled rather than blindly retried, and unresolved exposure continues to consume budget.

## Policy and authority

Bootstrap installs one active, persisted OPA policy profile (policy v2). Its safe capability profile has no network access and excludes `http.send`. The default policy is deliberately conservative: only LOW-risk consequential actions with valid authority are allowed; everything else is denied. Risk is derived from the provider: Branch, PR and ADO-vote operations are MEDIUM and require Owner approval. Existing Collectives adopt the shipped policy with `summa42 policy upgrade` (Owner-signed; it refuses while operations are in flight). Policy compile/evaluation errors and provenance mismatches fail closed.

The local control API verifies Owner approval signatures with the public key stored in canonical state. Durable approval requests are persisted and exact-bound to their subject and digest. Multi-principal approvals use AND semantics, and current policy/authority is rechecked immediately before consequential dispatch.

`summa42 approvals` and `summa42 approve` show the provider, descriptor type, effect slot, fingerprint, revision and canonical intent that the signed digest covers (caller attributes are shown as informational and are not signed); `approve` recomputes the digest from the displayed fields and refuses on mismatch. `approve` requires typing `yes` on a TTY; `--yes` is accepted only when stdin is not a TTY and `SUMMA42_APPROVE_NONINTERACTIVE=1`. Limits to know:

- With `LOCAL_DEV_FILE` custody the Owner key and the control token live in `~/.summa42`, so approval is not a boundary against UNENFORCED executors running as the same OS user: such an executor can approve its own request. Model processes are the exception: they run as the separate model user and cannot read `~/.summa42`. Validation commands run as the separate validation user; other native executors still run as the Box user.
- Only the Owner can approve. Requests that require any other approver are unsupported, so the AND semantics can only ever be satisfied by the Owner's single signature.
- An approval is bound to its effect slot and exact intent (the signed digest), not to an Attempt: it outlives the lease and is adopted by later Attempts of the same slot until it is consumed, rejected or expired. Consumption still allows one dispatch, and a rejection is not sticky per slot.

## Enforcement levels

Every execution path must describe what it can actually enforce:

- **ENFORCED** — the declared security guarantees are technically enforced. The strong reference profile is Linux/OCI with read-only root, non-root execution, dropped capabilities, no-new-privileges, process/memory/CPU limits, network isolation, workspace-only writes, no ambient credentials and no container socket.
- **PARTIAL** — some controls are technically enforced but the full strong profile is not proven.
- **UNENFORCED** — orchestration semantics still apply, but containment is not claimed.

The native local Box defaults to `UNENFORCED` containment. The Codex adapter defaults to `PARTIAL` and may advertise `ENFORCED` only when its model-egress assessment proves the required mediated egress guarantees.

The CONNECT egress proxy accepts exact allowlisted hosts. For DNS names it checks every returned address against non-public ranges, then dials a validated IP directly so DNS cannot change the target between the check and connection. A trusted private endpoint must be allowlisted by its exact IP literal.

## Attempt run provenance

Every Attempt leased through the Box runtime gets one immutable, hash-bound Run Manifest in the same SQLite transaction that creates the lease. The manifest is descriptive only: copying it does not recreate authority, extend a lease, mint a capability session or change canonical Task/Attempt state.

For the MVC it snapshots only facts that are actually known at lease time: Task/Attempt identity and fence, executor kind, runtime build metadata when available, policy-set provenance when exposed by the policy engine, the effective TEB profile, the Task's `RequiredCapabilities`, which the current MVC treats as the declared executor-visible capability set at lease time, with any durable capability assessment metadata, and the resource envelope. There is no Context Projection subsystem yet, so no projection hash is invented.

Later output Evidence and settled External Operation cost remain canonical in their existing stores. `runmanifest.Provenance` joins those records for inspection without mutating the immutable lease-time manifest. Executor usage/model/version fields remain empty unless a future canonical source can supply them; the MVC does not fabricate zero/default measurements.

## Field dogfooding and local experience

Field dogfooding is **disabled and LOCAL_ONLY by default**. Raw `FieldObservation` records and candidate free text may contain workload-sensitive context and remain local. The MVC deterministic sanitizer exports a structural allowlist only (closed categories/classes/state tokens, numeric metrics, human-intervention and enforcement flags); free-form behavior text, customer/repository/project identifiers, correlation hashes, and caller-controlled runtime/executor metadata are not serialized into outbound feedback. Only a deterministic, fail-closed sanitizer can produce an immutable `SanitizedFeedback` export artifact; sanitization and authorization are separate gates.

Outbound GitHub feedback is normal governed work: a `COLLECTIVE_MAINTENANCE` Task is leased to the deterministic `feedback-emitter`, which uses the protected External Operation PREPARED → DISPATCHED → reconciliation boundary. It never sends directly from the CLI. GitHub credentials are not stored in `config.json`; pass `run-worker --credential-file` a private regular file (0600 on Unix; the deprecated `SUMMA42_FEEDBACK_GITHUB_TOKEN_FILE` is still read) only when GitHub export is explicitly enabled. When GitHub feedback export is on, set `SUMMA42_FEEDBACK_GITHUB_BOT_LOGIN` to the bot account that creates feedback issues so reconciliation only trusts markers it authored; when unset, any author is accepted and a warning is logged once. `SUMMA42_GITHUB_TOKEN_FILE` for `run-gh-intake` is likewise deprecated in favour of `--credential-file`.

Local process adaptation requires an explicit, durable, Owner-approved `AdaptationGrant`. Experience may reorder already-eligible executors only; it cannot expand capability, authority, egress, enforcement, policy, approval requirements, or resource ceilings. 

This feature does **not** implement source-code self-modification or the future Maintainer Collective. Evidence may create new work; discovery does not authorize a change.

### ACP Discord bridge

`scripts/summa42-acp.js` is a read-only, owner-gated bridge: it offers status, cases, tickets and owner-only chat and `/mission show`, but no `/issue`, reconcile or mission-set commands. It requires `SUMMA42_HOME` and `$SUMMA42_HOME/discord_auth.json` (mode `0600`) containing a `discord_owners` allowlist. The allowlist is an ID check, not cryptographic authentication.

## Current MVC scope

Implemented now: single-Cube local runtime composition, SQLite persistence, Ed25519 principals, Constitution bootstrap, embedded restricted OPA, Task/Attempt fencing and leases, immutable Attempt Run Manifests, evidence and independent verification, resource ledger, protected external-operation lifecycle/reconciliation, durable approvals, capability registry primitives, deterministic scheduler/wake semantics, OCI TEB primitives (partly wired into agentic implementation, not yet proven with a live model), deterministic and Codex executor adapters, field observations/sanitized governed feedback, evidence-driven local experience, memory/audit, an MCP adapter and capability Session primitive (not wired into execution), and authenticated local control/CLI.

Deferred by design: multi-Cube coordination, PostgreSQL, NATS, SPIFFE/SPIRE, Graphiti projection, distributed scheduling, Kubernetes and other infrastructure that is unnecessary for the one-Cube MVC.

## Verification

The normal verification matrix is:

```bash
go test ./... -count=1
go test -race ./... -count=1 -timeout 45m
go vet ./...
go build ./cmd/summa42 ./cmd/summa42-box
python3 docs/superpowers/research/spikes/2026-09-14-sqlite-persistence-spike.py
```

The Linux OCI gate additionally runs the bypass/capability acceptance profile against Docker. CI must not replace that check with a unit-test-only approximation.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for local setup, validation, and pull-request expectations.

## Security

Do not report suspected vulnerabilities in public Issues. See [SECURITY.md](SECURITY.md) for the private reporting route.

## Support

See [SUPPORT.md](SUPPORT.md) for reproducible-defect, security, and conduct-reporting routes.

## License

Summa42 is licensed under the [Apache License 2.0](LICENSE).
