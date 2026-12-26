# Operations runbook

## Health & readiness

- `GET /healthz` — process liveness; always 200 while the process is up.
- `GET /readyz` — dependency readiness; Postgres failure returns 503. Redis
  failure returns 200 with degraded component detail (`{"status":"degraded","components":{...}}`).
  Wire orchestrator readiness gates to this.
- `GET /version` — build metadata (version/commit/date/go).
- `GET /metrics` — Prometheus scrape (only when `METRICS_ENABLED=true`).

## Metrics

All metrics use the `vidra_search_` prefix on a private registry:

- `vidra_search_http_requests_total{method,route,status_class}` — RED rate/errors.
- `vidra_search_http_request_duration_seconds{method,route,status_class}` — latency.
- `vidra_search_suggest_duration_seconds` — the suggestion pipeline in isolation.
- `vidra_search_events_total{type,outcome}` — event intake, `outcome ∈
  {accepted,duplicate,failed,ignored,counted}`. Inspect failed event codes for
  malformed payloads, quotas or stale generations. V2 `accepted` can mean staged
  replay; it does not establish completed authority.
- `vidra_search_documents{eligible}` — corpus size by static eligibility
  (scrape-time gauge). A collapse to zero indicates an index wipe or a broken
  event feed.
- `vidra_search_event_lag_seconds` — delay between an event's `occurred_at` and
  its processing at intake. A rising tail means core's outbox is backing up.
- `vidra_search_rollup_duration_seconds{worker}` — background worker pass time.
- `vidra_search_worker_errors_total{worker}` — worker pass failures.
- `vidra_search_trending_gate_rejections_total{domain,reason}` — trending
  candidates rejected, `reason ∈ {distinct_users, wilson_min_volume}`. A high
  ratio is expected and healthy (the gates are doing their job).
- `vidra_search_reconcile_age_seconds` — seconds since the last `reconcile.end`
  receipt (`-1` if none on record). Alert if it exceeds ~48h. This measures
  delivery activity, not verified catalog completeness.
- `vidra_search_table_rows{table}` — approximate row counts (planner statistics)
  for the search schema, sampled at scrape time.

Route labels are always the bounded Echo template — never a raw URL — so
cardinality stays flat.

### Key PromQL queries

Copy-paste queries for the critical signals (dashboards + alert rules). All
`_bucket` histograms need the `sum by (le)` regrouping for `histogram_quantile`.

- **Suggestion latency (internal pipeline) p95/p99** — target p95 < 50 ms:
  ```promql
  histogram_quantile(0.95, sum by (le) (rate(vidra_search_suggest_duration_seconds_bucket[5m])))
  histogram_quantile(0.99, sum by (le) (rate(vidra_search_suggest_duration_seconds_bucket[5m])))
  ```
- **Search latency (internal) p95** — target p95 < 300 ms:
  ```promql
  histogram_quantile(0.95, sum by (le) (
    rate(vidra_search_http_request_duration_seconds_bucket{route="/internal/v1/search"}[5m])))
  ```
  (swap the route for `/internal/v1/suggestions` to see suggestion latency incl.
  HTTP framing; and `sum by (le, route)` to chart every endpoint at once.)
- **Event lag** (outbox → index freshness of *behaviour*) p95, seconds:
  ```promql
  histogram_quantile(0.95, sum by (le) (rate(vidra_search_event_lag_seconds_bucket[5m])))
  ```
  A rising tail means core's outbox is backing up — cross-check the outbox drain
  on the core side.
- **Queue / rollup backlog depth** — the worker-input tables (rows awaiting a
  rollup pass) and worker health:
  ```promql
  vidra_search_table_rows{table=~"behavior_events|query_log|events_inbox"}
  histogram_quantile(0.95, sum by (le, worker) (rate(vidra_search_rollup_duration_seconds_bucket[15m])))
  sum by (worker) (rate(vidra_search_worker_errors_total[15m]))
  ```
  Backlog that grows monotonically while `rollup_duration` is flat means a worker
  is wedged (check `worker_errors_total`).
- **Index freshness** — staleness of the document index vs the source catalogue:
  ```promql
  vidra_search_reconcile_age_seconds                 # seconds since last legacy end receipt; alert > 48h (172800)
  vidra_search_documents{eligible="true"}            # eligible corpus size; alert on a sharp drop
  ```
