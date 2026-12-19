# initsaja backend

Go API and background worker for **initsaja**. It collects data from every department of
a company (POS, Operations, HR, Finance, Marketing) and has a Claude agent analyze it
into written reports and findings.

- Design doc: https://claude.ai/artifact/MvGnp92WDxHFVHvLJ5SHZU
- Full API contract: [docs/api.md](docs/api.md)
- Web app (React): https://github.com/richardtanu/initsaja-fe

Contents: [Quick start](#quick-start) · [Prerequisites](#prerequisites) ·
[Setup on Windows](#setup-on-windows) · [Setup on macOS / Linux](#setup-on-macos--linux) ·
[Configuration](#configuration) · [Try it](#try-it-end-to-end) ·
[Running without Docker](#running-without-docker) · [Tests](#tests) ·
[Architecture](#architecture) · [API overview](#api-overview) ·
[Deploying](#deploying) · [Troubleshooting](#troubleshooting) · [Status](#status-of-this-first-slice)

---

## Quick start

```sh
git clone https://github.com/richardtanu/initsaja-be.git
cd initsaja-be
cp .env.example .env          # Windows PowerShell: Copy-Item .env.example .env
# open .env and set ANTHROPIC_API_KEY (and a real JWT_SECRET)
docker compose up --build
```

When the logs show `api listening`, the API is at **http://localhost:8080**.
Check it: open http://localhost:8080/healthz, which should return `{"status":"ok"}`.

Stop with `Ctrl+C`, then `docker compose down`. Add `-v` to also delete the database
and uploaded files.

---

## Prerequisites

| Tool | Needed for | Get it |
| --- | --- | --- |
| Git | cloning the repo | https://git-scm.com/downloads |
| Docker Desktop (with Docker Compose v2) | running the whole stack | https://www.docker.com/products/docker-desktop/ |
| An Anthropic API key | the AI analysis | https://platform.claude.com (Console account, API keys page) |
| Go 1.26+ (optional) | running tests or the app without Docker | https://go.dev/dl/ |

Without an Anthropic key everything else still works: you can sign up, upload and parse
sheets. Analysis runs end with status `failed` and a "no Anthropic credentials" error.

The Claude API is billed per token. Each analysis run makes several calls to Claude
Opus 5.5; the tokens used are stored on each run (`inputTokens`, `outputTokens`).

---

## Setup on Windows

1. **Install Docker Desktop** and, when it asks, keep **"Use WSL 2"** turned on.
   Restart if prompted, then start Docker Desktop and wait until it says it is running.
2. **Install Git for Windows.** During setup, the default line-ending option is fine; the
   repo's `.gitattributes` keeps files with LF endings so the containers read them correctly.
3. **Open PowerShell** and clone:
   ```powershell
   git clone https://github.com/richardtanu/initsaja-be.git
   cd initsaja-be
   ```
   If the pull request is not merged yet, switch to its branch:
   ```powershell
   git checkout claude/project-thread-6ck7ps
   ```
4. **Create your settings file:**
   ```powershell
   Copy-Item .env.example .env
   notepad .env
   ```
   Set `ANTHROPIC_API_KEY=sk-ant-...` and replace `JWT_SECRET` with a long random value.
   One way to make one in PowerShell:
   ```powershell
   -join ((48..57) + (97..102) | Get-Random -Count 64 | ForEach-Object {[char]$_})
   ```
5. **Start everything:**
   ```powershell
   docker compose up --build
   ```
   The first build downloads images and Go modules and takes a few minutes.
6. **Check:** open http://localhost:8080/healthz in a browser.

Ports used on your machine: **8080** (API), **5432** (Postgres), **8333** (file storage).
If something else already uses one, see [Troubleshooting](#troubleshooting).

To run Go tests on Windows, install Go, then run them from PowerShell (see [Tests](#tests)).

---

## Setup on macOS / Linux

```sh
git clone https://github.com/richardtanu/initsaja-be.git
cd initsaja-be
git checkout claude/project-thread-6ck7ps   # only until the PR is merged
cp .env.example .env
sed -i.bak "s/^JWT_SECRET=.*/JWT_SECRET=$(openssl rand -hex 32)/" .env
# edit .env and set ANTHROPIC_API_KEY
docker compose up --build
```

---

## Configuration

All settings are environment variables. In Docker they come from `.env`
(copied from `.env.example`). Never commit `.env`; it is in `.gitignore`.

| Variable | Default | What it does |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://initsaja:initsaja@localhost:5432/initsaja?sslmode=disable` | Postgres connection. In compose: host `postgres`. |
| `HTTP_ADDR` | `:8080` | Address the API listens on. |
| `JWT_SECRET` | *(required)* | Signs login tokens. At least 32 random characters. |
| `JWT_TTL` | `24h` | How long a login token lasts. |
| `CORS_ORIGINS` | `http://localhost:5173,http://localhost:3000` | Web app origins allowed to call the API and upload files. |
| `S3_ENDPOINT` | *(empty = AWS S3)* | Storage endpoint the API and worker use. In compose: `http://s3:8333`. |
| `S3_PUBLIC_ENDPOINT` | same as `S3_ENDPOINT` | Storage host put in signed upload URLs; must be reachable from the browser. In compose: `http://localhost:8333`. |
| `S3_REGION` | `us-east-1` | Storage region (`auto` for Cloudflare R2). |
| `S3_BUCKET` | `initsaja-uploads` | Bucket for uploaded files. |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | | Storage credentials. |
| `S3_USE_PATH_STYLE` | `true` | Path-style URLs (needed for SeaweedFS/MinIO; fine for R2). |
| `S3_SETUP_BUCKET` | `false` | When `true`, `migrate` creates the bucket and sets CORS from `CORS_ORIGINS`. On in compose. |
| `MAX_UPLOAD_BYTES` | `52428800` (50 MB) | Largest file a user can upload. |
| `UPLOAD_URL_TTL` | `15m` | How long a signed upload URL works. |
| `MAX_ROWS_PER_SHEET` | `200000` | Rows read per sheet; the rest are ignored. |
| `AUTO_ANALYZE_ON_UPLOAD` | `true` | Start an analysis run after every parsed upload. |
| `ANTHROPIC_API_KEY` | | Your Claude API key. Read by the worker. |
| `CLAUDE_MODEL` | `claude-opus-5-5` | Model for analysis runs. |
| `CLAUDE_EFFORT` | `high` | `low`, `medium`, `high`, `xhigh` or `max`. Higher = deeper and more tokens. |
| `ANALYSIS_CONCURRENCY` | `4` | Analysis runs that call Claude at the same time. |
| `REPORT_LANGUAGE` | `English` | Report language (e.g. `Indonesian`). Questions asked in another language are answered in that language. |
| `DAILY_REPORT_HOUR_UTC` | `-1` (off) | Hour (UTC) for a daily report per company. `0` = 07:00 WIB. |

---

## Try it end to end

These calls use `curl`, which is built into Windows 10+ as `curl.exe`. In PowerShell,
type `curl.exe` (plain `curl` is an alias for something else), or use the PowerShell
versions shown.

**1. Sign up** (creates a company and its owner, returns a token):

```sh
curl -s -X POST http://localhost:8080/api/v1/auth/signup \
  -H "Content-Type: application/json" \
  -d '{"companyName":"Demo Co","name":"Blitz","email":"me@example.com","password":"secret123"}'
```

PowerShell:

```powershell
$r = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/v1/auth/signup `
  -ContentType "application/json" `
  -Body '{"companyName":"Demo Co","name":"Blitz","email":"me@example.com","password":"secret123"}'
$token = $r.token
$h = @{ Authorization = "Bearer $token" }
```

**2. Ask for an upload URL** for a sheet (here a Finance CSV):

```powershell
"Tanggal,Outlet,Penjualan`n01/11/2026,Bandung,Rp 1.500.000`n02/11/2026,Jakarta,Rp 3.000.000" |
  Set-Content -NoNewline -Encoding utf8 sales.csv
$size = (Get-Item sales.csv).Length
$u = Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/v1/uploads -Headers $h `
  -ContentType "application/json" `
  -Body (@{department="finance"; filename="sales.csv"; contentType="text/csv"; size=$size} | ConvertTo-Json)
```

**3. Upload the file straight to storage** with the signed URL:

```powershell
Invoke-RestMethod -Method Put -Uri $u.url -InFile sales.csv -ContentType "text/csv"
```

**4. Tell the API the upload is done.** This queues parsing and then an analysis:

```powershell
Invoke-RestMethod -Method Post -Uri "http://localhost:8080/api/v1/uploads/$($u.upload.id)/complete" -Headers $h
```

**5. Watch it progress:**

```powershell
Invoke-RestMethod -Uri "http://localhost:8080/api/v1/uploads/$($u.upload.id)" -Headers $h   # status: parsed
Invoke-RestMethod -Uri http://localhost:8080/api/v1/agent/runs -Headers $h                  # queued -> running -> succeeded
```

**6. Read the report and findings:**

```powershell
$run = (Invoke-RestMethod -Uri http://localhost:8080/api/v1/agent/runs -Headers $h)[0]
(Invoke-RestMethod -Uri "http://localhost:8080/api/v1/agent/runs/$($run.id)" -Headers $h).report
Invoke-RestMethod -Uri http://localhost:8080/api/v1/findings -Headers $h
Invoke-RestMethod -Uri http://localhost:8080/api/v1/dashboard -Headers $h
```

**7. Ask a question:**

```powershell
Invoke-RestMethod -Method Post -Uri http://localhost:8080/api/v1/agent/runs -Headers $h `
  -ContentType "application/json" `
  -Body '{"question":"Outlet mana yang penjualannya paling rendah?","department":"finance"}'
```

Worker logs show each step: `docker compose logs -f worker`.

### With the web app

Run the React app from `initsaja-fe` on http://localhost:5173 (allowed by `CORS_ORIGINS`)
and point it at `http://localhost:8080/api/v1`. Browser uploads go to
`http://localhost:8333`, which the bucket's CORS rules allow.

---

## Running without Docker

You need Postgres 14+ and any S3-compatible storage (AWS S3, Cloudflare R2, SeaweedFS,
MinIO). Then:

```sh
# set the variables from .env.example, using localhost hosts, e.g.
export DATABASE_URL=postgres://initsaja:initsaja@localhost:5432/initsaja?sslmode=disable
export JWT_SECRET=$(openssl rand -hex 32)
export S3_ENDPOINT=http://localhost:8333 S3_ACCESS_KEY=initsaja S3_SECRET_KEY=initsaja-secret S3_SETUP_BUCKET=true
export ANTHROPIC_API_KEY=sk-ant-...

go run ./cmd/initsaja migrate   # creates tables, the queue tables and (optionally) the bucket
go run ./cmd/initsaja api       # terminal 1
go run ./cmd/initsaja worker    # terminal 2
```

In PowerShell, set variables with `$env:DATABASE_URL = "..."`.

The Postgres user must be able to create a role on the first migration (a superuser, or a
user with `CREATEROLE`). See [Database roles](#database-roles-and-tenant-isolation).

---

## Tests

```sh
go test ./...
```

runs the unit tests (sheet parsing, the Claude tool loop against a fake API). To also run
the end-to-end test, point it at a Postgres database it may create roles in:

```sh
# macOS / Linux
TEST_DATABASE_URL="postgres://postgres:postgres@localhost:5432/initsaja_test?sslmode=disable" go test ./...
```

```powershell
# Windows PowerShell
$env:TEST_DATABASE_URL = "postgres://postgres:postgres@localhost:5432/initsaja_test?sslmode=disable"
go test ./...
```

A quick way to get that database is the compose Postgres:
`docker compose up -d postgres`, then use
`postgres://initsaja:initsaja@localhost:5432/initsaja?sslmode=disable`.

The end-to-end test signs up, uploads a sheet, runs the worker steps and a fake analyzer
that calls the real agent tools, reads the report and findings through the API, and checks
that department roles and other companies cannot see the data. CI (GitHub Actions) runs
vet, gofmt, all tests with Postgres, and the Docker build on every pull request.

`make test`, `make test-db`, `make lint` and `make up` are shortcuts where `make` exists.

---

## Architecture

```
 Browser / mobile app
   │  1. JSON API (Bearer token)            2. file PUT with signed URL
   ▼                                          ▼
 ┌──────────────┐  enqueue job (same tx)  ┌──────────────────────┐
 │  initsaja    │────────────────────────▶│ S3-compatible storage│
 │  api         │                         │ (S3 / R2 / SeaweedFS)│
 └──────┬───────┘                         └──────────▲───────────┘
        │ reads/writes (RLS per company)             │ download file
        ▼                                            │
 ┌──────────────┐   River job queue    ┌─────────────┴────────┐    tool calls     ┌────────────┐
 │  PostgreSQL  │◀────────────────────▶│  initsaja worker      │◀────────────────▶│ Claude API │
 │  + River     │  datasets, runs,     │  ingest_upload        │  (Opus 5.5,      └────────────┘
 └──────────────┘  findings            │  agent_run            │   Go SDK tool runner)
                                       │  schedule_reports     │
                                       │  pos_sync (stub)      │
                                       └───────────────────────┘
```

1. The browser asks the API for a signed URL and uploads the file straight to storage, so
   file bytes never pass through the API.
2. `POST /uploads/{id}/complete` checks the file and queues an `ingest_upload` job in the
   same database transaction.
3. The worker parses each sheet into a **dataset** (typed columns: number, date, text) and
   queues an `agent_run`.
4. The agent run calls Claude with five tools. Claude decides which to call; our code runs
   each one against that company's data only, then Claude writes a Markdown report and
   saves findings with the evidence behind them.

### Code layout

```
cmd/initsaja/           one binary: migrate | api | worker
internal/config/        environment settings
internal/db/            pgx pool, migrations (SQL files + River), WithTenant (RLS) helper
internal/db/migrations/ the schema
internal/auth/          passwords (bcrypt), JWT, identity and department scope
internal/storage/       S3 client, signed URLs, bucket setup, in-memory store for tests
internal/ingest/        .csv / .xlsx parsing and type inference
internal/store/         data access (tenant-scoped queries)
internal/agent/         agent tools and the Claude tool runner
internal/jobs/          River workers and the job logic
internal/httpapi/       REST handlers under /api/v1, plus the end-to-end test
internal/connectors/    Mille POS and Operations DB stubs
deploy/                 local storage credentials for compose
docs/api.md             API contract
```

### The agent

- Model `claude-opus-5-5`, effort `high`, through the Anthropic Go SDK's tool runner.
- Server-side refusal fallback is on (`fallbacks: "default"`): if a safety check declines
  a request, the API re-serves it on a fallback model in the same call.
- Tools: `list_datasets`, `describe_dataset` (column stats and sample rows),
  `query_dataset` (sum/avg/min/max/count by group and date bucket, with filters),
  `compare_periods` (this period vs last, with % change), `save_finding`.
- Every tool call runs in a transaction bound to one company and the run's departments.
  Column names and values are bound SQL parameters; Claude never writes SQL.
- The `agent` queue's worker count (`ANALYSIS_CONCURRENCY`) caps concurrent Claude calls;
  the SDK retries rate-limit (429) and server errors. A failed run is retried once.

### Database roles and tenant isolation

Every company-owned table has a `tenant_id` and a Postgres row-level security policy.
Migrations create a `NOLOGIN` role `initsaja_app` and grant it to the connecting user.
All company work runs inside `db.WithTenant`, which does `SET LOCAL ROLE initsaja_app` and
sets `app.tenant_id`, so even a query without a tenant filter only sees that company's rows.
The connecting user owns the tables and bypasses RLS; only login (finding a user by email),
migrations, the job queue and the daily-report scheduler use it directly.

### Spreadsheet parsing

- `.csv` (comma or semicolon, UTF-8, Excel's BOM is fine) and `.xlsx` / `.xlsm`
  (every non-empty sheet becomes its own dataset).
- The first non-empty row is the header. Blank or repeated headers get unique names.
- A column is a number or a date when at least 90% of its cells parse as one.
- Numbers: `Rp 1.250.000`, `IDR 2.000`, `1,250,000.50`, `1.250,5`, `(3.000)` for
  negatives, `15%`.
- Dates: `2026-11-01`, `01/11/2026` (read day-first, the Indonesian convention),
  `1 Nov 2026`, and others. Stored as `YYYY-MM-DD`.

---

## API overview

Base URL `/api/v1`. Send `Authorization: Bearer <token>` on everything except signup and
login. JSON uses camelCase. Errors look like `{ "error": "message" }`.
**Full request and response shapes: [docs/api.md](docs/api.md).**

| Method | Path | What it does |
| --- | --- | --- |
| POST | `/auth/signup` | Create a company and its owner; returns `{ token, expiresAt, user }` |
| POST | `/auth/login` | Log in; returns `{ token, expiresAt, user }` |
| GET | `/me` | Current user with company |
| GET | `/dashboard` | AI summary and one card per department |
| GET | `/departments`, `/departments/{id}` | Departments you can see; one department's metrics and 30-day series |
| GET, POST | `/uploads` | List uploads; get a signed upload URL |
| GET | `/uploads/{id}` | One upload and its status |
| POST | `/uploads/{id}/complete` | Confirm the file is uploaded; queues parsing |
| GET | `/datasets`, `/datasets/{id}`, `/datasets/{id}/rows` | Parsed sheets and their rows |
| GET | `/findings` | Findings, filter by `severity`, `department`, `status`, `runId` |
| PATCH | `/findings/{id}` | Mark `acknowledged` or `resolved` |
| GET, POST | `/agent/runs` | List runs; start an on-demand run (optional `question`, `department`, `datasetIds`) |
| GET | `/agent/runs/{id}` | One run with its Markdown report |
| GET | `/connectors` | Mille POS and Operations DB status |
| GET, POST | `/users` | List or add users (owner and admin only) |

Roles: `owner` and `admin` see every department; `department_head` sees their departments
and can upload and run analyses; `viewer` can only read their departments.

Health check (no auth): `GET /healthz`.

---

## Deploying

The same Docker image runs all three commands, so any container platform works (Google
Cloud Run, AWS ECS/Fargate, Fly.io, Render):

1. A managed Postgres 14+ database. Run `initsaja migrate` once per deploy (a release
   step or a one-off job). The user needs `CREATEROLE` for the first run.
2. A bucket on AWS S3 or Cloudflare R2. Leave `S3_ENDPOINT` empty for AWS; for R2 set it to
   `https://<account-id>.r2.cloudflarestorage.com` and `S3_REGION=auto`. Set the bucket's
   CORS to allow `PUT` from your web app's domain (or run `migrate` once with
   `S3_SETUP_BUCKET=true`).
3. One or more `api` containers behind HTTPS, and one or more `worker` containers.
4. Secrets: `JWT_SECRET`, `ANTHROPIC_API_KEY`, `S3_SECRET_KEY`, the database password.

---

## Troubleshooting

| Problem | Fix |
| --- | --- |
| `port is already allocated` for 5432, 8080 or 8333 | Another program uses that port (often a local Postgres on 5432). Stop it, or change the left number in `ports:` in `docker-compose.yml`, e.g. `"5433:5432"`. |
| API exits with `JWT_SECRET must be set` | Set `JWT_SECRET` in `.env` to 32+ characters. |
| Agent runs end `failed` with "no Anthropic credentials" | Set `ANTHROPIC_API_KEY` in `.env`, then `docker compose up -d --force-recreate worker`. |
| `complete` returns 409 "file has not reached storage yet" | The `PUT` to the signed URL did not succeed. Check it returned 200 and used the same `Content-Type` you sent to `POST /uploads`. |
| Browser upload blocked by CORS | Add the web app's origin to `CORS_ORIGINS` and rerun `docker compose up -d --force-recreate migrate` (it reapplies the bucket CORS). |
| Upload ends `failed` | Read its `error`. Usually an empty sheet or a CSV not saved as UTF-8 ("CSV UTF-8" in Excel). |
| Docker on Windows: "WSL 2 installation is incomplete" | Run `wsl --install` in an admin PowerShell, restart, then start Docker Desktop. |
| Start from a clean slate | `docker compose down -v` deletes the database and stored files. |

---

## Status of this first slice

Working: accounts and roles, per-company isolation, signed uploads, sheet parsing, the job
queue, Claude analysis runs with reports and findings, on-demand questions, dashboard.

Not built yet (stubs with notes in the code):

- **Mille POS API** (`internal/connectors/millepos`): waiting for Mille's API list. Upload
  POS exports as sheets until then.
- **Operations database sync** (`internal/connectors/opsdb`): database type not known yet.
- **Marketing screenshots**: stored and marked `needs_review`; reading the numbers with
  Claude vision is next.
- **Column mapping** ("this column is revenue") and real business metrics on the
  dashboard; today the cards show datasets, rows and open alerts.
- Password reset, email invites, billing and usage limits, audit logs.
