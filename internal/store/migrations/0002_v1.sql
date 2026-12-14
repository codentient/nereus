-- v1: ADK session persistence and per-run usage recording.
--
-- Sessions and events let a retried run resume with the agent's
-- conversation context. State is scoped by key prefix, matching ADK's
-- session.State contract: "app:" keys are shared across the app, "user:"
-- keys across one user's sessions, "temp:" keys are never persisted, and
-- every other key is session-scoped.
--
-- Usage is recorded exactly as the provider reports it: token counts,
-- never guessed prices. cost_cents stays 0 until a pricing source exists,
-- and budget caps are denominated in the cost runs record. usage_missing
-- flags the runs whose provider reported no usage metadata; those record
-- zero, per the design's never-guess rule.

CREATE TABLE adk_sessions (
	app_name TEXT NOT NULL,
	user_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at TEXT NOT NULL DEFAULT (datetime('now')),
	PRIMARY KEY (app_name, user_id, session_id)
);

CREATE TABLE adk_events (
	id INTEGER PRIMARY KEY,
	app_name TEXT NOT NULL,
	user_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	-- seq keys the event order within one session, assigned at append time.
	seq INTEGER NOT NULL,
	-- event is the JSON-encoded session.Event, round-tripped whole.
	event TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	UNIQUE (app_name, user_id, session_id, seq)
);

CREATE INDEX idx_adk_events_session ON adk_events (app_name, user_id, session_id, seq);

CREATE TABLE adk_state (
	app_name TEXT NOT NULL,
	-- scope is 'app', 'user', or 'session'; user_id and session_id are
	-- empty for the scopes they do not apply to.
	scope TEXT NOT NULL,
	user_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	key TEXT NOT NULL,
	-- value is the JSON-encoded state value.
	value TEXT NOT NULL,
	PRIMARY KEY (app_name, scope, user_id, session_id, key)
);

ALTER TABLE runs ADD COLUMN usage_prompt_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN usage_completion_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN usage_total_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN usage_missing INTEGER NOT NULL DEFAULT 0;