- **Unsafe-impression proxy.** Per-viewer visibility (mutes/blocks/sensitivity) is
  enforced in vidra-core when it hydrates the returned ids, so the true
  unsafe-impression rate is a core metric; the search-side proxies are the safety
  gates firing and the share of ineligible docs the index is holding (which the
  queries filter out but must never serve):
  ```promql
  sum by (reason) (rate(vidra_search_trending_gate_rejections_total[5m]))   # safety gates actively rejecting
  vidra_search_documents{eligible="false"}
    / ignoring(eligible) sum without(eligible) (vidra_search_documents)     # ineligible share of the index
  ```
  A trending-gate rejection rate that drops to zero (gates stopped firing) or an
  ineligible share trending toward the eligible set are the signals to alert on.

## Background workers (W2)

The single binary runs six ticker loops (cadences env-tunable; disable all with
`SEARCH_WORKERS_ENABLED=false`). The cursor-based rollups advance their bookmark
in `worker_cursors` in the SAME transaction as the writes they cover, so a crash
resumes rather than reprocesses; derived rows use deterministic ids so retries
are idempotent.

- `aggregates_rollup` (1m) — refreshes `query_aggregates` for the queries
  carrying new `query_log` rows. The cursor picks WHICH queries; every value
  written (`total_count`, `decayed_freq`, `distinct_users`, `first_seen`,
  `last_seen`) is **recomputed from the rows still inside
  `EVENT_RETENTION_DAYS`**, so an aggregate is what a reader recomputing from
  surviving evidence would get. The distinct-user recount counts distinct
  `user_id`s plus, for anonymous rows, distinct `subject_id`s — see "The
  anonymous distinct-user floor" below.
  - `decayed_freq` is anchored on the query's own `last_seen` (its newest
    SURVIVING row), which is what the old decay-then-increment approximated.
    Anchoring on `now()` instead would force every row to be rewritten on every
    pass just to stay comparable.
  - **Cost.** One extra grouped scan of rows the recount CTE already reads.
    Measured on a throwaway `postgres:18-alpine` with 300k `query_log` rows over
    5000 distinct queries: a steady-state pass (500 new rows) 94 ms → **146 ms**;
    a worst-case pass folding the whole table as one batch (a first pass or a
    backfill) 396 ms → **566 ms**. Both are well inside the 1-minute cadence and
    the 2-minute job timeout.
- `engagement_rollup` (5m) — derives `video.meaningful_watch` from qualifying
  `video.watch_progress`, applies the meaningful-watch projection weight, and
  **clears and rebuilds** `query_video_engagement` from the retained
  `behavior_events`.
  - The cursor governs DERIVATION only (a derived row must produce its projection
    weight and trend bump exactly once). The counter rebuild has no cursor and
    runs on every pass, **including passes with no new events** — that is the only
    way a counter can FALL when retention or a user's deletion takes its evidence
    away. Until this changed, the counters were a cumulative cursor fold nothing
    pruned: the same shape the co-visitation counters had before `0017`, and
    these are read live (advanced recall on `clicks > 0`, plus the stage-2 CTR
    and meaningful-watch-rate features).
  - **Cost.** ONE grouped scan of the retained impression/click/watch ledger,
    served by `behavior_events_type_occurred_idx` — strictly less work than
    `covis_rollup`, which self-joins the same ledger twice. Same throwaway
    Postgres, 45k distinct (query, video) pairs: 200k events **~0.21 s**, 400k
    events **~0.29 s** per pass, plus a ~9 ms `DELETE`. If it ever stops keeping
    up, the knobs are the covis ones: raise `SEARCH_ENGAGEMENT_INTERVAL` or lower
    `EVENT_RETENTION_DAYS`. The whole table is rewritten each pass; autovacuum
    reclaims it, exactly as for the `item_neighbors` rebuild.
- `sessionizer` (5m) — derives `search.reformulated` / `search.abandoned` over
  settled `query_log` rows.
- `trending_sweeper` (1m) — decays + prunes the Redis trend ZSETs and republishes
  the gated `trend:q:top` / `trend:v:top` lists.
- `retention` (24h) — deletes aged events, prunes the inbox + low-weight
  projections.
- `reconcile_guard` (10m) — warns + sets the reconcile-age gauge when no
  `reconcile.end` receipt has arrived within `~48h`. It does not verify completeness.
- `home_rankings` (5m) — stores the first 500 videos of the home feed's trending
  (per language) and most-viewed orders, once more than 10,000 videos are
  eligible. Those two orders can then be about five minutes old. A takedown is
  not: eligibility and sensitivity are checked on every request.
- `popular_documents` (5m) — stores the 20,000 most viewed videos, once more
  than 50,000 are eligible. A search whose words are in 50,000 videos or more
  ranks only the matches among those and the 50,000 newest, and reports its total
  as "at least 50,000". Until the job has run, such a search ranks every match,
  which is slower. A takedown applies at once.
