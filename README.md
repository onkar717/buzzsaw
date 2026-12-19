# Buzzsaw

**Buzzsaw cuts CI minutes.** It measures what your CI really costs, diagnoses where the minutes go, and sizes the runners and merge queue you need to hit a target merge rate.

Open source (Apache-2.0), GitHub Actions first, Tekton next.

## Why

Per-run speedups are not enough at high merge rates. The metric that matters is **runner minutes per merged PR**, because stale bases and reruns multiply the cost of every PR. Buzzsaw reports that number, shows the sinks behind it, and models what capacity you need.

## Quickstart

```sh
make build
export GH_TOKEN=$(gh auth token)   # or rely on `gh auth token` automatically

bin/buzzsaw measure  --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16 --branch main
bin/buzzsaw diagnose --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16
bin/buzzsaw size     --merges-per-year 250000
bin/buzzsaw serve    --addr 127.0.0.1:8088
bin/buzzsaw queue shadow --repo OWNER/REPO --base main
bin/buzzsaw unstick  --repo OWNER/REPO --profile hive     # read-only PR backlog triage
bin/buzzsaw loop     --repo OWNER/REPO --profile hive     # unstick and queue feed each other (dry run)
```

`queue` has three subcommands: `run` (live adapter, temporary branches; `--forge github|forgejo|gitea|gitlab`), `shadow` (virtual queues, read-only against a live repo) and `report` (summarise an event log). See `docs/design-merge-queue.md`. With `--hive-url` the queue also waits for reviews without ejecting (`docs/review-readiness.md`). Review wait, in-review time, history and `/metrics`: `docs/review-time.md`.

`diagnose` also prints a waste table: runner minutes that produced no result, by class (unchanged scheduled runs on the same SHA, duplicate same-SHA triggers, reruns that stayed red, timed out jobs, cancelled jobs, wait or polling jobs holding a runner idle). Each job is counted in one class only, so the classes never sum above the total, and every row carries example run links and a fix hint; classes above 5% of a workflow's minutes become recommendations that cite that evidence.

`unstick` classifies why open PRs are not merging (infra-stale, own-trivial, real failure, conflict, needs-human) and plans paced batches; read-only by default, `--apply` runs only allowlisted actions behind a kill switch. See `docs/unstick.md`.

`loop` closes the circuit between unstick and the merge queue: ready or fixed PRs go to queue admit, queue ejections come back for classification, a comment or label, and guarded re-admission (max re-admits, cool-down, parking, kill switch). Dry run by default; `GET /v1/loop` serves the panel. See `docs/loop.md`.

Every command takes `--json` for machine output. `serve` exposes the same JSON over HTTP (see `docs/openapi.json`, `docs/recommendation-schema.json`, `docs/using-buzzsaw-with-hive.md`). `GET /v1/panel` is served from a background-refreshed cache (`BUZZSAW_PANEL_REFRESH`, default 10m; first request returns `state: warming`). Other knobs: `BUZZSAW_JOB_BUDGET` (default 300 job fetches per refresh) and `BUZZSAW_RATE_FLOOR` (default 100).

`serve` also measures how long checks wait for a runner (`queue_seconds` and `capacity` in `/v1/panel`) and detects a runner capacity shortfall; it can open one hive issue for it, but filing is off by default (dry run) until you set `BUZZSAW_CAPACITY_FILE_ISSUES=true` or `--capacity-file-issues`. See `docs/capacity-detection.md`.

## Forges

| `--forge` | Host | Queue | Unstick |
|---|---|---|---|
| `github` (default) | github.com, GitHub Enterprise | yes | yes |
| `forgejo` | Forgejo, Codeberg | yes | not yet |
| `gitea` | Gitea | yes | not yet |
| `gitlab` | GitLab | yes | not yet |

Self-hosted: `--api-url` or `BUZZSAW_FORGE_URL`. See `docs/forges.md`.

## Tiers

| | 250k (default, v0.1) | 1M | 5M (north star) |
|---|---|---|---|
| Merges/hr avg / 3x peak | 28.5 / 86 | 114 / 342 | 571 / 1,712 |
| Merge queue | batched, B=4 | speculative pipeline, B=6 | about 20 partitioned lanes, B=8 |
| Peak runners / nodes (plan defaults) | 138 / 70 | 422 / 211 | 1,589 / 795 |
| Compute per year | about $11k | about $33k | about $125k |

Use `buzzsaw size --tier 250k|1m|5m`. **The sizing defaults are unverified assumptions**, except the 135 runner minutes per head measured on Hive. Replace them with your own `measure` output.

## Status

Standalone commands: measure, diagnose, size, serve, queue, unstick and loop. `serve` exposes `GET /v1/panel` for the Hive dashboard CI panel. Released: v0.3.0 and v0.4.0 (notes in `docs/release-notes-v0.3.md` and `docs/release-notes-v0.4.md`). The Tekton adapter is still planned. See `docs/`.

## More documentation

- [`docs/sizing-model.md`](docs/sizing-model.md): how the capacity and cost numbers are derived.
- [`docs/ci-triggers.md`](docs/ci-triggers.md): how CI starts on queue temp branches. Read this first: it is a prerequisite for `queue run`.
- [`docs/design-adapter-boundary.md`](docs/design-adapter-boundary.md): the forge adapter boundary.
- [`docs/results.md`](docs/results.md): measured results.
- [`docs/reference-architecture.md`](docs/reference-architecture.md): reference architecture for 250k, 1M and 5M merges per year.
- [`docs/hive-runbook-unstick.md`](docs/hive-runbook-unstick.md): runbook for unsticking PRs on Hive.
- [`docs/forgejo-tuning.md`](docs/forgejo-tuning.md): measured study of PR-creation throughput on a Postgres-backed Forgejo, with a proposed upstream patch.

## License

Apache-2.0. See `LICENSE` and `NOTICE`.
