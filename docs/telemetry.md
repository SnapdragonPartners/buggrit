# Run telemetry

With the optional database ([database.md](database.md)), every review run
records what it did: its inputs, what each stage's opening request carried,
every model call and provider attempt, every tool call, and what the pass
decided and published. It's raw data for comparing models and tuning
request packing ([design §6](design.md#6-history-and-state), "Telemetry"),
not a forensic record. A run that can't write every event still finishes,
says how many it lost in the database warning, and is marked incomplete.

## On, off, and labels

- **On whenever the database is configured.** Only an org or repository
  owner can set the database variables, so there's no separate opt-in.
- **Off for one repository** with `"telemetry": {"enabled": false}` in its
  `.github/buggrit.json`. Payloads include the PR description, the diff,
  every file the model read and the model's reasoning, so turn it off for
  any repository whose code shouldn't be in the database.
- **Labels:** set `BUGGRIT_TELEMETRY_LABEL` to name an experiment or a
  packing variant. It's stored in `run.label`. The reusable workflow and
  buggrit's own pass it from the Actions variable of that name, set on the
  repository (or the org, for every repository at once); a caller can't
  add `env` to a reusable workflow's job. A local
  `buggrit review --dry-run` with `BUGGRIT_DATABASE_URL` set records too,
  with `run.dry_run` set, so experiments stay apart from live reviews.

Runs record nothing until they've read the config and opened the
database. A run that stops before that, for example because the head
moved, isn't recorded.

## Schema

Both tables are in the `buggrit` schema (migration 2). Migration 3 adds
the benchmark harness's score tables, `benchmark`, `experiment`, `score`
and `extra_finding`, and migration 4 adds `experiment.commits`, the
commit each arm's ref resolved to; [benchmarking.md](benchmarking.md#the-score-tables)
describes them. A review run doesn't use them, and works with a v2
schema; the harness needs v4.

`run` has one row per run:
- `id`: a random UUID, which the job log prints ("recording telemetry as
  run …").
- `repo`, `pr`, `head_sha`, `dry_run` and `label`.
- `meta`: versions (`buggrit`, `maestro_llms`, `go`), `base_ref`, the
  effective `models` per stage (key variable names, never keys),
  `limits`, `review` thresholds, `shared_rate_limit`, `mph` (see
  [Identity](#identity)), and `workflow_run` (`id`, `attempt` and
  `event`) in Actions. A benchmark run on the operator's machine
  (`scripts/bench-local.sh`) records a made-up `id`, `attempt` 1 and
  an empty `event`.
- `outcome`: `exit_code`, plus `status` (the status line), `stopped` or
  `error`.
- `events_emitted` and `events_written`, then `complete`, which is true
  only when the run ended and wrote everything. A run cut off, for example
  by a killed job, keeps `complete` false and has no `ended_at`.

`event` has one row per event, keyed by `(run_id, seq)` in emission order.
`session` is the stage run (`find` or `verify`), and `call` numbers its
model calls from 1. Both are null outside them. `kind` picks the payload;
each row names every key its payload can carry, with the larger nested
shapes under [Shared shapes](#shared-shapes), which the tests check:

| Kind | Session, call | Payload |
|---|---|---|
| `pass` | none | The inputs: `mode` (`full` or `reconcile`), `pass`, `finder` (whether the finder runs this pass), `scope`, `since`, `pr` (`number`, `title`, `body`, `base_ref`, `head_sha`), the whole `diff` (see below), `instructions`, `instruction_files`, `other_threads` (each with `path`, `line`, `author`, `body` and `resolved`), and the `checks` selected for the verifier, each with `id`, `state`, `severity` and `why` |
| `opening` | session, no call | What the opening message carried: its `bytes`; `description_bytes` and `description_truncated`; `instructions`, each instruction file's `path`, `bytes` and whether it was `truncated`, and those `instructions_omitted`; `review_instructions_bytes` and `review_instructions_truncated`; `other_threads` and how many were shown (`other_threads_shown`); `diff`, each file shown, with its `path`, `bytes` and whether it was `truncated` at the per-file cap; the files `deferred` to `get_diff`; and for the verifier, the `checks` shown, with the rest deferred to `get_thread` |
| `message` | session, call | One message the call added to the transcript: `pos` and `message` |
| `call` | session, call | One logical model call: `phase` (`investigate`, `nudge` or `wrapup`), `purpose`, `keep`, `messages`, `tools` (every tool offered), `tool_defs` (definitions first offered, or changed), `tool_choice`, `system` (on the first call), the request's `max_tokens` and `reasoning`, `latency_ms`, `error` and `error_kind`, and `response` (`message`, `stop_reason`, `usage`, `applied_reasoning`) |
| `attempt` | session, call | One provider attempt: `attempt` (maestro-llms' retry number), `provider`, `model`, `purpose`, `latency_ms`, `usage`, `error` and `error_kind` |
| `tool` | session, call | One tool call, under the call whose response asked for it: `iteration`, `id`, `name`, `parameters`, `result`, `is_error`, `stop` (the stage's terminal tool accepted it), `error` and `latency_ms` |
| `stage` | session, last call | How the stage ended: `iterations`, `submitted`, `wrapped_up`, `reason` and the summed `usage` |
| `result` | none | What the pass decided: the findings `submitted` (see below), those reconcile `kept` (each with `id`, `fp`, `path`, `line`, `severity`, `title` and its 1-based position in `submitted`, `submitted`), `duplicates`, `below_threshold`, `verdicts` (by finding ID: `state`, `reason`, `evidence`), `transitions` (each with the finding's `id`, its `kind` (`fixed`, `regressed`, `reopened`, `rebutted`, `needs_human`, `dismissed` or `settled`), the `reason` and the thread resolution it `want`s: 1 to resolve, 2 to reopen, absent to keep), `unverified`, `complete`, `done`, `reason`, `summary` and `elapsed_ms`; `skipped` and `skip_reason` for a pass that didn't review; or the pass's `error` |
| `publish` | none | What publishing did: the pass's `review_id`, `threads`, `replies`, `resolved`, `unresolved`, `fell_back`, threads left for a person (`manual`: `id`, `url`, `resolve`, `new`) and the `error`, or `dry_run` |

buggrit's own keys are snake_case, nested ones included; the tests check
that every struct buggrit records gives each field one. Only maestro-llms
types (`message`, `usage`, `tool_choice` and the like) are encoded with
their Go field names: `{"Role": "user", "Content": [{"Type":
"text", "Text": "…"}]}`, and `usage` has `InputTokens`, `OutputTokens`,
`ReasoningTokens`, `CacheReadTokens` and so on. jsonb can't hold NUL, so a
NUL in a payload (a tool result read from a binary file, say) is stored as
U+FFFD.

### Shared shapes

Two nested shapes are too big for the table:

- **The diff** (`pass`'s `diff`): `files`, each with `old_path` (absent
  for an added file), `new_path` (absent for a deleted one), `status`
  (`added`, `modified`, `deleted` or `renamed`), `binary`, `mode_changed`
  and `hunks`. Each hunk has `old_start`, `old_lines`, `new_start`,
  `new_lines` and `lines`, and each line its `text`, its `kind` (`" "`,
  `"+"` or `"-"`) and its `old` and `new` line numbers, where it has them.
- **A finding** (`result`'s `submitted`), as the finder submitted it:
  `path`, `line`, `start_line`, `side`, `severity`, `category`,
  `confidence`, `title`, `problem`, `impact`, `fix`, `suggestion`, `class`
  and the `instances` of its class, each a `path` and `line`.

The tests check that this section and the table name every key, nested
ones included.

### Requests are deltas

A call's `message` events hold only what it added. buggrit never compacts,
so each request is the previous one's first `keep` messages, then its own.
That's usually a plain append. A nudge or a wrap-up can keep one fewer,
because it drops a dangling tool-call turn first. A request is rebuilt by
taking, for each position below its `messages` count, the message written
there by the latest call up to it (`telemetry.Rebuild` in Go):

```sql
-- Messages of one call's request, in order.
-- psql -v run=<uuid> -v session=find -v call=3 -f rebuild.sql
WITH c AS (
    SELECT (payload->>'messages')::int AS n
    FROM buggrit.event
    WHERE run_id = :'run' AND kind = 'call' AND session = :'session' AND call = :'call'
)
SELECT DISTINCT ON ((e.payload->>'pos')::int) (e.payload->>'pos')::int AS pos, e.payload->'message' AS message
FROM buggrit.event e, c
WHERE e.run_id = :'run' AND e.kind = 'message' AND e.session = :'session' AND e.call <= :'call'
  AND (e.payload->>'pos')::int < c.n
ORDER BY (e.payload->>'pos')::int, e.call DESC;
```

The system prompt is on the session's first `call` event, and the tools
offered are on each call, with each definition on the call that first
offered it. The time budget the stage appends to its opening message is
part of message 0.

## Identity

Each run records what it ran: its model/prompt/harness (MPH) identity,
the idea borrowed from maestro's benchmark runner. The model is
`meta.models`. `meta.mph` holds the rest:

- `stages`: for `find` and `verify`, a `prompt_hash` and a `tools_hash`.
  The prompt hash covers the stage's standing instructions: the system
  prompt, the closing instruction of the opening message, the nudge and
  the time-up turn. The tools hash covers every tool definition offered,
  in order: name, description and schema. Both are `sha256:` hashes of
  content, so they move only when that text does.
- `commit` and `modified`: the commit buggrit was built from and whether
  its tree had uncommitted changes, from the Go build info. A build
  without VCS information, such as `go run`, `-buildvcs=false` or a build
  outside a git checkout, records an empty `commit` and `modified` false.

The split says which kind of change a run carries. A prompt edit moves
`prompt_hash`, and a new or changed tool moves `tools_hash`. How the
opening message packs the pass's input is code, so a packing change
moves only `commit`.

**Average within an identity group, and compare groups side by side.**
A group is runs that share the model settings, `mph`, `limits` and
`review` settings (thresholds, include and exclude), in one repository
and under one label: a label
names an experiment's variant, and repositories differ in their code
and instructions. Averaging runs across groups mixes different things
into one number, while placing two groups' averages next to each other
is the comparison. Runs from before `mph` was recorded have none and
form their own group.

## Reading the data

Connect read-only, as in [database.md](database.md#reading-the-data),
and pass the run with `-v run=<uuid>`. Every query below runs in a
Postgres test, so it stays in step with the schema.

```sql
-- Recent runs.
SELECT id, started_at, repo, pr, left(head_sha, 7) AS head, label, dry_run,
       meta->'models'->'find'->>'model' AS find_model,
       outcome->>'status' AS status, complete, events_written, events_emitted
FROM buggrit.run
ORDER BY started_at DESC
LIMIT 20;
```

```sql
-- One run's events in order, as JSON lines (psql -At -v run=<uuid> > run.jsonl).
SELECT json_build_object('seq', seq, 'at', at, 'kind', kind, 'session', session, 'call', call, 'payload', payload)
FROM buggrit.event
WHERE run_id = :'run'
ORDER BY seq;
```

```sql
-- Turns per stage and phase, with tool calls per turn.
SELECT c.session, c.payload->>'phase' AS phase, count(*) AS turns,
       round(avg(t.tools), 2) AS tools_per_turn,
       sum((c.payload->'response'->'usage'->>'InputTokens')::int) AS input_tokens,
       sum(c.latency) AS model_ms
FROM (
    SELECT session, call, payload, (payload->>'latency_ms')::bigint AS latency
    FROM buggrit.event WHERE run_id = :'run' AND kind = 'call'
) c
LEFT JOIN LATERAL (
    SELECT count(*) AS tools FROM buggrit.event t
    WHERE t.run_id = :'run' AND t.kind = 'tool' AND t.session = c.session AND t.call = c.call
) t ON true
GROUP BY c.session, c.payload->>'phase'
ORDER BY c.session, phase;
```

```sql
-- Tool reads the opening could have carried: get_diff of a file the
-- opening already showed in full, and any read repeated in the session.
WITH shown AS (
    SELECT session, f->>'path' AS path
    FROM buggrit.event, jsonb_array_elements(payload->'diff') AS f
    WHERE run_id = :'run' AND kind = 'opening' AND NOT coalesce((f->>'truncated')::boolean, false)
), reads AS (
    SELECT session, call, payload->>'name' AS tool, payload->'parameters' AS params,
           payload->'parameters'->>'path' AS path
    FROM buggrit.event
    WHERE run_id = :'run' AND kind = 'tool' AND payload->>'name' IN ('read_file', 'get_diff', 'grep', 'list_dir')
)
SELECT r.session, r.call, r.tool, r.params,
       CASE WHEN r.tool = 'get_diff' AND s.path IS NOT NULL THEN 'shown in the opening' ELSE 'repeated' END AS why
FROM reads r
LEFT JOIN shown s ON s.session = r.session AND s.path = r.path
WHERE (r.tool = 'get_diff' AND s.path IS NOT NULL)
   OR (SELECT count(*) FROM reads o WHERE o.session = r.session AND o.tool = r.tool AND o.params = r.params AND o.call < r.call) > 0
ORDER BY r.session, r.call;
```

```sql
-- Compare identity groups across live runs: wall time, turns, tool
-- calls, tokens, completion and findings, by identity group (see
-- Identity): the find columns only label a group, and group tells apart
-- groups that label alike.
WITH r AS (
    SELECT id, repo, label, meta,
           jsonb_build_object('models', meta->'models', 'mph', meta->'mph',
                              'limits', meta->'limits', 'review', meta->'review') AS identity
    FROM buggrit.run
    WHERE complete AND NOT dry_run
)
SELECT r.repo, left(md5(r.identity::text), 8) AS "group",
       r.identity->'models'->'find'->>'model' AS find_model,
       r.identity->'models'->'find'->>'reasoning_effort' AS effort,
       left(r.identity->'mph'->'stages'->'find'->>'prompt_hash', 15) AS prompt,
       left(r.identity->'mph'->'stages'->'find'->>'tools_hash', 15) AS tools,
       left(r.identity->'mph'->>'commit', 7) AS commit, r.label,
       count(DISTINCT r.id) AS runs,
       round(avg((res.payload->>'elapsed_ms')::bigint) / 1000.0) AS avg_wall_s,
       round(avg(calls.n), 1) AS avg_calls,
       round(avg(tools.n), 1) AS avg_tool_calls,
       round(avg(calls.input_tokens)) AS avg_input_tokens,
       round(avg(calls.output_tokens)) AS avg_output_tokens,
       round(100.0 * avg(((res.payload->>'done')::boolean)::int), 0) AS pct_done,
       round(avg(jsonb_array_length(coalesce(res.payload->'kept', '[]'))), 2) AS avg_findings_kept
FROM r
JOIN buggrit.event res ON res.run_id = r.id AND res.kind = 'result'
LEFT JOIN LATERAL (
    SELECT count(*) AS n,
           sum((payload->'response'->'usage'->>'InputTokens')::int) AS input_tokens,
           sum((payload->'response'->'usage'->>'OutputTokens')::int) AS output_tokens
    FROM buggrit.event WHERE run_id = r.id AND kind = 'call'
) calls ON true
LEFT JOIN LATERAL (
    SELECT count(*) AS n FROM buggrit.event WHERE run_id = r.id AND kind = 'tool'
) tools ON true
GROUP BY r.repo, r.identity, r.label
ORDER BY r.repo, find_model, effort, prompt, tools, commit, r.label, "group";
```

```sql
-- The finder's turn metrics by identity group, over live runs, for
-- changes that aim to cut turns (#72). front_load: of the files the
-- opening message names that the finder reads at some point (read_file or
-- get_diff calls that succeeded; get_diff without a path only lists the
-- changed files), the share it first reads on turn 1. The opening names
-- the files its diff shows and any file whose whole path its text carries
-- ("sub/a.go" doesn't name "a.go"): the changed-file and deferred lists
-- can be cut short, so a path counts only if the text shows it. The
-- match is textual, so it approximates what the opening carried: a space
-- counts as a boundary, so "docs/release notes.md" names "notes.md". A
-- named file never read isn't counted. front_load_sd is the
-- sample sd, empty unless two of the group's runs measure front_load.
-- reads_per_file and lines_per_read cover read_file calls that returned
-- lines, measured from the result's "(lines a-b of n)" header and its
-- truncation note (the pass clock's footer follows it). ctx_per_turn is a
-- find call's mean InputTokens, over the calls that returned a usage: the
-- context each turn carries. Each metric is computed
-- per run and then averaged over the group's runs, each run weighing the
-- same however many calls or reads it made. runs counts the runs in
-- which the finder made a call; a run with nothing to measure for a
-- metric (no named file read, no read_file that returned lines, or for
-- ctx_per_turn no call that returned a usage, as a failed call doesn't) is
-- left out of that metric's average and sd. Paths are trimmed and lose a
-- leading "./", as get_diff does; other spellings ("x/../a.go") aren't
-- cleaned. As in the comparison query, the find columns only label a
-- group, and group tells apart groups that label alike.
WITH r AS (
    SELECT id, repo, label,
           jsonb_build_object('models', meta->'models', 'mph', meta->'mph',
                              'limits', meta->'limits', 'review', meta->'review') AS identity
    FROM buggrit.run
    WHERE complete AND NOT dry_run
), reads AS (
    SELECT run_id, call, tool, path,
           CASE WHEN tool = 'read_file' THEN
               coalesce(substring(result FROM '\n\[truncated at line (\d+); call read_file with start_line=\d+ to continue\]\n')::int,
                        substring(result FROM '^[^\n]* \(lines \d+-(\d+) of \d+\)')::int)
               - substring(result FROM '^[^\n]* \(lines (\d+)-\d+ of \d+\)')::int + 1
           END AS lines
    FROM (
        SELECT run_id, call, payload->>'name' AS tool, payload->>'result' AS result,
               regexp_replace(regexp_replace(payload->'parameters'->>'path', '^\s+|\s+$', '', 'g'), '^\./', '') AS path
        FROM buggrit.event
        WHERE run_id IN (SELECT id FROM r) AND kind = 'tool' AND session = 'find'
          AND payload->>'name' IN ('read_file', 'get_diff')
          AND NOT coalesce((payload->>'is_error')::boolean, false)
    ) t
    WHERE path <> ''
), opening AS (
    SELECT run_id, string_agg(c->>'Text', E'\n') AS text
    FROM buggrit.event, jsonb_array_elements(payload->'message'->'Content') AS c
    WHERE run_id IN (SELECT id FROM r) AND kind = 'message' AND session = 'find' AND call = 1
      AND (payload->>'pos')::int = 0
    GROUP BY run_id
), named AS (
    SELECT run_id, f->>'path' AS path
    FROM buggrit.event, jsonb_array_elements(payload->'diff') AS f
    WHERE run_id IN (SELECT id FROM r) AND kind = 'opening' AND session = 'find'
    UNION
    -- A whole path: no path character before it, and none after it but a
    -- sentence's closing ".".
    SELECT reads.run_id, reads.path FROM reads JOIN opening USING (run_id)
    WHERE strpos(opening.text, reads.path) > 0
      AND opening.text ~ ('(?<![[:alnum:]_./-])' || regexp_replace(reads.path, '([^[:alnum:]_/-])', '\\\1', 'g')
                          || '(?![[:alnum:]_/-]|\.[[:alnum:]_])')
), front AS (
    SELECT run_id, count(*) FILTER (WHERE first_read = 1)::numeric / count(*) AS front_load
    FROM (SELECT run_id, min(reads.call) AS first_read FROM named JOIN reads USING (run_id, path)
          GROUP BY run_id, path) n
    GROUP BY run_id
), read_stats AS (
    SELECT run_id,
           count(*) FILTER (WHERE lines IS NOT NULL)::numeric
               / nullif(count(DISTINCT path) FILTER (WHERE lines IS NOT NULL), 0) AS reads_per_file,
           avg(lines) AS lines_per_read
    FROM reads
    GROUP BY run_id
), calls AS (
    SELECT run_id, count(*) AS turns,
           avg((payload->'response'->'usage'->>'InputTokens')::int) AS ctx_per_turn
    FROM buggrit.event
    WHERE run_id IN (SELECT id FROM r) AND kind = 'call' AND session = 'find'
    GROUP BY run_id
)
SELECT r.repo, left(md5(r.identity::text), 8) AS "group",
       r.identity->'models'->'find'->>'model' AS find_model,
       r.identity->'models'->'find'->>'reasoning_effort' AS effort,
       left(r.identity->'mph'->'stages'->'find'->>'prompt_hash', 15) AS prompt,
       left(r.identity->'mph'->'stages'->'find'->>'tools_hash', 15) AS tools,
       left(r.identity->'mph'->>'commit', 7) AS commit, r.label,
       count(*) AS runs,
       round(avg(f.front_load), 2) AS front_load,
       round(stddev_samp(f.front_load), 2) AS front_load_sd,
       round(avg(rs.reads_per_file), 2) AS reads_per_file,
       round(avg(rs.lines_per_read)) AS lines_per_read,
       round(avg(c.turns), 1) AS turns,
       round(avg(c.ctx_per_turn)) AS ctx_per_turn
FROM r
JOIN calls c ON c.run_id = r.id
LEFT JOIN front f ON f.run_id = r.id
LEFT JOIN read_stats rs ON rs.run_id = r.id
GROUP BY r.repo, r.identity, r.label
ORDER BY r.repo, find_model, effort, prompt, tools, commit, r.label, "group";
```

```sql
-- Recall by identity group over benchmark runs (benchmarking.md): each
-- run's credit for the known defects (found 1, partial ½; a person's
-- override replaces the judge's draft) over the benchmark's defects, and
-- its extra findings judged real or false, averaged within a group and a
-- benchmark.
WITH r AS (
    SELECT id, repo, label,
           jsonb_build_object('models', meta->'models', 'mph', meta->'mph',
                              'limits', meta->'limits', 'review', meta->'review') AS identity
    FROM buggrit.run
    WHERE dry_run
), s AS (
    SELECT run_id, experiment_id, count(*) AS defects,
           sum(CASE coalesce(override_verdict, verdict) WHEN 'found' THEN 1.0 WHEN 'partial' THEN 0.5 ELSE 0 END) AS credit
    FROM buggrit.score
    GROUP BY run_id, experiment_id
), x AS (
    SELECT run_id,
           count(*) FILTER (WHERE coalesce(override_verdict, verdict) = 'real') AS real_extras,
           count(*) FILTER (WHERE coalesce(override_verdict, verdict) = 'false') AS false_extras
    FROM buggrit.extra_finding
    GROUP BY run_id
)
SELECT b.name AS benchmark, r.repo, left(md5(r.identity::text), 8) AS "group",
       r.identity->'models'->'find'->>'model' AS find_model,
       r.identity->'models'->'find'->>'reasoning_effort' AS effort,
       left(r.identity->'mph'->>'commit', 7) AS commit, r.label,
       count(*) AS runs, max(s.defects) AS defects,
       round(avg(s.credit / s.defects), 2) AS avg_recall,
       round(avg(coalesce(x.real_extras, 0)), 1) AS avg_real_extras,
       round(avg(coalesce(x.false_extras, 0)), 1) AS avg_false_extras
FROM r
JOIN s ON s.run_id = r.id
JOIN buggrit.experiment e ON e.id = s.experiment_id
JOIN buggrit.benchmark b ON b.hash = e.benchmark
LEFT JOIN x ON x.run_id = r.id
GROUP BY b.hash, b.name, r.repo, r.identity, r.label
ORDER BY benchmark, find_model, effort, commit, r.label, "group";
```

```sql
-- Where a call's time went: provider attempts, and what they don't account
-- for (retry backoff, limiter waits, overhead).
SELECT c.session, c.call, (c.payload->>'latency_ms')::bigint AS call_ms,
       count(a.seq) AS attempts,
       coalesce(sum((a.payload->>'latency_ms')::bigint), 0) AS provider_ms,
       (c.payload->>'latency_ms')::bigint - coalesce(sum((a.payload->>'latency_ms')::bigint), 0) AS other_ms
FROM buggrit.event c
LEFT JOIN buggrit.event a ON a.run_id = c.run_id AND a.kind = 'attempt' AND a.session = c.session AND a.call = c.call
WHERE c.run_id = :'run' AND c.kind = 'call'
GROUP BY c.session, c.call, c.payload
ORDER BY c.session, c.call;
```

## Known gaps

- **Missing and zero look alike** in token usage: maestro-llms' `Usage`
  has no way to say a provider didn't report a count. Failed attempts carry
  no provider request ID, and an attempt's latency doesn't separate the
  network from the model. Both are tracked in
  [maestro-llms#112](https://github.com/SnapdragonPartners/maestro-llms/issues/112).
- **A call's settings are recorded before the stage's own**: a stage's
  `max_output_tokens` and `reasoning_effort` are applied below the
  recorder, so they're in `run.meta.models`, and each response's
  `applied_reasoning` says what the provider got.
- **No retention** yet: rows stay until someone deletes them
  (`DELETE FROM buggrit.run WHERE …` cascades to their events).