- `tag_counts` (5m) — stores how many eligible videos carry each tag, which
  orders the tag suggestions, once more than 10,000 videos are eligible. The
  counts can then be about five minutes old; a tag whose videos were all taken
  down is dropped at once.
- `title_words` (15m) — lists the words used in video titles (in at least two, once
  more than 10,000 videos are eligible). When no video, channel or tag starts with
  what a viewer typed, suggestions replace each misspelt word with the closest of
  these, and so does a search that finds nothing. A new word can take 15 minutes to
  be used; the videos shown are always current.
- `suggestible_reeval` (24h) — recomputes `query_aggregates.suggestible` AND the
  popularity counters (`total_count`, `decayed_freq`, `first_seen`, `last_seen`)
  for EVERY row against the surviving `query_log`, not just rows with new
  traffic. The 1-minute rollup's batch join is INNER, so a query that goes QUIET
  after a user clears their history is never in it — this pass is the only thing
  that reaches it, and it is what makes "recomputed within a day" true.
  Batched at 10k, logs `changed` plus a sample; `SEARCH_REEVAL_DRY_RUN=true`
  makes it report-only. See "Re-evaluate suggestibility" below.
  - **The first pass after this upgrade will report a large `changed`.** The two
    counters were previously cumulative and could only grow, so on an instance
    with history behind it most rows move at once. That is the correction
    landing, not a fault — run the dry run first if you want its size before it
    happens.

W3 adds four more loops (wired as generic periodic jobs; also runnable one-shot
via `SEARCH_RUN_JOB=<name>`):

- `covis_rollup` (15m; a full rebuild every pass, no cursor) — re-pairs the
  RETAINED `behavior_events` into sessionized co-watch/co-search pairs and
  rebuilds the `item_neighbors` shrunk-cosine index from them
  (λ=`SEARCH_COVIS_LAMBDA`=10, top-M=`SEARCH_COVIS_TOP_M`=100, window
  `SEARCH_COVIS_WINDOW_SECONDS`=3600).
  - **It carries the k-anonymity floor**, and on `MIN_QUERY_USER_COUNT` — the
    same knob autosuggest and trending gate on, not a separate one. A pair is
    published only once that many distinct subjects co-visited it, so raising the
    floor for autosuggest also thins the related rail. On a quiet instance the
    visible symptom is an EMPTY related/"watch next" rail in advanced mode while
    the ledger is full of co-visits: the pairs just have fewer than
    `MIN_QUERY_USER_COUNT` people behind them. Confirm it before touching
    anything else — the first query is the pair count the rollup itself computes,
    read straight off the ledger:
    ```sql
    WITH ev AS (
      SELECT id, session_id, video_id, occurred_at FROM search.behavior_events
       WHERE type IN ('video.play_started', 'video.meaningful_watch')
         AND session_id IS NOT NULL AND video_id IS NOT NULL)
    SELECT count(*) AS pairs FROM (
      SELECT DISTINCT least(n.video_id, p.video_id), greatest(n.video_id, p.video_id)
        FROM ev n JOIN ev p
          ON p.session_id = n.session_id AND p.id < n.id AND p.video_id <> n.video_id
         AND abs(extract(epoch FROM (n.occurred_at - p.occurred_at))) <= 3600) d;
    SELECT count(*) AS published FROM search.item_neighbors WHERE model_version='covis-v1';
    ```
    A large `pairs` with `published` at 0 is the floor doing its job on a small
    audience, not a broken rollup. (`search.co_watch` / `search.co_search` used to
    answer the first question; they are **retired** as of migration `0017` —
    nothing reads or writes them, and they are dropped a release later. A `SELECT`
    on them now returns whatever was in them when the last accumulating release
    stopped, which is why the query above goes to the ledger instead.)
  - **The rebuild runs every pass even with no new events, and everything it
    publishes is a function of the retained ledger alone** — the co-occurrence
    counts and the cosine's normalization mass as well as the floor's subject
    counts. That is what makes an edge disappear, or its score fall, once
    retention deletes the evidence behind it. Until `0017` the counts came from
    cumulative counters nothing pruned, so a score kept counting co-visits the
    instance had already deleted.
  - **Cost.** Two self-joins of the retained ledger, one per source, bounded by
    **session size × retained sessions** — never by lifetime volume, because pairs
    only form inside one `session_id` and the ledger is capped by
    `EVENT_RETENTION_DAYS`. Measured on a throwaway `postgres:18-alpine` on a
    laptop, one pass over a synthetic retained ledger:

    | retained ledger | distinct pairs | per pass |
    | --- | --- | --- |
    | 200k events, 40k sessions × 5 | 20k | ~0.6 s |
    | 400k events, 80k sessions × 5 | 20k | ~1.3 s |
    | 200k events, 10k sessions × 20 | 95k | ~2.9 s |

    Linear in retained events at fixed session length; the quadratic term is
    session LENGTH (a session of *k* events contributes *k(k−1)/2* pairs), which
    is why the middle row and the last row hold the same number of rows and differ
    fivefold. This is not new work: the support CTEs have re-paired the ledger
    every pass since the floor shipped, and dropping the cursor pass makes the job
    measurably cheaper than before (same fixtures: 0.66 → 0.61 s and 3.05 → 2.88 s
    for the rebuild, plus a whole accumulation pass no longer run at all).
    If this loop starts overrunning the worker's 2-minute job timeout
    (`worker: job failed` with a context deadline in the logs, and a flat
    `vidra_search_rollup_duration_seconds{worker="covis_rollup"}`), lower
    `EVENT_RETENTION_DAYS` or raise `SEARCH_COVIS_INTERVAL` before reaching for the
    floor.
