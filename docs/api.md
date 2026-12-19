# initsaja API v1

This is the contract the web app (`initsaja-fe`) and later the mobile app code against.
It adopts the frontend's draft contract (`initsaja-fe/docs/API_CONTRACT.md`) and adds
signup, datasets, connectors and users.

- Base URL: `/api/v1`. Health check: `GET /healthz` (outside the base).
- Auth: `Authorization: Bearer <token>` on every call except signup and login. Tokens are
  HS256 JWTs, valid 24 hours by default (`JWT_TTL`).
- JSON field names are camelCase. Times are RFC 3339 in UTC. Ids are UUIDs.
- Errors: non-2xx status with `{ "error": "message" }`. 401 = missing or bad token,
  403 = role not allowed, 404 = not found or not visible to you, 409 = conflict.
- Every response is scoped to the caller's company (tenant). Postgres row-level security
  enforces this as well as the handlers.

## Roles

| Role | Sees | Can |
| --- | --- | --- |
| `owner` | all departments | everything, created at signup |
| `admin` | all departments | everything, including adding users |
| `department_head` | their `departments` | upload, start agent runs, update findings |
| `viewer` | their `departments` | read only |

A user's departments are carried in the token, so changes apply at their next login.

## Endpoints

| Method | Path | Body | Returns |
| --- | --- | --- | --- |
| POST | `/auth/signup` | `{ companyName, name, email, password }` | 201 `{ token, expiresAt, user }` |
| POST | `/auth/login` | `{ email, password }` | `{ token, expiresAt, user }` |
| GET | `/me` | | `User` |
| GET | `/dashboard` | | `DashboardSummary` |
| GET | `/departments` | | `Department[]` the caller can see |
| GET | `/departments/{pos\|operations\|hr\|finance\|marketing}` | | `DepartmentDetail` |
| GET | `/uploads?department=&limit=` | | `Upload[]`, newest first |
| POST | `/uploads` | `{ department, filename, contentType, size }` | 201 `{ upload, url, method: "PUT", headers, expiresAt }` |
| PUT | *signed URL* | file bytes, with the returned `headers` | object storage, not the API |
| POST | `/uploads/{id}/complete` | | `Upload` with status `uploaded`; 409 if the file is not in storage yet or its size differs |
| GET | `/uploads/{id}` | | `Upload` |
| GET | `/datasets?department=&limit=` | | `Dataset[]` |
| GET | `/datasets/{id}` | | `Dataset` |
| GET | `/datasets/{id}/rows?limit=&offset=` | | `{ rows: object[], limit, offset }` (limit up to 1000) |
| GET | `/findings?severity=&department=&status=&runId=&limit=` | | `Finding[]` |
| PATCH | `/findings/{id}` | `{ status: "open" \| "acknowledged" \| "resolved" }` | `Finding` |
| GET | `/agent/runs?limit=` | | `AgentRun[]` without `report` |
| POST | `/agent/runs` | `{ trigger?: "on_demand", question?, department?, datasetIds? }` | 202 `AgentRun` (status `queued`) |
| GET | `/agent/runs/{id}` | | `AgentRun` with `report` (Markdown) |
| GET | `/connectors` | | `Connector[]` (Mille POS, Operations DB) |
| GET | `/users` | | `User[]` (owner, admin) |
| POST | `/users` | `{ name, email, password, role, departments }` | 201 `User` (owner, admin) |

## Upload flow

1. `POST /uploads`. The API records a `pending` upload and returns a signed `PUT` URL
   (valid 15 minutes, `UPLOAD_URL_TTL`). Max size is 50 MB (`MAX_UPLOAD_BYTES`).
   Accepted: `.csv`, `.xlsx`, `.xlsm` for every department; `.png`, `.jpg`, `.jpeg`,
   `.webp` screenshots for Marketing only.
2. The browser `PUT`s the file to `url` with `headers` (at least `Content-Type`, which must
   match what was signed). The bucket allows CORS from `CORS_ORIGINS`.
