# 0018. Session insights in `show`

- Status: Accepted
- Date: 2026-11-30

## Context

A cassette already holds what it takes to spot measurable waste in a recorded session: the tokens, prompt-cache tokens, estimated cost and `stop_reason` of every model response, and every MCP tool call with its arguments and result status (spec §7.4, §7.5). Today a user finds that waste only by reading `retrace show` event by event (#174).

The user who reads a cassette this way is usually about to change something and re-run it: raise `max_tokens`, add `cache_control`, fix a tool's arguments, then record again or replay with `run` or `check`. A short list of facts about the session answers "what should I change before I re-run?" faster than the timeline does.

This is not observability (vision §4). It reads one cassette, offline, on demand, and keeps nothing. It reports facts, never a quality score, so it does not cross the evaluation non-goal either: whether a session is good stays with eval tools.

The feature adds a flag, a text output and a versioned JSON document, so it changes the CLI contract and needs an ADR (ADR 0000). The scope is bounded by the maintainer's decision on #174: rules computed only from the `events` table, no request bodies, no schema change.

## Decision

1. Insights are a mode of `show`: `retrace show <id> --insights` (spec §9.6.1). There is no new command.
2. Version 1 has five rules, all computed from the `events` table of one session: `truncated-response`, `cost-hotspot`, `duplicate-tool-call`, `tool-error-retry` and `no-prompt-cache`. Request bodies and interactions are not read, and the cassette is opened read-only, as for `show`.
3. Thresholds are fixed constants, each justified in the spec, and are not configurable in version 1. A flag can be added later without changing a finding's shape.
4. A rule that would need a value the cassette does not have reports nothing. In particular a cost share is never computed when a response's cost is unknown (spec §7.5).
5. Findings never change the exit code: `show --insights` exits `0` with or without findings. Errors keep the exit codes of `show`.
6. `--insights` prints the findings as text, one line each, ordered by `seq`. `--insights --json` prints one JSON document with a top-level `format_version` (`1`), whose JSON Schema is committed as `docs/schema/insights.v1.json`, with the compatibility rule of `diff`'s schema (spec §8.4).

## Alternatives considered

### A separate `retrace lint` command

A linter suggests rules that pass or fail, a non-zero exit code on findings, and a configurable rule set. None of that fits version 1: the rules are heuristics over one recording, a finding is something to look at, not a defect, and the thresholds are fixed. `show` already opens one session read-only, escapes cassette text (§10), warns about gaps in the event log (§7.7) and has a `--json` convention, so insights reuse all of it. A separate command stays possible if a gating use case appears.

### A non-zero exit code on findings, for CI

It would let a pipeline fail on, say, a truncated response. But a recorded session is a sample, not a test, and fixed thresholds would fail builds on sessions that are fine for their purpose. `check` (ADR 0015) is the CI verdict, and it is about behavior, not efficiency. Exit codes for findings are left out of version 1 and can be added behind an explicit flag without changing the default.

### More rules from request bodies

Detecting an unchanged prefix resent uncached (`cache-miss-prefix`) or context growth needs the request bodies or a threshold with no good default. Both are out of scope (#174). `no-prompt-cache` covers the common case from the token counts alone.

### Estimated savings

A finding could say how much it would save, for example with prompt caching. That is a counterfactual price: it depends on which prefix would be cached, its TTL and how often it would be read. A guess presented as a number crosses "never guess a cost" (spec §7.5). Findings report the recorded cost only.

### Leave it to external tools

External tools can consume `show --json`. But the rules need cassette-level knowledge that retrace already has (canonical arguments, the link from a `tool_call` to its `tool_result`, cache fields), so computing them here is cheaper and more accurate. Subjective scoring stays outside.

## Consequences

### Positive

- One flag answers "what should I change before I re-run?" from data the cassette already has, with no API call and no schema change.
- The JSON document is versioned and pinned by golden tests, so tools can build on it.

### Negative

- `show --json` emits JSONL events while `show --insights --json` emits one document. The two forms differ because they describe different things, and the spec says so.
- Fixed thresholds miss waste below them and may flag sessions that are fine for their purpose.

### Risks and mitigations

- *Insights read as a score.* The output states facts with their evidence (seqs, tokens, recorded cost), never a grade, and the spec forbids aggregating findings into a score.
- *The thresholds go stale as models change.* Each threshold is justified in the spec, and `no-prompt-cache` uses the largest minimum cacheable prompt length Anthropic documents, so a change of model never makes a finding wrong, only less sensitive. The implementation keeps each threshold as one named constant, so changing one is a one-line change with a spec update.