- `model_loader` (1m) — hot-swaps the active learned ranker (checksum-verified)
  behind an atomic pointer; a bad artifact keeps the previous model/heuristic.
- `shadow_eval` (1h) — scores shadow rankers over recent impressions
  (`SEARCH_SHADOW_EVAL_DAYS`=14 look-back); writes `models.metrics` + gauges.
- `experiment_refresh` (5m) — reloads enabled experiment definitions into RAM.

W3 metrics:

- `vidra_search_loaded_model{kind,version}` — the currently-served model (value 1
  on the active version label); `kind=ranker version=heuristic-v1` means no learned
  model is loaded.
- `vidra_search_model_load_errors_total` — learned-artifact load failures. Any
  increase means an active model is missing/corrupt/malformed and the service is
  falling back — investigate the artifact + its `models` row.
- `vidra_search_shadow_eval{version,metric}` — shadow NDCG@10 / MRR@10 and the
  `vs_production` / `vs_heuristic` deltas per shadow model version.

Trending gates (before exposure): a distinct-user floor (HLL) `≥
MIN_QUERY_USER_COUNT`, a Wilson lower-bound min-volume gate
(`SEARCH_TRENDING_WILSON_FLOOR`, default 0.10), and a per-user contribution cap
(`SEARCH_TREND_CAP_WINDOW`, default 1h).

## Degradation contract

vidra-search is a **soft dependency**. Every failure mode is core's cue to fall
back silently, so the frontend never sees a 5xx caused by search:

- **suggestions** → the pipeline itself already returns `200` with an empty list
  on any internal error; core additionally falls back to a local title-prefix
  query.
- **search** → core falls back to its own `SearchPublicVideos` SQL.
- **recommendations** → core falls back to trending/recent (home) or
  same-channel/same-category (related).

Operationally: if this service is unhealthy, discovery quality degrades but the
platform keeps serving. Do not page on a single search outage unless it is
sustained; do alert on `readyz` flapping and on a rising event `failed` rate.

## Event intake

- `POST /internal/v1/events` accepts ≤500 events per batch. Each is deduped via
  `events_inbox` and applied inside its own savepoint, so one bad event lands in
  the `failed[]` array without failing the batch.
- V1 replays are safe by construction: an identical batch returns all `duplicates`
  with zero state change.

## Reconciliation

vidra-core periodically re-sends the full eligible catalog as
`reconcile.begin` → `reconcile.page`* → `reconcile.end`, stamping every touched
document with the run's `reconcile_run_id`. Pages refresh documents, but a legacy
end is only a receipt. It cannot prove that all pages arrived or that a document
omitted by one run was not published during another. Ends therefore leave
document eligibility unchanged, including when runs overlap or delivery retries.

Individual suppression events still hide documents. Repairing missed deletions
requires verified, atomic full-snapshot activation. Legacy reconciliation cannot
establish catalog completeness; v2 requires a compatible producer and independent
runtime qualification before activation.

- If reconciliation stops (no end receipt for a long window), the index can
  drift stale. The `reconcile_guard` worker (W2) sets
  `vidra_search_reconcile_age_seconds` and logs a warning past ~48h; also watch
  the `vidra_search_documents` gauge against the expected catalog size. Neither
  the age nor a matching count proves exact membership.

## Canonical full observations (v2)

The HMAC-authenticated `/internal/v2/catalog/{status,epoch,events}` operations
support local full snapshots. Status reports exact completed epoch, generation
and manifest separately from pending diagnostics. Accepted events can be staged
only; verify completed status rather than accepted counts or the legacy age gauge.
Epoch CAS returns `204`; fetch and verify status independently afterward.

