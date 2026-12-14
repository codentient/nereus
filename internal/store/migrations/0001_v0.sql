-- v0 schema: one database holds app state, schedules, jobs, runs, and audit.
-- Money is INTEGER cents: exact arithmetic, no floats in the ledger.
-- Timestamps are TEXT in SQLite's datetime('now') format (UTC).

CREATE TABLE companies (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	goal TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE agents (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	name TEXT NOT NULL,
	role_title TEXT NOT NULL,
	-- NULL manager means top of the org tree; the first agent of a company.
	manager_id INTEGER REFERENCES agents(id),
	capabilities TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL,
	model TEXT NOT NULL,
	instructions TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'active',
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at TEXT NOT NULL DEFAULT (datetime('now')),
	UNIQUE (company_id, name)
);

CREATE TABLE tasks (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	-- NULL parent means the task hangs directly under the company goal.
	parent_id INTEGER REFERENCES tasks(id),
	title TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'todo',
	assignee_agent_id INTEGER REFERENCES agents(id),
	assignee_is_operator INTEGER NOT NULL DEFAULT 0,
	needs_attention INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE task_comments (
	id INTEGER PRIMARY KEY,
	task_id INTEGER NOT NULL REFERENCES tasks(id),
	author_kind TEXT NOT NULL,
	author_agent_id INTEGER REFERENCES agents(id),
	body TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE ledger_entries (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	kind TEXT NOT NULL,
	amount_cents INTEGER NOT NULL,
	description TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE runs (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	agent_id INTEGER NOT NULL REFERENCES agents(id),
	task_id INTEGER REFERENCES tasks(id),
	trigger_kind TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'running',
	outcome TEXT NOT NULL DEFAULT '',
	cost_cents INTEGER NOT NULL DEFAULT 0,
	session_id TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL DEFAULT (datetime('now')),
	ended_at TEXT
);

CREATE TABLE run_steps (
	id INTEGER PRIMARY KEY,
	run_id INTEGER NOT NULL REFERENCES runs(id),
	-- seq keys the checkpoint: a retry skips recorded steps, so (run_id, seq)
	-- must be unique to make step recording idempotent.
	seq INTEGER NOT NULL,
	kind TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	recorded_at TEXT NOT NULL DEFAULT (datetime('now')),
	UNIQUE (run_id, seq)
);

CREATE TABLE approvals (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	run_id INTEGER NOT NULL REFERENCES runs(id),
	question TEXT NOT NULL,
	proposed_action TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	comment TEXT NOT NULL DEFAULT '',
	decided_at TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE audit_events (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	actor_kind TEXT NOT NULL,
	actor_agent_id INTEGER REFERENCES agents(id),
	event_type TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE schedules (
	id INTEGER PRIMARY KEY,
	company_id INTEGER NOT NULL REFERENCES companies(id),
	agent_id INTEGER NOT NULL UNIQUE REFERENCES agents(id),
	interval_seconds INTEGER NOT NULL,
	next_wake_at TEXT,
	enabled INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE jobs (
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '',
	available_at TEXT NOT NULL DEFAULT (datetime('now')),
	lease_owner TEXT NOT NULL DEFAULT '',
	lease_expires_at TEXT,
	attempts INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'queued',
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX idx_agents_company ON agents (company_id);
CREATE INDEX idx_agents_manager ON agents (manager_id);
CREATE INDEX idx_tasks_company ON tasks (company_id);
CREATE INDEX idx_tasks_parent ON tasks (parent_id);
CREATE INDEX idx_tasks_assignee ON tasks (assignee_agent_id);
CREATE INDEX idx_comments_task ON task_comments (task_id);
CREATE INDEX idx_ledger_company ON ledger_entries (company_id);
CREATE INDEX idx_runs_agent ON runs (agent_id);
CREATE INDEX idx_runs_task ON runs (task_id);
CREATE INDEX idx_approvals_run ON approvals (run_id);
CREATE INDEX idx_approvals_status ON approvals (status);
CREATE INDEX idx_audit_company ON audit_events (company_id);
CREATE INDEX idx_jobs_claim ON jobs (status, available_at);