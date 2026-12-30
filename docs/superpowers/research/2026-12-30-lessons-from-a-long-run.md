# Lessons from a long orchestrated run

**Status:** Input for the Owner; nothing here is a decision and no card is changed
**Date:** 2026-12-30
**Input:** the log and the session record of one coding agent that ran another project for eight and a half days (21 to 30 December 2026)
**Compared with:** [development plan](../plans/2026-11-11-development-plan.md), `main` at `6fce83d`

## What was observed

One agent worked in a loop: read the plan, do one step, record it, set a timer. One Owner answered from a phone. A second agent, on another
machine, tested the product and exchanged messages only through a Git repository. The project was a live data product, so mistakes were real.

Counted from the record: about 6,300 shell commands, 107 context resets, 269 wake-ups by a timer, 121 questions to the Owner. The
project's own register lists 125 defects fixed in that time.

**Limits.** This is one agent, one Owner and one project, described by the agent that did the work. There was no control run. It shows which
problems appear in long work. It does not show how often they appear, and it says nothing about fan-out or a goal mandate (M10).

## Three changes worth making first

All three concern `DESIGN` cards whose specs are not written yet, so they cost a paragraph now and a rebuild later.

### 1. Measure the product after the change, not only the candidate before it

At least three of the 125 defects were caused by the agent's own fixes of the same day. All tests were green. One made an endpoint about 15 times
slower. Another removed correct data for some hours as a side effect of a different job. These were found by a measure of the whole
product (response time, completeness) that was compared with its earlier value.

- **The plan today:** verification judges the candidate. CI observation (M5-T2) judges the commit. M7-T4 measures the product, but nothing
  connects a measure to the change that moved it.
- **Proposal for M5-T4 and M7-T4:** a Project manifest may name read-only measures. They are recorded before a merge or release and again
  after it, and a case closes only when they are compared. A measure that got worse reopens the case and suspends the delegation that
  allowed the merge.
- **Test:** `TestMergeThatLowersAMeasureReopensItsCase`.

### 2. Charge follow-up work to the work that caused it

The agent reprocessed a batch of old documents. That was cheap. A separate automation saw results of low quality and retried each with a
paid model, every 15 minutes, all night. Both parts were correct alone. No budget connected them, and the daily cost alarm would have come
a day or two later.

- **The plan today:** M3-T1 has caps per case, per Project and per Collective per day. The daily cap would have stopped it, but
  it would have stopped all other work too, and the cause would not have been visible.
- **Proposal for M3-T1:** a Task created by a schedule, a retry or an obligation names the case or Task that caused it, and its cost
  counts against that root as well. A bulk step states the largest follow-up cost before it starts. An alarm works on spend per hour.
- **Tests:** `TestRetryCostCountsAgainstItsRootCase`, `TestSpendRateAlarmFiresWithinTheHour`.

### 3. An approval is weak evidence that the approval was right

The Owner accepted the recommended option in most questions. In one approved batch, a check compared too few fields and
outdated entries came back into the product. The approval did not catch it, and could not: the question did not show it.

- **The plan today:** rule D1 (M6-T1) proposes a standing delegation after N approvals with zero rejections. In this run D1 would have
  counted that batch as a success.
- **Proposal for M6-T1:** an approval counts for D1 only when its effect survived a set time without a correction, a revert or a worse measure
  (change 1). A corrected one resets the count.
- **Test:** `TestLaterCorrectedApprovalDoesNotCountForD1`.

## Smaller changes to existing cards

| Card | What happened | Proposal |
| --- | --- | --- |
| M4-T2 inbox | A question that blocks nothing was often better on a list than on the phone. Work went on, and the Owner answered many at once | Each item says whether work is blocked, what happens without an answer and by when. A waiting item never stops another case |
| M4-T5 phone | The phone showed only the question, not the earlier messages | A packet is complete on its own: the facts, one recommended option, the effect of each option |
| M5-T1 delegation | The most useful consent was a rule with conditions a program can check, for one item at a time: "release it yourself when nothing correct disappears and the source is unambiguous". The run stopped at the first item that failed | Conditions are checked again at the moment of use, not only when the delegation is granted. A batch is a series of single uses |
| M1A-T4 resume, M9-T3 projection | After 107 context resets the summary was sometimes older than the files. The files were right | Besides the commit, a resumed Attempt gets a handoff record built by code from evidence: refused requests, failed commands with exit codes, budget used, effects still without an outcome. Never a summary written by the model |
| M4-T1 action record, M2-T8 memory | Hundreds of rejected results had to be remembered so that they were not proposed again. In prose this list grew and could be lost | A rejection is stored with the digest of what was rejected, and code refuses the same content. To check first: only the dependency gate clearly does this today |
| M3-T5 watchdog | The host clock stood still during the night. A timed job started 24 minutes late and nothing reported it | Leases and the safe mode horizon use the host clock (`internal/clock`). The watchdog compares it with an outside time source and reports a jump or a stop |
| M6-T1 rule D3 | Several gates stopped good work. The right answer was to make the check exact, not to loosen it | Record for each stop whether it was right. A gate that is often wrong gives a proposal with the wrong stops as test cases |
| M2A-T4 observation | "The build is green" was not "the change is live": approval, rollout and warm-up came in between | Built, deployed and seen on the live address are three states, each with its own evidence. `F44` was the same mistake for messages |
| M8-T2 scenarios | A second agent that only tested, from a catalogue that grew with each found defect, found errors the first agent had missed | Each closed defect adds a scenario. The catalogue runs after each release and at night, by a principal that cannot change the product |
| M6-T5 digest | The agent was almost never idle: it always found something to do | The digest shows changed measures and decisions, not the number of finished steps. Dormancy (Article 16) needs a reason to work, not only a list |

## What the run confirms

- State in durable records and one step at a time made 107 resets harmless. This is the design Summa42 already has.
- The kill switch must also reach timers and retries that are already planned, not only running work. Leases and `external_operation` do
  this in Summa42; a schedule (M6-T4) must not get around them.
- A narrow exception is better than a wide one: see decision 9 in the `F44` note (`docs/superpowers/review/handover/F44.md`, #253).
- Producer and tester as different agents with one narrow channel worked well. It supports M9-T6.

## Question for the Owner

May changes 1 to 3 go into the development plan (a protected file) as additions to M3-T1, M5-T4, M6-T1 and M7-T4? **Recommended: yes.** The
smaller changes can wait until their cards are designed.
