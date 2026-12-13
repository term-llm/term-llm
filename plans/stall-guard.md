# Stall guard: classifier-gated nudge for premature stops

Status: in-progress

Note: Phases 1–2 and unknown-tool recovery are implemented; Phase 3 remains open. Default off. Deviations from the text are listed
under "Implementation notes" at the end. Revision 3 of the design made enablement per
provider and per model.

## Problem

Models sometimes end a turn while the task is plainly unfinished. Four shapes:

1. **Promise stop.** The turn ends on "Now let me run the tests." with no tool call.
2. **Empty or near-empty stop.** After a tool result (often an error result) the model
   returns nothing, or a fragment such as "Now:".
3. **Reasoning-only stop.** The model thinks, then ends the turn with no answer.
4. **Call to a tool that does not exist.** The run ends as if the call were handed to
   a client (see Current behaviour).

In an interactive chat the user types "continue". In unattended runs (subagents, jobs,
Telegram, `ask`) nobody does, and the run reports a non-answer as its result.

A provider stop reason describes the response, not the task, so the engine cannot tell
shapes 1–3 from a finished turn without looking at content.

## Current behaviour

All in `internal/llm/engine`:

- `completeTextTurn` (`turn_completion.go`) routes every turn with no tool calls to
  `settleTextResponse` (`replay_continuation.go`). Soft-compaction turns and the forced
  `tool_choice` retry return earlier and never reach it.
- `replayDisposition` handles shape 3 only for opaque replay items: one speculative
  follow-up (`replayProbe`), then `replayStalled` emits "Model returned no answer or tool
  work on two consecutive turns; stopping." A reasoning-only turn with no replay items
  is `replayStop`.
- Any turn with text, or with nothing at all, is `replayStop`: the engine calls
  `sendDone()`. Shapes 1 and 2 end the run silently.