3. `POST /uploads/{id}/complete`. The API checks the object exists with the declared size,
   marks the upload `uploaded` and queues a parse job. Calling it again is harmless.
4. The worker moves the upload to `processing`, then:
   - `parsed`: each sheet became a `Dataset` (see `datasetIds`), and, when
     `AUTO_ANALYZE_ON_UPLOAD` is on, a `new_data` agent run is queued.
   - `needs_review`: a screenshot was stored; automatic extraction is not built yet.
   - `failed`: `error` says why (empty sheet, unreadable file).
5. Poll `GET /uploads` or `GET /uploads/{id}` while an upload is `pending`, `uploaded` or
   `processing`.

## Types

```ts
type Department = 'pos' | 'operations' | 'hr' | 'finance' | 'marketing'
type Role = 'owner' | 'admin' | 'department_head' | 'viewer'

interface Tenant { id: string; name: string; createdAt: string }

interface User {
  id: string; name: string; email: string; role: Role
  departments: Department[]       // ignored for owner and admin
  createdAt: string
  tenant?: Tenant                 // on /me, login and signup
}

interface Upload {
  id: string; userId: string; department: Department
  filename: string; contentType: string; size: number
  status: 'pending' | 'uploaded' | 'processing' | 'parsed' | 'needs_review' | 'failed'
  error?: string                  // also used for the needs_review note
  datasetIds: string[]
  createdAt: string; updatedAt: string
}

interface Dataset {
  id: string; uploadId: string | null; department: Department
  name: string                    // file name, or "file / sheet" for multi-sheet .xlsx
  columns: { name: string; type: 'number' | 'date' | 'text' }[]
  rowCount: number; createdAt: string
}
// Dataset rows are objects keyed by column name. Numbers are numbers,
// dates are "YYYY-MM-DD" strings, empty cells are null.

interface Metric {
  key: string; label: string; value: number
  unit?: 'IDR' | '%' | 'count' | 'hours'
  changePct?: number
}

interface DashboardSummary {
  generatedAt: string
  aiSummary: string               // summary paragraph(s) of the latest succeeded run
  latestRunId?: string
  departments: {
    department: Department
    status: 'ok' | 'attention' | 'no_data'
    headline: string
    metrics: Metric[]
    lastDataAt?: string
  }[]
  openAlerts: number              // open findings with severity warning or critical
}

interface DepartmentDetail {
  department: Department
  metrics: Metric[]
  series: { key: string; label: string; unit?: string; points: { date: string; value: number }[] }  // 30 days
}

interface Finding {
  id: string; runId: string
  departments: Department[]
  severity: 'info' | 'warning' | 'critical'
  title: string
  summary: string
  evidence: { query: string; numbers: { label: string; value: string }[] }
  suggestedAction?: string
  status: 'open' | 'acknowledged' | 'resolved'
  createdAt: string; updatedAt: string
}

interface AgentRun {
  id: string; requestedBy: string | null
  trigger: 'scheduled' | 'new_data' | 'on_demand'
  status: 'queued' | 'running' | 'succeeded' | 'failed'
  title: string
  question?: string; department?: Department
  datasetIds: string[]
  report?: string                 // Markdown, on GET /agent/runs/{id}
  model?: string; inputTokens: number; outputTokens: number
  error?: string
  createdAt: string; startedAt: string | null; finishedAt: string | null
  findingIds: string[]
}

interface Connector {
  kind: 'mille_pos' | 'operations_db'
  department: Department
  status: string                  // waiting_for_api_docs | not_configured | ...
  note: string; lastSyncAt: string | null
}
```

## Guesses to revisit

- Dashboard and department metrics are generic (datasets, rows, open alerts, rows uploaded
  per day) because sheet columns are not yet mapped to business metrics like revenue or
  headcount. The shapes will stay; the metric keys will change.
- Visibility for restricted roles: a finding is visible when all of its departments are the
  user's; a run is visible when the user started it or it only read the user's departments.
- Token in `localStorage` vs an httpOnly cookie is still open; the API takes bearer tokens.
