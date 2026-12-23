---
name: cli-exercise-run
description: Internal shared execution and recording flow for cli-exercise. Uses one Go owner and tui-test semantic terminal state for exact or exploratory cases.
user-invocable: false
license: MIT
---

# Shared execution

Read [the runtime interface](../../references/runtime-interface.md). Read the
[controller format](../../references/controllers.md) only when authoring or
running a controller. Require a ready preflight receipt and a complete approved
contract before launching the subject.
Read and follow [recording sessions](../../references/recording-sessions.md),
including for one case. It defines case boundaries, phase order, titles, and
shared state. Each invocation uses this run/client path and a separate capture
directory. Wait for it to finish and close before starting the next.

## Start an owned, isolated run

Use the receipt's tools and the contract's executable, arguments, and workspace.
Verify the executable checksum immediately before launch. Never fall back to a
different `gh`, shell, or executable found on the ordinary PATH.

Start the Go helper's `run` command with the skill root, contract, and preflight receipt. Keep the process
attached to the current task. Do not use a shared terminal daemon or start
unrelated background agents. A bounded temporary host may remain alive while
the current agent inspects and acts; it must be shut down at the end.

The Go runtime isolates configuration and passes only explicitly approved
environment values. Never type, print, or persist real credentials. These
controls do not make the host an OS sandbox for untrusted programs.
tui-test supplies terminal state and input. It does not replace Go's contract
checks, controller decisions, capture policy, or verdicts.

## Observe, then act

Use the client to read the actual terminal state, then request an allowed action
with that observation's revision and a concise reason.

Do not confuse a visible choice with the currently selected choice, or focus
with a checked checkbox. A stale-observation rejection requires a fresh read,
not an automatic replay of the same action.

Use condition-based waits for readiness and explicit timing for pacing when
the case permits it. Record the actual typing, prompt redraws, spinners, editor
transitions, and failures visible in the sampled observations. Sampling can miss
shorter-lived states; never claim an exhaustive transient-state or raw-byte
recording. Never assemble a fake terminal from selected stills.

Use semantic selector helpers only where their interpretation is supported.
For other permitted UIs, inspect and use the caller's required raw keys or
coordinates. Report unsupported interactions explicitly.

## Controllers and handoffs

Controllers are bounded declarative data. Their actions pass through the same
exact-step and effect checks as live AI actions. Go interprets their rules; they
cannot execute arbitrary code or grant themselves broader authority.

An uncovered prompt may pause a controller while retaining the terminal.
In exact mode, the next action still must match the supplied case. In explore
mode, the AI can choose the next permitted action after inspecting the state.

Annotate meaningful steps and decisions while they happen. Keep annotations
outside the product output and preserve their source timestamps.

## Finish on every exit path

Capture the actual exit status and final state. Ask the runtime to finish and
shut down. If the subject cannot finish normally, stop only the owned process
tree and report interruption distinctly from the expected outcome.

Retain the runtime's `startedAt` and `finishedAt` metadata for chronology checks.
Never fill in or rewrite timestamps to make a capture fit the intended order.
Legacy captures without them require an explicit `execution order unverified`
warning, not a claim of verified chronology.

Do not leave a host or recorder running while writing the report. Preserve
partial evidence and use [the evidence module](../cli-exercise-evidence/SKILL.md)
even after a failure.