- An explicitly final empty answer is accepted on purpose. `HasFinalAnswer` on
  `EventDone` marks it, and `TestResponsesEmptyFinalAfterTool` ("Run the tool; no reply
  is needed.") pins exactly two requests. Only the Responses providers and `agyacp` set
  `HasFinalAnswer`; `agyacp` sets it on every `end_turn`.
- `settleTextResponse` calls `drainBoundarySteering`, which closes the run to further
  steering (`steeringRunNonConsuming`) when nothing is pending. After that point the run
  cannot simply be continued.
- `TerminationReason` (raw provider stop reason) reaches the engine on `doneEvent` but
  the engine never reads it.
- Tool calls are split in `completeAsyncTurn` into registered and unregistered. When
  none is registered the turn is treated as a client passthrough and the run ends with
  `sendDone()`. A hallucinated tool name therefore ends the run (shape 4) and never
  reaches `settleTextResponse`. Errors from registered tools become error tool results
  and the loop continues; the stall, if any, is the next turn.
- On the last available turn (`attempt == maxTurns-1`) `turn_open.go` appends
  `stopSearchToolHint`, which tells the model not to call tools.
- Synthetic user-role messages that must persist without counting as user input use a
  marker part type (`core.PartGoalSteering`, `core.PartJobNotification`).

## Prior art

| Harness | Mechanism | What to copy or avoid |
| --- | --- | --- |
| Gemini CLI `checkNextSpeaker` (`packages/core/src/utils/nextSpeakerChecker.ts`) | Utility-model call after a text-only turn returns `next_speaker: user \| model`; on `model` it injects "Please continue." | Closest design. Its rules (stated next action or cut-off text → model; question → user; otherwise user) are the criteria below. It needed a `skipNextSpeakerCheck` switch and still has unbounded "Please continue." loops being fixed (PR #30731). |
| Kimchi `continuation-nudge.ts` | Heuristics, max 2 nudges per user input, hidden nudges, done token | Never nudges a turn that asks a question, after a nudge was read as user approval. Never nudges after abort or provider error. |
| code-goblins `turnnudge.go` | Regex "promise" detector, once per turn | Nudge text names the legitimate exits. |
| Morpheus natural-stop gate | Deterministic vetoes first, optional decision model second, budget of 3, every veto logged | Layering and a small separate budget. |
| Inspect `on_continue` | Unconditional "Please proceed to the next step using your best judgement." | Avoid. A secondary write-up of an AISI evaluation reports models treating this line as permission for an action they had just asked about. |

## Design

One decision point, at the moment the engine would otherwise end the run on a turn with
no tool calls. Three layers, cheapest first. The guard is off unless the provider or
model that produced the stop enables it (Configuration).

### Run state

The eligibility rules and the classifier state cannot be recovered by scanning
`req.Messages`: compaction replaces the history and appends its own user-role
continuation prompt, and other synthetic user messages exist. The run loop therefore
keeps a small `stallGuardRunState`:

- `userRequest`: text of the message that started the run, replaced by each committed
  human steer (not by synthetic prompts or nudges).
- `toolsSinceUser`, `toolsThisRun`, `lastToolName`, `lastToolError`: updated where tool
  outcomes are collected. `toolsSinceUser` resets only on a human steer.
- `nudgesUsed`, `nudgedSinceLastTool`: the budget. `nudgedSinceLastTool` clears only
  when a tool executes, so an intervening replay probe does not re-arm the guard.

On a restart resume the state is seeded from the messages after `baseMessageCount`.

### Layer 0: eligibility (no model call)

The guard considers a stop only when every condition holds; otherwise the run ends as
today.

- The stopping provider and model resolve to an enabled policy, `nudgesUsed` is below
  its `max_nudges`, and `nudgedSinceLastTool` is false (see Budget).
- `attempt < maxTurns-2`. The nudged turn must not be the final turn, which carries
  `stopSearchToolHint`, and a tool call made in response must still have a turn left.
- Not an inline-loop provider (`!c.inlineToolLoop`). Those reach `settleTextResponse`
  too; they are Phase 3.
- No steering is pending, and `replayDisposition` is `replayStop`.
- `toolsSinceUser > 0`. A first reply to a prompt is never guarded: clarifying
  questions and plain answers are the normal case there. This knowingly misses a
  promise stop on the very first turn.
- `TerminationReason` is not a truncation, refusal, content-filter or error reason
  (per-provider strings normalised in one helper; unknown or empty counts as a normal
  stop).
- The context is not cancelled.

### Layer 1: deterministic verdicts (no model call)

"Empty" means the visible text is empty after trimming, whatever reasoning the turn
carried. That brings reasoning-only turns without replay items under this layer.

- **Empty, not marked final** (`!hasFinalAnswer`): verdict `continue`.
- **Empty, marked final**: verdict `stop`. Existing contract. Providers that never set
  `HasFinalAnswer` always fall in the first case, which is the intent.
- **Trailing prose asks a question**: verdict `stop`. Checked over the final 600
  characters after fenced code, inline code and URLs are stripped, so a question
  followed by a list of options still counts. A missed nudge costs one "continue" from
  the user; a nudge delivered while the model waits for an answer can be read as
  consent.

### Layer 2: classifier (one request, only for the residue)

Everything else, i.e. a text-only stop after tool work that asks nothing, goes to the
configured `classify.Backend` (`internal/classify`). One `noul` question, so the answer
is a probability and "confident we are not done" is a threshold, not prose parsing.

State (JSON, sizes capped):

```json
{
  "user_request": "userRequest, first 1500 chars",
  "final_text": "assistant text of the stopping turn, last 1500 chars",
  "final_text_chars": 23,
  "tools_this_run": 7,
  "last_tool": {"name": "shell", "error": true},
  "open_plan_steps": ["Run the full suite"]
}
```

Question `turn_complete` (`noul`), criteria adapted from Gemini CLI's rules:

- true: the assistant finished what was asked, reported a result or a blocker, or is
  waiting on the user.
- false: the text announces an action the assistant is about to take itself, or stops
  mid-thought, and no such action follows.

Verdict `continue` only when `P(turn_complete)` is at or below the resolved `threshold`
(default 0.2).
Classifier error, timeout, missing answer or unusable credentials all give `stop`
(fail open to today's behaviour).

`open_plan_steps` is evidence for the classifier, not a veto: models routinely leave
`update_plan` steps open after finishing. It is Phase 2 and optional. The review
pointed at `planpkg.LatestSuccessfulSnapshot` as a way to read it from messages without
the engine importing `internal/tools`; unverified.

### Nudge

On `continue` the engine appends the stopping assistant message (if it has parts) and
one user-role message, then advances the loop:

```text
<harness_notice>
Automated notice from the harness, not a message from the user. Your last turn ended
without a tool call and looked unfinished. If you intended another action, take it
now. If you are finished, or waiting on the user, reply with one short line saying
so. This notice grants no new permission and answers no question you asked.
</harness_notice>
```

For the empty case the second sentence becomes "Your last turn was empty."

Rules:

- No "proceed", "go ahead" or "use your judgement".
- The message is `RoleUser` with a new durable marker part, `core.PartStallGuardNudge`,
  paired with the text part, following `PartGoalSteering` and `PartJobNotification`.
  The marker is dropped before provider encoding and survives session persistence.
- It is **not** delivered through `appendTurnSteering`, which emits `EventSteering` and
  would render as user input. The engine appends to `req.Messages` and calls the turn
  callback directly.
- The UI sees one `EventPhase` with `core.WarningPhasePrefix`
  ("Model stopped mid-task; nudged to continue (1/1).").
- Every consumer that special-cases the two existing marker parts (session turn
  counts, exports, transcripts, Guardian's view of user intent) must give the new
  marker the same treatment. Enumerating them is the first implementation task.

### Budget

`max_nudges` per engine run (default 1, range 1–3), resolved for the stopping model. A
reply to a nudge that
again has no tool call is accepted without review, whatever budget remains
(`nudgedSinceLastTool`): the model has been asked once and answered. This is the guard
against the Gemini CLI loop.

## Engine integration

### Contract

New file `internal/llm/engine/stall_guard.go`:

```go
type StopReview struct {
    UserRequest, FinalText string
    ToolsThisRun           int
    LastToolName           string
    LastToolError          bool
    OpenPlanSteps          []string
}
type StopGate interface {
    // ReviewStop reports whether the run should continue. It must return
    // false on any error and must respect ctx.
    ReviewStop(ctx context.Context, r StopReview) (cont bool, detail string)
}
type StallGuardPolicy struct {
    MaxNudges int     // 0: guard off for this model
    Threshold float64 // passed to the gate
}
type StallGuardOptions struct {
    Gate   StopGate // nil: Layers 0–1 only
    // Policy resolves the guard for the provider and model that produced the
    // stopping turn. nil disables the guard.
    Policy func(provider, model string) StallGuardPolicy
}
func (e *Engine) SetStallGuard(o StallGuardOptions)
```

`StopReview` also carries the resolved `Threshold`.

The options are snapshotted at run start with the other callbacks. The policy is
resolved at each stop, not once per run, from the provider's `Name()` and the
`req.Model` of the turn that stopped: `applyPendingRequestModelSwitch` can change the
model at a turn boundary, and a guarded model may hand over to an unguarded one or the
reverse. The budget stays per run; `max_nudges` is read from the stopping model's
policy, so a switch to a model with a lower limit cannot exceed it.

The engine owns Layers 0–1, the run state, the nudge and the loop control. The gate
owns Layer 2 only. The engine does not import `internal/classify` or `internal/config`.

### Hook

`settleTextResponse`, restructured so the review happens **before**
`drainBoundarySteering` closes the run:

1. If the stop is eligible and no steering is pending, run Layers 1–2.
2. After the review returns, check for steering again. A steer that arrived during the
   classifier call wins: discard the verdict and take the existing steering path.
3. On `continue`, fall through the existing advance path so the assistant message is
   appended and `applyPendingRequestModelSwitch` runs, then return
   `errEngineTurnAdvance`. The boundary is not closed.
4. On `stop`, call `drainBoundarySteering` and finish exactly as today.

The completion functions in `turn_completion.go` are recorded in the complexity
baseline (`ledger/`); new logic goes in `stall_guard.go` and `replay_continuation.go`
gains only the calls.

### Paths that bypass the hook

- All-unregistered tool calls (`completeAsyncTurn`): see "Unknown tool names" below.
- Inline-loop providers leaving through `completeSyncTurn`: Phase 3.
- Soft-compaction summary turns and the forced `tool_choice` retry: correct to skip.

### Unknown tool names (shape 4)

Not part of the guard, but the same symptom, and it needs no classifier. A call naming
a tool that is neither registered nor declared in the request's tool specs is a
hallucinated name, not a client passthrough. Proposed: answer it with an error tool
result and continue, instead of ending the run. Before adopting, confirm that every
legitimate passthrough tool is declared in `req.Tools` (or `req.ToolMap`), since the
passthrough exit is intentional for those.

### Classifier packages and wiring

- `internal/stallguard`: builds the classify request, applies the threshold, implements
  `StopGate`. Construction from config either lives here or in
  `internal/stallguard/configured`, whichever keeps `internal/config` out of the core
  package the way `internal/greprerank/configured` does: lazy backend construction,
  `nil` gate when the classify provider has no credentials.
- `internal/app/runtime.NewEngine` calls `SetStallGuard` when any provider or model
  enables the guard, with a policy closure over `StallGuardForProviderModel` and a nil
  gate if no classifier is usable. Because the policy is keyed by provider and model,
  the same options are correct for any engine in the process.
- Engines built without it today: the TUI's provider and agent switches
  (`tui/chat/commands_skills.go`, `tui/chat/agent_barrier.go`) call
  `engine.NewEngine` directly and pass the result to `replaceEngine`, which must carry
  the options over; the policy then resolves against the new provider. `app/ask/output_tool.go`, `app/extensions/review.go` and
  `app/serve/livecontrol/control.go` build single-purpose engines and stay unguarded.
- How subagent and job engines are constructed was not traced; confirm in Phase 1.
- New packages need doc comments and a `make pkgmap` run.

## Configuration

Stalling is a property of a model (and of the provider serving it), so the guard is
enabled per provider and can be overridden per model. There is no global enable.

```yaml
stall_guard:           # shared plumbing and defaults; enables nothing by itself
  provider: ""         # classify provider; empty uses classify.default_provider
  timeout_ms: 2000     # classifier budget (1–10000); on expiry the stop is accepted
  threshold: 0.2       # default: nudge when P(turn complete) <= this (0–1)
  max_nudges: 1        # default: per run (1–3)

providers:
  opencode-go:
    stall_guard:
      enabled: true    # every model on this provider
    models:
      - id: kimi-k3.1-pro
        stall_guard:
          threshold: 0.35      # stalls often; nudge more readily
          max_nudges: 2
      - id: glm-5.3
        stall_guard:
          enabled: false       # opt one model out
```

Resolution for each of `enabled`, `threshold` and `max_nudges`, first set value wins:
`providers.<name>.models[].stall_guard` → `providers.<name>.stall_guard` → top-level
`stall_guard` (for `enabled`: false). This is the existing provider/model override
shape; `VisionViaForProviderModel` and `ModelConfigForProviderModel` are the template,
and a new `StallGuardForProviderModel(cfg, provider, model)` returns the resolved
policy. Reasoning-effort variants of a model resolve to the base model's entry, as
`ModelConfigForProviderModel` already does for other per-model settings (confirm).

`enabled: true` on a provider that runs its own loop (claude-bin, grok-bin, agy) has no
effect until Phase 3; the docs say so, and config load does not reject it.

Follows `GrepRerankConfig` for the shared block: struct and `Validate` in
`internal/config/stall_guard.go`, defaults in `schema.go`, validation in
`load_file.go`. The override struct (`Enabled *bool`, `Threshold *float64`,
`MaxNudges *int`) hangs off `ProviderConfig` and `ProviderModelConfig`, and object
entries in `models` are parsed by hand in `config.go`. That file is pinned at its
current length in `ledger/go-size-baseline.json`, so the new fields and parsing need
offsetting lines there or the parsing helper moves to the new file. Documented in
`docs-site/content/reference/configuration.md` and `guides/classify.md` (state sent to
the classify endpoint includes user and assistant text; link the privacy section).
`make docs` regenerates the reference table. An unknown provider leaves the classifier
unavailable rather than failing config load.

## Observability

- `EventPhase` warning on every nudge.
- Debug log line per review: layer that decided, probability, latency, verdict.

## Phases

1. **Engine guard without a classifier.** Marker part and its consumers, run state,
   `SetStallGuard` with per-stop policy resolution, restructured hook, Layers 0–1,
   budget, nudge, per-provider and per-model `enabled` and `max_nudges`, wiring
   including `replaceEngine`. Only the empty-turn verdict can fire. No network
   dependency.
2. **Classifier gate.** `internal/stallguard`, the shared `stall_guard` block,
   per-provider and per-model `threshold`, docs, `open_plan_steps`. Calibrate per
   model first (Open questions).
3. **Providers that run their own loop** (claude-bin, grok-bin, agy and similar). The
   follow-up is a fresh prompt to a resumed CLI session (`rejectedFinishFollowup` is
   the precedent). Needs its own design: which exits are guarded, how tool activity is
   counted, and what replaces `HasFinalAnswer` for `agyacp`, where it is always true.

The unknown-tool-name change is independent and can land before any phase.

## Tests

Engine tests use the scripted `fakeProvider` pattern in
`replay_continuation_test.go` and a stub `StopGate`; no network.

- Promise stop after a tool call, gate says continue: one nudge, next request ends with
  the notice, the follow-up tool call executes, run completes.
- Gate says stop: zero extra requests, nothing persisted, steering boundary closed as
  today.
- Empty non-final turn after a tool result: nudged without consulting the gate, also
  with a nil gate.
- Reasoning-only turn with no replay items: treated as empty.
- Empty turn with `HasFinalAnswer`: not nudged (`TestResponsesEmptyFinalAfterTool`
  stays green with the guard enabled).
- Question in trailing prose, including a question followed by an option list: gate
  not consulted.
- First reply with no prior tool call: gate not consulted.
- Budget: a second tool-less stop is accepted; `max_nudges: 2` allows two only when a
  tool call separates them; an intervening replay probe does not re-arm.
- Truncation and refusal termination reasons: gate not consulted.
- `attempt == maxTurns-2` and `maxTurns-1`: gate not consulted, no
  `MaxTurnsExceededError` introduced.
- Steering queued before the review wins; steering queued during the review wins;
  steering after a nudge is still accepted by the run.
- A pending model switch is applied across a nudge.
- Inline-loop provider: gate not consulted.
- Nudge after a compaction: `UserRequest` is the real request, not the continuation
  prompt.
- The nudge persists with its marker, emits no `EventSteering`, and is not counted as a
  user turn on reload.
- Gate error and gate timeout: run ends normally.
- TUI `replaceEngine` keeps the guard.
- `internal/stallguard`: request shape, threshold edges (0, exactly at threshold, 1),
  missing answer, state truncation, using a fake `classify.Backend`.
- Config: defaults, bounds, unknown classify provider leaves the gate nil.
- Policy resolution: model entry beats provider beats shared default for each field
  independently; a model can opt out of an enabled provider and opt in on a disabled
  one; an effort variant resolves to its base model's entry; unknown provider or model
  resolves to off.
- Mid-run model switch: a stop is judged by the policy of the model that produced it
  (guarded → unguarded is not nudged, unguarded → guarded is), and the run total never
  exceeds the stopping model's `max_nudges`.

## Open questions

- **Threshold.** 0.2 is a guess. Before enabling anywhere, replay stopping turns from
  the session store through the classifier (as the live-router plan did) and record
  false-nudge and missed-stall rates per provider and model; the per-model overrides
  exist to hold the result.
- **Built-in defaults per model.** Whether known stall-prone models should ship with
  the guard on is left open; this plan ships everything off.
- **Duplicate final answers.** After a false nudge the model may repeat its summary.
  Kimchi hides a done token for this. Decide from the same replay data.
- **Scope switch.** Unattended runs benefit most. If wanted, select at wiring time
  (the caller knows whether the run is unattended) rather than adding a flag to
  `core.Request`.
- **First-turn promise stops** in unattended runs are excluded by `toolsSinceUser > 0`.
  Revisit with the scope switch.

Decided in review: finishing tools do not skip the classifier (the engine knows only
that such a tool is registered, not that the run requires it).

## Non-goals

- Judging whether the work is correct or complete against acceptance criteria (tests
  ran, PR opened). This guard only asks whether the turn stopped mid-action.
- Recovering from truncation, refusals or provider errors.
- Changing the existing replay probe or its warning.

## Review summary

Revision 1 was reviewed by one external model (2026-12-11). Findings adopted, each
checked against the code unless noted:

- The hook sat after `drainBoundarySteering`, which closes the run to steering, and it
  skipped the assistant-message append and the model switch. Now reviewed before the
  drain, with a re-check afterwards.
- `appendTurnSteering` emits `EventSteering`, and `SteeringOrigin` is not persisted on
  messages. Replaced with a marker part and direct append.
- Inline-loop providers also reach `settleTextResponse`. Excluded in Layer 0.
- "Tool call since the last user message" is not recoverable from `req.Messages`.
  Replaced with explicit run state.
- Nudging at `maxTurns-2` collides with the final-turn tool hint. Tightened by one.
- `!hasContent` missed reasoning-only turns without replay items. Empty now means no
  visible text.
- Revision 1 said unregistered tool names become error results. They end the run.
  Corrected, and shape 4 added.
- Phase 1 could not work with a gate-only setter; TUI engine replacement dropped the
  gate; `config.go` is size-pinned.

Reported by the review and not independently checked: the specific session, export and
Guardian call sites that must honour the marker, and `planpkg.LatestSuccessfulSnapshot`.

## Implementation notes

Phases 1–2 as built, where they differ from or add to the design above:

- **Provider identity.** `Provider.Name()` is a display label, so policy is keyed by
  the factory config key via `core.ConfiguredProvider`, carried by `RetryProvider`
  through retries and forks.
- **Effort variants.** Built-in variants such as `gpt-5.2-high` fall back to the base
  model's entry (`llm.BaseModelAndEffortForProvider`) in the runtime policy closure.
- **Unlisted models** inherit an explicitly enabled provider policy; an unknown
  provider resolves to off.
- **Tool work** counts every tool result, including rejected calls (allowed-tools
  denials, errors). A stop right after a failed call is the stall the guard targets.
- **Restart.** A `core.StallGuardCheckpoint` on `core.Continuation` carries run state
  across a reload, because compaction can remove the original request from history.
  There is no fallback replay for checkpoints written without it.
- **Refusals.** Responses providers now report `refusal` as the termination reason when
  a completed response carries refusal content, so the guard never nudges one.
- **Cancellation after a review.** The nudge is committed even if the run is cancelled
  between the review and the append, so history never ends on the judged assistant
  turn. Serve trims a trailing unanswered nudge like any unidentified user row.
- **Counting.** Like goal-steering rows, nudge rows count toward `user_turns` and
  `message_count`; no schema migration. Undo and "latest visible message" skip them.
- **Size ratchet.** `internal/session` had one line of headroom, so the count-trigger
  installer moved to `internal/session/countdb` (pure move).
- **Follow-ups.** Pre-expansion prompt excerpts are capped before checkpointing. The
  Chat Completions adapters now propagate refusal deltas. Undeclared tool calls get
  local error results without requiring the guard. Shadow mode and the opt-in
  `cmd/stallguard-eval` harness support threshold comparisons; see the classify guide.
- **Not done.** The classifier threshold has not been calibrated against real
  sessions. The two lazy classifier openers (`greprerank`, `stallguard`) could share
  one helper.
