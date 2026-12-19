-- initsaja schema v1.
--
-- Tenant isolation: every tenant-owned table has row-level security keyed on
-- the session setting app.tenant_id. Application code runs tenant work inside
-- a transaction that does `SET LOCAL ROLE initsaja_app` and sets app.tenant_id
-- (see db.WithTenant). The connecting user owns the tables and therefore
-- bypasses RLS; only auth lookups, migrations and the job queue use it directly.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'initsaja_app') THEN
    CREATE ROLE initsaja_app NOLOGIN;
  END IF;
END
$$;

-- The connecting user must be able to SET ROLE initsaja_app.
GRANT initsaja_app TO CURRENT_USER;

CREATE FUNCTION app_tenant_id() RETURNS uuid
  LANGUAGE sql STABLE
  AS $$ SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid $$;

CREATE TABLE tenants (
  id          uuid PRIMARY KEY,
  name        text NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE users (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  email          text NOT NULL,
  name           text NOT NULL,
  password_hash  text NOT NULL,
  role           text NOT NULL CHECK (role IN ('owner', 'admin', 'department_head', 'viewer')),
  -- Departments a department_head or viewer may see. Owner and admin see all.
  departments    text[] NOT NULL DEFAULT '{}',
  created_at     timestamptz NOT NULL DEFAULT now()
);
-- One account per email across the product, so login needs no tenant picker.
CREATE UNIQUE INDEX users_email_key ON users (lower(email));
CREATE INDEX users_tenant_idx ON users (tenant_id);

CREATE TABLE uploads (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id     uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  user_id       uuid NOT NULL REFERENCES users(id),
  department    text NOT NULL,
  filename      text NOT NULL,
  content_type  text NOT NULL,
  size_bytes    bigint NOT NULL,
  object_key    text NOT NULL,
  status        text NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'uploaded', 'processing', 'parsed', 'needs_review', 'failed')),
  error         text,
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX uploads_tenant_created_idx ON uploads (tenant_id, created_at DESC);

CREATE TABLE datasets (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  upload_id   uuid REFERENCES uploads(id) ON DELETE SET NULL,
  department  text NOT NULL,
  name        text NOT NULL,
  -- [{"name": "...", "type": "number|date|text"}]
  columns     jsonb NOT NULL,
  row_count   integer NOT NULL DEFAULT 0,
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX datasets_tenant_dept_idx ON datasets (tenant_id, department, created_at DESC);

CREATE TABLE dataset_rows (
  tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  dataset_id  uuid NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
  row_num     integer NOT NULL,
  data        jsonb NOT NULL,
  PRIMARY KEY (dataset_id, row_num)
);

CREATE TABLE agent_runs (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  requested_by   uuid REFERENCES users(id),
  trigger        text NOT NULL CHECK (trigger IN ('scheduled', 'new_data', 'on_demand')),
  title          text NOT NULL,
  question       text,
  department     text,
  dataset_ids    uuid[] NOT NULL DEFAULT '{}',
  -- Departments the agent may read, copied from the requester at request
  -- time. Empty means all departments.
  allowed_departments text[] NOT NULL DEFAULT '{}',
  status         text NOT NULL DEFAULT 'queued'
                 CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
  report         text,          -- Markdown
  model          text,
  input_tokens   bigint NOT NULL DEFAULT 0,
  output_tokens  bigint NOT NULL DEFAULT 0,
  error          text,
  created_at     timestamptz NOT NULL DEFAULT now(),
  started_at     timestamptz,
  finished_at    timestamptz
);
CREATE INDEX agent_runs_tenant_created_idx ON agent_runs (tenant_id, created_at DESC);

CREATE TABLE findings (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  run_id            uuid NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  departments       text[] NOT NULL,
  severity          text NOT NULL CHECK (severity IN ('info', 'warning', 'critical')),
  title             text NOT NULL,
  summary           text NOT NULL,
  -- {"query": "...", "numbers": [{"label": "...", "value": "..."}]}
  evidence          jsonb NOT NULL DEFAULT '{}',
  suggested_action  text,
  status            text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'acknowledged', 'resolved')),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX findings_tenant_created_idx ON findings (tenant_id, created_at DESC);
CREATE INDEX findings_run_idx ON findings (run_id);

-- Connections to live sources (Mille POS API, Operations database). Stubs for now.
CREATE TABLE connectors (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  kind        text NOT NULL CHECK (kind IN ('mille_pos', 'operations_db')),
  status      text NOT NULL DEFAULT 'not_configured',
  config      jsonb NOT NULL DEFAULT '{}',
  last_sync_at timestamptz,
  created_at  timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, kind)
);

-- Row-level security.
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenants
  USING (id = app_tenant_id()) WITH CHECK (id = app_tenant_id());

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['users', 'uploads', 'datasets', 'dataset_rows', 'agent_runs', 'findings', 'connectors']
  LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY tenant_isolation ON %I USING (tenant_id = app_tenant_id()) WITH CHECK (tenant_id = app_tenant_id())', t);
  END LOOP;
END
$$;

GRANT SELECT, INSERT, UPDATE, DELETE ON tenants, users, uploads, datasets, dataset_rows, agent_runs, findings, connectors TO initsaja_app;