Initialize only with a compatible producer that retains its own verified full
manifest and has passed paired recovery and fallback qualification. Initialization
disables v1 catalog mutations. Catalog reads then require
`X-Vidra-Catalog-Epoch` and `X-Vidra-Catalog-Generation`; absent, stale or unready
authority returns `503`. Supplying either header always requires initialized
authority, including after restore. Before initialization, legacy reads require
both headers to be absent. Dependency `/readyz`, history and configuration remain
separate. Receiver protocol support alone does not qualify a release or deployment.

Shipped catalog producers emit local documents only. Local full activation
preserves existing remote projection rows. External/custom v1 remote catalog
writers are unsupported after local v2 initialization: their catalog events fail
explicitly. There is no advertised remote v2 scope.

After initialization, eligible foreign projection also makes all catalog reads
return `503` for SQL fallback. Those rows remain stored; ineligible foreign rows
do not block matching local reads. Completed local status remains unchanged.

Each complete request is limited to 1 MiB. Pending snapshots allow at most
512 MiB of canonical document-array bytes, 100,000 documents and 1,024 nonempty
pages. Overflow fails explicitly; no truncation occurs. Pending admission expires
after 24 hours; hourly cleanup deletes expired payloads while retaining permanent
epoch and generation fences. An expired highest generation needs a fresh capture.

Full snapshots seed counters for new rows and preserve existing views/likes.
The bundled producer currently has no stats emitter; verified metadata membership
does not establish ranking-counter freshness.

For an incompatible binary rollback, stop core catalog delivery and unset
`SEARCH_SERVICE_URL` before changing the receiver. Retain the additive schema;
disabling advanced ranking alone does not stop delivery. Recovery requires a fresh
verified full before discovery uses the receiver again.

## Model registry & rollback (W3)

Learned rankers are trained offline (`training/`), registered as
`status='shadow'`, shadow-evaluated, then **manually** activated. See
`docs/evaluation.md` for the full shadow → activate runbook. Serving never depends
on a learned model: the heuristic ranker is always available, and any
load/checksum failure falls back to it (`vidra_search_model_load_errors_total`).

- **Activate a shadow model** (retires the previous active ranker; the
  `model_loader` worker hot-swaps within ~1m):
  ```bash
  make activate-model VERSION=ranker-20260713120000
  ```
- **Roll back to the previous version** — re-activate it (this retires the current
  one). If you know the previous version:
  ```bash
  make activate-model VERSION=ranker-20260701090000
  ```
  Or by hand:
  ```sql
  BEGIN;
  UPDATE search.models SET status='retired' WHERE kind='ranker' AND status='active';
  UPDATE search.models SET status='active', activated_at=now()
    WHERE kind='ranker' AND version='<previous-version>';
  COMMIT;
  ```
- **Emergency: disable the learned ranker entirely** — retire the active row; with
  no active ranker the loader reverts to the heuristic on its next pass:
  ```sql
  UPDATE search.models SET status='retired' WHERE kind='ranker' AND status='active';
  ```
- **Remove a bad artifact** — after retiring its row, delete
  `${MODEL_DIR}/ranker-<version>.txt`. A corrupt/missing artifact for an active
  model is already non-fatal (the loader keeps the previous model + logs +
  increments the load-error metric, and does not modify the `models` row).

Confirm the served model with `vidra_search_loaded_model{kind="ranker"}` or:
```sql
SELECT version, status, activated_at FROM search.models WHERE kind='ranker' ORDER BY id DESC;
```

## Common tasks

