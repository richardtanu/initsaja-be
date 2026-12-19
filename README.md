# initsaja backend

Go API and worker for initsaja: it collects data from every department of a company
(POS, Operations, HR, Finance, Marketing) and has a Claude agent analyze it into
reports and findings. Design doc: https://claude.ai/artifact/MvGnp92WDxHFVHvLJ5SHZU.
API contract: [docs/api.md](docs/api.md).

## What works in this first slice

- Multi-tenant signup and login (JWT), roles (`owner`, `admin`, `department_head`,
  `viewer`) and per-department access.
- Tenant isolation in Postgres with row-level security, on top of the handlers' checks.
- Browser uploads straight to S3-compatible storage with signed `PUT` URLs.
- A Postgres job queue ([River](https://riverqueue.com)) and a worker.
- End-to-end spreadsheet path: `.csv` / `.xlsx` upload -> parsed into typed datasets
  (Indonesian number and date formats included) -> a Claude agent run that queries the
  data through tools and saves a Markdown report plus findings with evidence.
- On-demand questions (`POST /api/v1/agent/runs`) and an optional daily report.

Stubbed, with notes in the code:

- Mille POS API (`internal/connectors/millepos`): waiting for Mille's API list. Upload POS
  exports as sheets until then.
- Operations database sync (`internal/connectors/opsdb`): database type unknown.
- Marketing screenshots: stored and marked `needs_review`; Claude vision extraction is next.
- Column mapping ("this column is revenue") and business metrics on the dashboard.

## Layout

```
cmd/initsaja           one binary: migrate | api | worker
internal/config        environment settings
internal/db            pgx pool, migrations (SQL + River), WithTenant (RLS) helper
internal/auth          passwords, JWT, identity and scope
internal/storage       S3 / R2 / SeaweedFS client, signed URLs, in-memory store for tests
internal/ingest        spreadsheet parsing and type inference
internal/store         data access (tenant-scoped queries)
internal/agent         agent tools and the Claude tool runner
internal/jobs          River workers: ingest_upload, agent_run, schedule_reports, pos_sync
internal/httpapi       REST handlers under /api/v1
internal/connectors    Mille POS and Operations DB stubs
```

## Run locally

```sh
cp .env.example .env        # set ANTHROPIC_API_KEY
docker compose up --build
```

That starts Postgres, SeaweedFS (S3-compatible storage; MinIO no longer ships community
Docker images), runs migrations, creates the bucket with CORS for the web app, and starts
the API on http://localhost:8080 and the worker. Without an Anthropic key, uploads still
parse; agent runs end as `failed`.

Quick check:

```sh
curl -s -X POST localhost:8080/api/v1/auth/signup -H 'Content-Type: application/json' \
  -d '{"companyName":"Demo","name":"Me","email":"me@example.com","password":"secret123"}'
```

Without Docker: run Postgres and any S3-compatible store, export the variables from
`.env.example` (with `localhost` hosts), then `go run ./cmd/initsaja migrate`,
`go run ./cmd/initsaja api` and `go run ./cmd/initsaja worker`.

## Tests

```sh
go test ./...                                                        # unit tests
TEST_DATABASE_URL=postgres://user@localhost:5432/test go test ./...  # plus end-to-end
```

The end-to-end test signs up, uploads a sheet, runs the worker and a fake analyzer that
calls the real agent tools, reads the report and findings through the API, and checks
that department roles and other tenants cannot see the data. The Claude analyzer has its
own test against a fake Messages API.

## How the agent runs

`internal/agent` uses the Anthropic Go SDK's tool runner with Claude Opus 5.5
(`CLAUDE_MODEL`), effort `high` (`CLAUDE_EFFORT`), and the server-side refusal fallback
enabled (`fallbacks: "default"`). Its tools are `list_datasets`, `describe_dataset`,
`query_dataset`, `compare_periods` and `save_finding`. Each tool call runs in a tenant
transaction with the run's department scope fixed by our code; queries bind every column
name and value as parameters. The `agent` queue's worker count (`ANALYSIS_CONCURRENCY`)
caps concurrent Claude calls, and the SDK retries rate limits. Token usage is stored on
each run for billing.

## Database roles

Migrations create a `NOLOGIN` role `initsaja_app` and grant it to the connecting user.
Tenant work runs as `SET LOCAL ROLE initsaja_app` with `app.tenant_id` set, so RLS
applies. The connecting user owns the tables and bypasses RLS; only login, migrations,
the queue and the daily-report scheduler use it directly. On managed Postgres the
connecting user needs permission to create roles (`CREATEROLE`) for the first migration.