- **Apply migrations**: `make migrate-up` from a checkout, or the service image's
  own `migrate up` subcommand — `docker compose run --rm api migrate up`, or
  `docker run --rm -e DATABASE_URL=… ghcr.io/<owner>/vidra-search:<tag> migrate up`
  (the arguments append to the image's `ENTRYPOINT`; there is no `api` on
  `PATH`, and `api` here is this repo's compose service — use the search
  service's name in a deployment stack). The migrations are compiled into the
  binary and the ledger table
  (`public.vidra_search_migrations`) is pinned in code — table *and* schema — so
  the deployed image needs neither the `migrate` CLI nor a checkout of
  `migrations/`, and a DSN carrying a `search_path` — directly, or smuggled
  through `options` — is refused rather than allowed to open a second ledger in
  another schema. (An `options` value that sets anything else, say
  `-c statement_timeout=30s`, is passed through untouched.)
  `DATABASE_URL` is required: the migrator has no dev fallback.
- **Check the schema version**: `make migrate-version`, or
  `docker compose run --rm api migrate version` — prints
  `version=… dirty=… table=vidra_search_migrations` and exits non-zero on a dirty
  ledger (a half-applied migration; repair it and force the version before
  deploying). It changes no schema of yours, but it is not strictly read-only:
  golang-migrate CREATEs the (empty) ledger table when it is missing, so running
  it against a never-migrated database leaves `vidra_search_migrations` behind.
- **Repair a dirty ledger**: finish or undo the failed migration's SQL by hand,
  then record where the schema actually is:
  ```bash
  docker compose run --rm migrate migrate force <version> --yes-i-know
  ```
  (Run it on the `migrate` service, not `api`: `migrate` owns this compose
  file's only `build`, so a host without a `vidra-search:dev` image builds one
  instead of trying to pull it. The trailing arguments replace the service's own
  `migrate up`, so nothing runs against the half-repaired schema, and its only
  dependency is postgres — no `--no-deps` needed.)
  The flag is mandatory — forcing rewrites the recorded version **without
  running any migration**, so a wrong number makes the next `migrate up` skip
  migrations that never ran. The command prints the ledger before and after.
  `--yes-i-know -1` empties the ledger entirely (`migrate up` then re-applies
  everything from 0001).
- **Suppress a suggestion** (an abusive or unwanted string has reached
  instance-wide autosuggest). Autosuggest promotes a query once
  `MIN_QUERY_USER_COUNT` distinct users have issued it; `query_aggregates.banned`
  is the operator override, and these three internal routes are its only write
  path. Bans are **global** — they are not per-viewer and carry no viewer state.
  ```bash
  # Sign the DECODED path (see the HMAC construction in README.md); send the
  # percent-escaped form on the wire.
  sign() {  # sign <METHOD> <DECODED_PATH>
    ts=$(date +%s)
    sig=$(printf '%s\n%s\n%s' "$ts" "$1" "$2" \
      | openssl dgst -sha256 -hmac "$INTERNAL_SECRET" -r | cut -d' ' -f1)
    printf 'X-Vidra-Internal-Auth: v1:%s:%s' "$ts" "$sig"
  }
  BASE=http://vidra-search:8080

  # Ban. The service normalizes the segment, so the display form works and the
  # response echoes the aggregate key that actually moved.
  curl -sS --path-as-is -X PUT -H "$(sign PUT '/internal/v1/suggestions/bans/buy cheap followers')" \
    "$BASE/internal/v1/suggestions/bans/buy%20cheap%20followers"

  # Review the ban list (paged) before reversing someone else's ban.
  curl -sS -H "$(sign GET /internal/v1/suggestions/bans)" \
    "$BASE/internal/v1/suggestions/bans?limit=50"

  # Lift a ban (idempotent).
  curl -sS --path-as-is -X DELETE -H "$(sign DELETE '/internal/v1/suggestions/bans/buy cheap followers')" \
    "$BASE/internal/v1/suggestions/bans/buy%20cheap%20followers"
  ```
  - **A ban takes effect immediately**, with one bound: suggestion responses for
    prefixes of **3 characters or fewer** are cached in Redis for 60s, so a very
    short prefix can keep serving the banned string for up to a minute. Do not
    flush the cache; wait it out.
  - **A ban does not decay and is never pruned.** It survives every
    `aggregates_rollup` pass (the rollup carries `banned` forward and folds it
    into the recomputed `suggestible` flag), `suggestible_reeval` never writes
    `banned` at all and holds a banned row at `suggestible = false` regardless of
    traffic, and nothing deletes `query_aggregates`. Review the list periodically
    — a ban placed today is still in force a year from now.
  - **Banning a string with no traffic yet works**: it inserts a zero-count
    placeholder, so a known-bad phrase can be pre-empted before it ever reaches
    the suggestion threshold.
  - **Unbanning does not itself re-suggest.** It clears `banned` only. The query
    returns to autosuggest at the next `aggregates_rollup` pass that sees traffic
    for it, or at the next `suggestible_reeval` pass if its *existing* `query_log`
    rows still clear the distinct-user threshold. Either way the threshold is
    re-earned from real distinct users — an unban can never promote a string that
    never cleared it. Once the evidence has aged out, the query does not return.
  - This is a **suggestion** ban, not a search ban. It removes the string from
    autosuggest completions; it does not hide videos, and it does not stop anyone
    typing the query and getting results. Video-level suppression is vidra-core's
    job.
  - To audit by hand:
    ```sql
    SELECT normalized_query, display_query, distinct_users, total_count, last_seen
    FROM search.query_aggregates WHERE banned ORDER BY normalized_query;
    ```
- **Re-evaluate suggestibility** (autosuggest is offering strings your instance
  can no longer justify). Three mechanics used to make a suggestion permanent:
  `suggestible` is keyed on `distinct_users >= MIN_QUERY_USER_COUNT` (not on the
  decaying `decayed_freq`, which is only a sort key); the rollup's recount INNER
  JOINs its new-traffic batch, so a query with no new traffic is never
  re-evaluated; and `query_aggregates` appears in no `DELETE` in the schema, so
  retention prunes the `query_log` rows that justified a suggestion while the
  suggestion itself survives. `suggestible_reeval` closes all three by re-running
  the rollup's own predicate over every row against the surviving `query_log`.
  It now recomputes `total_count` / `decayed_freq` / `first_seen` / `last_seen`
  in the same sweep, for the same reason: a quiet query is unreachable by the
  rollup, so this is the only pass that can retract the volume a deleted or
  aged-out search contributed to it. `decayed_freq` is autosuggest's sort key,
  so this decides ORDER even where it does not decide membership.

  **Always dry-run first.** A remediation that silently empties autosuggest is a
  worse outcome than the bug it closes.
  ```bash
  # What WOULD change, and a sample of which rows — writes nothing.
  docker compose run --rm \
    -e SEARCH_RUN_JOB=suggestible_reeval -e SEARCH_REEVAL_DRY_RUN=true \
    vidra-search
  # Apply it, once the count looks like what you expect.
  docker compose run --rm -e SEARCH_RUN_JOB=suggestible_reeval vidra-search
  ```
  - **It never un-bans.** `banned` is not in the UPDATE's SET list, so the pass is
    structurally incapable of clearing a ban; a banned row is held at
    `suggestible = false` however much traffic it receives.
  - **It refuses to run on an empty ledger.** If no `query_log` row falls inside
    the retention window the pass logs a WARN and skips, rather than concluding
    that nothing on the instance is supported and un-suggesting everything. That
    is the reconcile-orphan failure mode; if you see this WARN, find out why the
    ledger is empty before doing anything else.
  - **Bounded**: 10k rows per statement, at most 1M rows per pass; a larger
    backlog is finished by the next tick. Only rows whose flag actually moves are
    written, so a steady-state pass is a no-op.
  - **Cold start is unaffected.** A fresh instance's `query_aggregates` is empty,
    and autosuggest's other four streams (title / channel / tag prefixes and the
    signed-in user's own history) are derived from `documents`, not from
    aggregates — so this pass has nothing to take away on day one. No grace period
    is applied deliberately: a grace period would serve suggestions that no
    surviving evidence supports, which is the bug, just time-boxed.
  - Same cache bound as a ban: suggestion responses for prefixes of **3 characters
    or fewer** are cached in Redis for 60s, so a very short prefix can keep
    serving a just-un-suggested string for up to a minute.
  - **What is my instance currently suggesting?** `ListBannedSuggestions` shows
    what is banned; nothing yet shows what is live. Until that surface exists:
    ```sql
    SELECT normalized_query, display_query, distinct_users, decayed_freq, last_seen
    FROM search.query_aggregates
    WHERE suggestible AND NOT banned ORDER BY decayed_freq DESC LIMIT 100;
    ```
- **The anonymous distinct-user floor** (`query_log.subject_id`, migration 0016).
  The floor that promotes a query into instance-wide autosuggest counts distinct
  `user_id`s plus, for rows with no `user_id`, distinct anonymous subjects:
  ```sql
  count(DISTINCT ql.user_id)
    + count(DISTINCT CASE WHEN ql.user_id IS NULL THEN COALESCE(ql.subject_id, ql.session_id) END)
  ```
  `subject_id` is derived by vidra-core (keyed, day-scoped, address-based, never
  client-supplied); `session_id` comes from a client header and is therefore
  forgeable, which is the hole this closes.
  - **The `COALESCE` is the transition, and it is deliberate.** Every `query_log`
    row written before 0016 has `subject_id IS NULL`. Counting the subject alone
    would drop their evidence the moment the column landed, and the nightly
    `suggestible_reeval` pass — which re-applies the floor to EVERY aggregate row
    — would then un-suggest the instance's whole autosuggest corpus in one sweep.
    The fallback keeps those rows counting exactly as they did before; they age
    out on their own at `EVENT_RETENTION_DAYS` / `search_event_retention_days`
    (default 90), so the hole closes gradually instead of at a cliff.
  - **No deploy-ordering constraint.** The column is nullable with no backfill, so
    search may be deployed before or after the core release that emits
    `subject_id`. Deploy search first and nothing changes until core catches up;
    deploy core first and the field is simply ignored by the older search.
  - **When can the `COALESCE` be dropped?** Not on a date — on a measurement. Drop
    it only once the share of anonymous rows carrying no subject is negligible on
    YOUR instance, because core deliberately emits no subject when it cannot
    derive one (an unusual transport, a malformed `RemoteAddr`, or an install with
    no signing secret), and those rows would then count zero:
    ```sql
    SELECT count(*) FILTER (WHERE subject_id IS NULL) AS no_subject,
           count(*)                                    AS anonymous_rows,
           round(100.0 * count(*) FILTER (WHERE subject_id IS NULL)
                       / NULLIF(count(*), 0), 2)       AS pct_no_subject
    FROM search.query_log
    WHERE user_id IS NULL AND submitted_at >= now() - interval '7 days';
    ```
    A `pct_no_subject` that stays near 0 for a full retention window means the
    fallback is dead weight and the `COALESCE` can go. A `pct_no_subject` that
    stays high means core cannot derive subjects on your topology — fix that
    first; dropping the fallback there would silently stop counting your anonymous
    traffic and thin autosuggest with nothing in the logs to explain it.
  - **Trending counts the same subject, and feels the NAT collapse harder.** The
    trending distinct-user HLL and the per-subject contribution cap
    (`SEARCH_TREND_CAP_WINDOW`) key on `subjectOf` — user id, else `subject_id`,
    else `session_id`, the same order as the floor. Before that, one machine
    rotating `X-Vidra-Session` presented N identities to both gates at once and
    could take rank 1 of the published trending list from a single request loop.
    The cost is the mirror image: a campus/CGNAT egress is ONE contributor, so a
    query popular only behind one shared address now fails the distinct-user gate
    instead of merely ranking lower.
    - **The `SEARCH_TREND_CAP_WINDOW` interaction is a non-event.** The cap lets
      one identity bump the ranking once per window (default 1h). Any identity
      that OUTLIVES the window contributes exactly once per window regardless of
      its total lifetime, so moving from a session-lived id to core's 24h subject
      does not change a real visitor's ranking ceiling. Only an identity SHORTER
      than the window behaves differently — and that is the attacker.
    - **The symptom to watch is trending going quiet.** A reverse proxy that does
      not forward the client address makes `c.RealIP()` the proxy for every
      visitor, so the WHOLE instance collapses into one subject and trending
      empties silently. It shows up as a climbing
      `vidra_search_trending_rejections_total{reason="distinct_users"}` with a
      shrinking `trend:q:top` / `trend:v:top`. Confirm it from the query log —
      one subject serving your whole anonymous audience is the tell:
      ```sql
      SELECT count(DISTINCT subject_id) AS subjects, count(*) AS anonymous_rows
      FROM search.query_log
      WHERE user_id IS NULL AND submitted_at >= now() - interval '24 hours';
      ```
      `subjects` in the low single digits against a large `anonymous_rows` means
      fix the proxy's forwarded-address configuration; it is not a search bug and
      no search-side knob compensates for it.
    - **What this does not close.** The subject rotates daily, so one address
      presents up to `TREND_WINDOW_DAYS` (default 2) distinct subjects inside the
      HLL window. At the default `MIN_QUERY_USER_COUNT` of 3 that is still short
      of the floor; at a floor of 2 the Wilson min-volume gate is what stops a
      midnight-straddling single-address attack, so do not lower both knobs at
      once.
  - **Both queries must move together.** `rollups.sql` and `reevaluation.sql`
    carry the counting expression byte-for-byte identically, on purpose: the
    re-evaluation pass is the rollup's recount with the batch `INNER JOIN`
    removed. Change one and not the other and `suggestible` flaps — every row one
    pass moves, the other moves back, on every cycle.
    `TestFloorPredicateIsSharedByRollupAndReevaluation` fails the build on a
    one-sided edit.
- **Regenerate typed queries** after a SQL change: `make sqlc` then commit
  `internal/store/sqlcgen`; `make sqlc-verify` guards drift in CI.
- **Reseed a load-test corpus**: `COUNT=100000 make seed-loadtest`.
- **Run a rollup once** (debug): `SEARCH_RUN_JOB=covis_rollup make covis-rollup`,
  or `make shadow-eval`. `SEARCH_RUN_JOB=suggestible_reeval` runs the
  suggestibility pass once and exits.
- **Train a shadow ranker**: see `training/README.md` and `docs/evaluation.md`.
- **Dev Postgres refuses to start** after the image moved to `postgres:18`
  ("database files are incompatible with server", or a `pg_upgrade` hint): the
  `search_postgres_data` volume holds a cluster from an older major, and mounting
  it at the path postgres:18 expects does not convert it. Local data is
  disposable — `make reset` (`docker compose down -v`) drops the volume and the
  next `docker compose up` re-migrates a fresh one. A *production* database is
  never reset this way: it needs a real `pg_upgrade`/dump-restore.
