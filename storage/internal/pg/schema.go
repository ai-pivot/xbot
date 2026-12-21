package pg

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// initSchema creates all tables in a fresh PG database.
// PG starts at schema version 73 (same as SQLite current) — no
// historical migration chain is ported (v1-v72 are SQLite-specific).
// All DDL is idempotent (CREATE TABLE IF NOT EXISTS).
func initSchema(ctx context.Context, pool *pgxpool.Pool) error {
	queries := []string{
		// ── Tenants (registry) ──
		`CREATE TABLE IF NOT EXISTS tenants (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			runner_id TEXT NOT NULL DEFAULT '',
			subscription_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			model_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_active_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			cwd TEXT NOT NULL DEFAULT '',
			db_path TEXT NOT NULL DEFAULT '',
			migrated BOOLEAN NOT NULL DEFAULT false,
			preview TEXT NOT NULL DEFAULT '',
			parent_tenant_id BIGINT NOT NULL DEFAULT 0,
			fork_upto_history_id BIGINT NOT NULL DEFAULT 0,
			fork_turn_id BIGINT NOT NULL DEFAULT 0,
			fork_kind TEXT NOT NULL DEFAULT '',
			visibility TEXT NOT NULL DEFAULT 'normal',
			lineage_root_id BIGINT NOT NULL DEFAULT 0,
			lineage_depth INTEGER NOT NULL DEFAULT 0,
			UNIQUE(channel, chat_id)
		)`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS parent_tenant_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS fork_upto_history_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS fork_turn_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS fork_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS visibility TEXT NOT NULL DEFAULT 'normal'`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS lineage_root_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE tenants ADD COLUMN IF NOT EXISTS lineage_depth INTEGER NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_tenants_parent_tenant_id ON tenants(parent_tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_tenants_lineage_root_id ON tenants(lineage_root_id)`,
		`CREATE INDEX IF NOT EXISTS idx_tenants_channel_chat ON tenants(channel, chat_id)`,

		// ── Session messages ──
		`CREATE TABLE IF NOT EXISTS session_messages (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			tool_call_id TEXT,
			tool_name TEXT,
			tool_arguments TEXT,
			tool_calls TEXT,
			detail TEXT,
			reasoning_content TEXT NOT NULL DEFAULT '',
			reasoning_items TEXT NOT NULL DEFAULT '',
			display_only BOOLEAN NOT NULL DEFAULT false,
			internal_only BOOLEAN NOT NULL DEFAULT false,
			context_tokens INTEGER NOT NULL DEFAULT 0,
			turn_id INTEGER NOT NULL DEFAULT 0,
			iteration INTEGER NOT NULL DEFAULT 0,
			record_type TEXT NOT NULL DEFAULT 'message',
			target_history_id INTEGER,
			record_data TEXT,
			-- v74/v75/v77: group envelope + structured-message columns (parity
			-- with SQLite session_messages; existing PG DBs get these via ALTERs
			-- below).
			group_id TEXT NOT NULL DEFAULT '',
			sender_type TEXT NOT NULL DEFAULT '',
			sender_id TEXT NOT NULL DEFAULT '',
			sender_name TEXT NOT NULL DEFAULT '',
			chat_id TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '',
			correlation_id TEXT NOT NULL DEFAULT '',
			reply_to TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT NOT NULL DEFAULT '',
			structured_json TEXT NOT NULL DEFAULT '',
			direction TEXT NOT NULL DEFAULT '',
			answered BOOLEAN NOT NULL DEFAULT false,
			cancelled BOOLEAN NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sm_tenant_created ON session_messages(tenant_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_sm_tenant_id ON session_messages(tenant_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_sm_tenant_record ON session_messages(tenant_id, record_type, target_history_id) WHERE record_type != 'message'`,
		`CREATE INDEX IF NOT EXISTS idx_sm_tenant_role_id ON session_messages(tenant_id, role, id) WHERE role IN ('user','assistant')`,
		`CREATE INDEX IF NOT EXISTS ix_sm_group_cursor ON session_messages(group_id, id DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_sm_chat_idempotency ON session_messages(chat_id, idempotency_key) WHERE idempotency_key <> ''`,

		// Additive migrations for existing PG databases (CREATE IF NOT EXISTS
		// above only helps a fresh database).
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS group_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS sender_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS sender_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS sender_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS chat_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS correlation_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS reply_to TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS idempotency_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS structured_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS direction TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS answered BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE session_messages ADD COLUMN IF NOT EXISTS cancelled BOOLEAN NOT NULL DEFAULT false`,

		// ── Groups (metadata only; messages live in each member's session) ──
		`CREATE TABLE IF NOT EXISTS groups (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			owner TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS group_members (
			group_id TEXT NOT NULL,
			member_addr TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'alive',
			joined_at TEXT NOT NULL,
			PRIMARY KEY (group_id, member_addr)
		)`,
		`CREATE INDEX IF NOT EXISTS ix_group_members_addr ON group_members(member_addr, status)`,

		// ── Cross-session activity feed index ──
		`CREATE TABLE IF NOT EXISTS activity_index (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id BIGINT NOT NULL,
			chat_id TEXT NOT NULL,
			channel TEXT NOT NULL,
			message_id BIGINT NOT NULL,
			kind TEXT NOT NULL,
			sender_id TEXT NOT NULL DEFAULT '',
			sender_name TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(tenant_id, chat_id, message_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_activity_created ON activity_index(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_activity_chat ON activity_index(chat_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_activity_kind ON activity_index(kind, created_at DESC)`,

		// ── Tenant state ──
		`CREATE TABLE IF NOT EXISTS tenant_state (
			tenant_id BIGINT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
			last_consolidated INTEGER NOT NULL DEFAULT 0,
			last_prompt_tokens BIGINT NOT NULL DEFAULT 0,
			last_completion_tokens BIGINT NOT NULL DEFAULT 0
		)`,

		// ── Long-term memory ──
		`CREATE TABLE IF NOT EXISTS long_term_memory (
			tenant_id BIGINT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
			content TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── Event history ──
		`CREATE TABLE IF NOT EXISTS event_history (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			entry TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_eh_tenant_created ON event_history(tenant_id, created_at)`,

		// ── User profiles ──
		`CREATE TABLE IF NOT EXISTS user_profiles (
			sender_id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			profile TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── Core memory blocks ──
		`CREATE TABLE IF NOT EXISTS core_memory_blocks (
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			block_name TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL DEFAULT '',
			char_limit INTEGER NOT NULL DEFAULT 2000,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (tenant_id, block_name, user_id)
		)`,
		`CREATE TABLE IF NOT EXISTS core_memory_migrations (
			name TEXT PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── Archival memory (kept for compatibility; vectordb uses chromem-go files) ──
		`CREATE TABLE IF NOT EXISTS archival_memory (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			content TEXT NOT NULL DEFAULT '',
			embedding BYTEA,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_archival_tenant ON archival_memory(tenant_id)`,

		// ── Schema version ──
		`CREATE TABLE IF NOT EXISTS schema_version (
			version INTEGER PRIMARY KEY
		)`,
		`INSERT INTO schema_version (version) VALUES (73) ON CONFLICT DO NOTHING`,

		// ── Token usage ──
		`CREATE TABLE IF NOT EXISTS user_token_usage (
			sender_id TEXT PRIMARY KEY,
			input_tokens BIGINT NOT NULL DEFAULT 0,
			output_tokens BIGINT NOT NULL DEFAULT 0,
			total_tokens BIGINT NOT NULL DEFAULT 0,
			cached_tokens BIGINT NOT NULL DEFAULT 0,
			conversation_count INTEGER NOT NULL DEFAULT 0,
			llm_call_count INTEGER NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE TABLE IF NOT EXISTS daily_token_usage (
			date TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			input_tokens BIGINT NOT NULL DEFAULT 0,
			output_tokens BIGINT NOT NULL DEFAULT 0,
			cached_tokens BIGINT NOT NULL DEFAULT 0,
			conversation_count INTEGER NOT NULL DEFAULT 0,
			llm_call_count INTEGER NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (date, sender_id, model)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_daily_token_sender ON daily_token_usage(sender_id)`,
		`CREATE INDEX IF NOT EXISTS idx_daily_token_date ON daily_token_usage(date)`,

		// ── LLM subscriptions ──
		`CREATE TABLE IF NOT EXISTS user_llm_subscriptions (
			id TEXT PRIMARY KEY,
			sender_id TEXT NOT NULL,
			name TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT 'openai',
			base_url TEXT NOT NULL DEFAULT '',
			api_key TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			max_context INTEGER NOT NULL DEFAULT 0,
			max_output_tokens INTEGER NOT NULL DEFAULT 0,
			thinking_mode TEXT NOT NULL DEFAULT '',
			cached_models TEXT NOT NULL DEFAULT '',
			api_type TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT true,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_llm_subs_sender ON user_llm_subscriptions(sender_id)`,

		// ── Subscription models ──
		`CREATE TABLE IF NOT EXISTS subscription_models (
			id TEXT PRIMARY KEY,
			subscription_id TEXT NOT NULL REFERENCES user_llm_subscriptions(id) ON DELETE CASCADE,
			model TEXT NOT NULL,
			max_context INTEGER NOT NULL DEFAULT 0,
			max_output_tokens INTEGER NOT NULL DEFAULT 0,
			thinking_mode TEXT NOT NULL DEFAULT '',
			api_type TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT true,
			vision BOOLEAN NOT NULL DEFAULT false,
			vision_detail TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sub_models_sub ON subscription_models(subscription_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sub_models_uniq ON subscription_models(subscription_id, model)`,

		// ── User default model ──
		`CREATE TABLE IF NOT EXISTS user_default_model (
			sender_id TEXT PRIMARY KEY,
			subscription_id TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── Runners ──
		`CREATE TABLE IF NOT EXISTS runners (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			token TEXT NOT NULL,
			mode TEXT NOT NULL DEFAULT 'native',
			docker_image TEXT NOT NULL DEFAULT '',
			workspace TEXT NOT NULL DEFAULT '',
			llm_provider TEXT NOT NULL DEFAULT '',
			llm_api_key TEXT NOT NULL DEFAULT '',
			llm_model TEXT NOT NULL DEFAULT '',
			llm_base_url TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_runners_token ON runners(token)`,

		// ── Web users ──
		`CREATE TABLE IF NOT EXISTS web_users (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			username TEXT NOT NULL UNIQUE,
			password TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── Push targets (unified push layer) ──
		`CREATE TABLE IF NOT EXISTS push_targets (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			user_id BIGINT NOT NULL,
			sender_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			platform TEXT NOT NULL,
			address TEXT NOT NULL,
			metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
			device_name TEXT NOT NULL DEFAULT '',
			app_version TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE(provider, address)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_targets_sender ON push_targets(sender_id)`,
		`CREATE TABLE IF NOT EXISTS push_settings (
			id BIGINT PRIMARY KEY CHECK (id = 1),
			config TEXT NOT NULL,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,

		// ── User settings ──
		`CREATE TABLE IF NOT EXISTS user_settings (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			channel TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			key TEXT NOT NULL,
			value TEXT NOT NULL DEFAULT '',
			updated_at BIGINT NOT NULL DEFAULT 0,
			UNIQUE(channel, sender_id, key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_user_settings_sender ON user_settings(channel, sender_id)`,

		// ── Cron jobs ──
		`CREATE TABLE IF NOT EXISTS cron_jobs (
			id TEXT PRIMARY KEY,
			message TEXT NOT NULL,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL DEFAULT '',
			cron_expr TEXT,
			every_seconds INTEGER NOT NULL DEFAULT 0,
			delay_seconds INTEGER NOT NULL DEFAULT 0,
			at TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			next_run TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_trigger TIMESTAMPTZ,
			one_shot BOOLEAN NOT NULL DEFAULT false
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cron_next_run ON cron_jobs(next_run)`,
		`CREATE INDEX IF NOT EXISTS idx_cron_sender ON cron_jobs(sender_id)`,

		// ── Event triggers ──
		`CREATE TABLE IF NOT EXISTS event_triggers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			event_type TEXT NOT NULL DEFAULT 'webhook',
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			message_tpl TEXT NOT NULL,
			secret TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT true,
			one_shot BOOLEAN NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_fired TIMESTAMPTZ,
			fire_count INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_triggers_sender ON event_triggers(sender_id)`,
		`CREATE INDEX IF NOT EXISTS idx_triggers_type ON event_triggers(event_type, enabled)`,

		// ── User chats ──
		`CREATE TABLE IF NOT EXISTS user_chats (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			channel TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			label TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			sort_order INTEGER NOT NULL DEFAULT 0,
			UNIQUE(channel, sender_id, chat_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_user_chats_sender ON user_chats(channel, sender_id)`,
		// 生产库早有此索引；仓库 schema 直到 2026-10 才补上（与 SQLite 侧对齐）。
		`CREATE INDEX IF NOT EXISTS idx_user_chats_channel_chat ON user_chats(channel, chat_id)`,

		// ── Pending resumes ──
		`CREATE TABLE IF NOT EXISTS pending_resumes (
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (channel, chat_id)
		)`,

		// ── Interactive SubAgent registry (restart recovery) ──
		// Minimal facts needed to rebuild the sub-agent tree; messages live in
		// each sub-agent's own session. Timestamps are RFC3339 TEXT on purpose:
		// the registry orders/compares them as fixed-width UTC strings, which is
		// identical to the SQLite backend (see sqlite.ListActive).
		`CREATE TABLE IF NOT EXISTS interactive_agents (
			agent_key TEXT PRIMARY KEY,
			parent_channel TEXT NOT NULL,
			parent_chat_id TEXT NOT NULL,
			role_name TEXT NOT NULL,
			instance TEXT NOT NULL DEFAULT '',
			group_id TEXT NOT NULL DEFAULT '',
			task TEXT NOT NULL DEFAULT '',
			background BOOLEAN NOT NULL DEFAULT false,
			status TEXT NOT NULL DEFAULT 'idle',
			turn_id BIGINT NOT NULL DEFAULT 0,
			model_name TEXT NOT NULL DEFAULT '',
			sub_id TEXT NOT NULL DEFAULT '',
			origin_user_id TEXT NOT NULL DEFAULT '',
			workspace_root TEXT NOT NULL DEFAULT '',
			parent_agent_id TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			last_reply TEXT NOT NULL DEFAULT '',
			last_reply_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS ix_ia_parent ON interactive_agents(parent_channel, parent_chat_id)`,
		`CREATE INDEX IF NOT EXISTS ix_ia_status ON interactive_agents(status)`,
		`CREATE INDEX IF NOT EXISTS ix_ia_updated ON interactive_agents(updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_ia_role_instance ON interactive_agents(role_name, instance)`,

		// ── Durable inter-agent & structured-receipt mailbox ──
		`CREATE TABLE IF NOT EXISTS agent_mailbox (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL DEFAULT '',
			sender_name TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT '',
			correlation_id TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT NOT NULL DEFAULT '',
			priority INTEGER NOT NULL DEFAULT 0,
			content TEXT NOT NULL,
			metadata_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending',
			deliver_after BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mailbox_target_status ON agent_mailbox(channel, chat_id, status, deliver_after, priority DESC, id ASC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_mailbox_target_idem ON agent_mailbox(channel, chat_id, idempotency_key) WHERE idempotency_key <> ''`,

		// ── Canonical per-session timeline ledger ──
		`CREATE TABLE IF NOT EXISTS session_timeline (
			seq BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			turn_id BIGINT NOT NULL DEFAULT 0,
			iteration INTEGER NOT NULL DEFAULT 0,
			block_kind TEXT NOT NULL,
			history_id BIGINT NOT NULL DEFAULT 0,
			summary_json TEXT NOT NULL DEFAULT '{}',
			detail_json TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_timeline_tenant_seq ON session_timeline(tenant_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_timeline_tenant_turn_iter ON session_timeline(tenant_id, turn_id, iteration)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_timeline_iter ON session_timeline(tenant_id, turn_id, iteration) WHERE block_kind = 'assistant_iter' AND turn_id > 0`,

		// ── Iteration history ──
		`CREATE TABLE IF NOT EXISTS iteration_history (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			message_id BIGINT NOT NULL DEFAULT 0,
			tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			turn_id BIGINT NOT NULL DEFAULT 0,
			iteration INTEGER NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			reasoning TEXT NOT NULL DEFAULT '',
			tools TEXT NOT NULL DEFAULT '[]',
			tokens INTEGER NOT NULL DEFAULT 0,
			ttft_ms INTEGER NOT NULL DEFAULT 0,
			tokens_per_sec INTEGER NOT NULL DEFAULT 0,
			total_ms INTEGER NOT NULL DEFAULT 0,
			tpot_ms INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			cached_tokens INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			subscription_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_iter_history_msg ON iteration_history(message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_iter_history_turn ON iteration_history(tenant_id, turn_id)`,
		`CREATE INDEX IF NOT EXISTS idx_iter_history_turn_iter ON iteration_history(tenant_id, turn_id, iteration)`,

		// ── Shared artifacts ──
		`CREATE TABLE IF NOT EXISTS shared_artifacts (
			token TEXT PRIMARY KEY,
			plugin_id TEXT NOT NULL DEFAULT '',
			content_type TEXT NOT NULL,
			payload TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			created_by BIGINT NOT NULL DEFAULT 0,
			expires_at TIMESTAMPTZ,
			revoked_at TIMESTAMPTZ
		)`,

		// ── OAuth tokens ──
		`CREATE TABLE IF NOT EXISTS oauth_tokens (
			provider TEXT NOT NULL,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			access_token TEXT NOT NULL DEFAULT '',
			refresh_token TEXT NOT NULL DEFAULT '',
			expires_at TIMESTAMPTZ,
			scopes TEXT NOT NULL DEFAULT '',
			raw TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (provider, channel, chat_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_oauth_tokens_expires_at ON oauth_tokens(expires_at)`,

		// ── Agent memory (official "xbot" provider) ──
		// Native PG full-text search: a generated tsvector column + GIN index.
		// No extension is required (verified on PG 16: to_tsvector('simple', ...)
		// treats a CJK run as one token, exactly like SQLite's unicode61, and the
		// provider hands over CJK-space-separated search_text, so the token streams
		// line up on both backends).
		`CREATE TABLE IF NOT EXISTS xbot_short_term_memories (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			user_id BIGINT NOT NULL DEFAULT 0,
			tenant_id BIGINT NOT NULL DEFAULT 0,
			session_id TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			key_topics TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_accessed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			access_count INTEGER NOT NULL DEFAULT 0,
			heat_score DOUBLE PRECISION NOT NULL DEFAULT 1.0,
			-- Mirrors the SQLite short-term FTS columns (summary, key_topics).
			search_tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple', summary || ' ' || key_topics)) STORED
		)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_stm_user ON xbot_short_term_memories(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_stm_session ON xbot_short_term_memories(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_stm_tsv ON xbot_short_term_memories USING GIN (search_tsv)`,

		`CREATE TABLE IF NOT EXISTS xbot_long_term_memories (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			user_id BIGINT NOT NULL DEFAULT 0,
			tenant_id BIGINT NOT NULL DEFAULT 0,
			type TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL DEFAULT '',
			keywords TEXT NOT NULL DEFAULT '',
			tags TEXT NOT NULL DEFAULT '',
			source_session TEXT NOT NULL DEFAULT '',
			importance DOUBLE PRECISION NOT NULL DEFAULT 0.5,
			heat_score DOUBLE PRECISION NOT NULL DEFAULT 1.0,
			access_count INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			last_accessed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			file_path TEXT NOT NULL DEFAULT '',
			search_text TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT 'global',
			superseded_by BIGINT,
			-- Same field set as the SQLite FTS5 index (content, keywords, tags,
			-- search_text): indexing search_text alone would make a query on a
			-- keyword miss on PG while hitting on SQLite.
			search_tsv tsvector GENERATED ALWAYS AS (
				to_tsvector('simple', content || ' ' || keywords || ' ' || tags || ' ' || search_text)
			) STORED
		)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_ltm_user ON xbot_long_term_memories(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_ltm_type ON xbot_long_term_memories(type)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_ltm_heat ON xbot_long_term_memories(heat_score)`,
		`CREATE INDEX IF NOT EXISTS idx_xbot_ltm_tsv ON xbot_long_term_memories USING GIN (search_tsv)`,

		`CREATE TABLE IF NOT EXISTS session_catalog (
			id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			tenant_id BIGINT NOT NULL DEFAULT 0,
			sender_id TEXT NOT NULL DEFAULT '',
			label TEXT NOT NULL DEFAULT '',
			first_prompt TEXT NOT NULL DEFAULT '',
			last_preview TEXT NOT NULL DEFAULT '',
			work_dir TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			pinned BOOLEAN NOT NULL DEFAULT false,
			sort_order INTEGER NOT NULL DEFAULT 0,
			archived_at BIGINT NOT NULL DEFAULT 0,
			message_count INTEGER NOT NULL DEFAULT 0,
			created_at_ns BIGINT NOT NULL DEFAULT 0,
			last_active_ns BIGINT NOT NULL DEFAULT 0,
			search_text TEXT NOT NULL DEFAULT '',
			parent_tenant_id BIGINT NOT NULL DEFAULT 0,
			parent_channel TEXT NOT NULL DEFAULT '',
			parent_chat_id TEXT NOT NULL DEFAULT '',
			fork_upto_history_id BIGINT NOT NULL DEFAULT 0,
			fork_turn_id BIGINT NOT NULL DEFAULT 0,
			fork_kind TEXT NOT NULL DEFAULT '',
			visibility TEXT NOT NULL DEFAULT 'normal',
			lineage_root_id BIGINT NOT NULL DEFAULT 0,
			lineage_depth INTEGER NOT NULL DEFAULT 0,
			UNIQUE (channel, chat_id)
		)`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS parent_tenant_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS parent_channel TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS parent_chat_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS fork_upto_history_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS fork_turn_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS fork_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS visibility TEXT NOT NULL DEFAULT 'normal'`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS lineage_root_id BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE session_catalog ADD COLUMN IF NOT EXISTS lineage_depth INTEGER NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_pg_session_catalog_lineage_root ON session_catalog(lineage_root_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_session_catalog_stream ON session_catalog(archived_at, last_active_ns DESC, chat_id DESC, channel DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_session_catalog_workdir ON session_catalog(work_dir, archived_at, last_active_ns DESC)`,

		// ── Persistent background tasks & restart recovery ──
		`CREATE TABLE IF NOT EXISTS background_tasks (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL DEFAULT 'shell',
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL DEFAULT '',
			command TEXT NOT NULL DEFAULT '',
			subagent_key TEXT NOT NULL DEFAULT '',
			role_name TEXT NOT NULL DEFAULT '',
			instance TEXT NOT NULL DEFAULT '',
			pid INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'running',
			exit_code INTEGER NOT NULL DEFAULT -1,
			error TEXT NOT NULL DEFAULT '',
			output_preview TEXT NOT NULL DEFAULT '',
			output_tail TEXT NOT NULL DEFAULT '',
			log_path TEXT NOT NULL DEFAULT '',
			log_bytes BIGINT NOT NULL DEFAULT 0,
			notified_agent INTEGER NOT NULL DEFAULT 0,
			started_at TEXT NOT NULL,
			finished_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS ix_bgtask_session_started ON background_tasks(channel, chat_id, started_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS ix_bgtask_status ON background_tasks(status)`,
		`CREATE INDEX IF NOT EXISTS ix_bgtask_unnotified ON background_tasks(channel, chat_id, status, notified_agent)`,

		// ── Provider Files API handle cache ──
		`CREATE TABLE IF NOT EXISTS llm_file_handles (
			provider TEXT NOT NULL,
			subscription_id TEXT NOT NULL,
			sha256 TEXT NOT NULL,
			file_id TEXT NOT NULL,
			file_uri TEXT NOT NULL DEFAULT '',
			mime_type TEXT NOT NULL DEFAULT '',
			size_bytes BIGINT NOT NULL DEFAULT 0,
			expires_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			PRIMARY KEY (provider, subscription_id, sha256)
		)`,
		`CREATE INDEX IF NOT EXISTS ix_llm_files_expires ON llm_file_handles(expires_at)`,

		// ── Unified v6/v85 interactions (AskCards, Multi-Type Artifacts, ReviewComments) ──
		`CREATE TABLE IF NOT EXISTS ask_cards (
			id TEXT PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			sender_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL,
			prompt TEXT NOT NULL,
			mode TEXT NOT NULL DEFAULT 'single',
			severity TEXT NOT NULL DEFAULT 'normal',
			options_json TEXT NOT NULL DEFAULT '[]',
			artifact_id TEXT NOT NULL DEFAULT '',
			origin_session TEXT NOT NULL DEFAULT '',
			origin_agent TEXT NOT NULL DEFAULT '',
			correlation_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			answer_json TEXT NOT NULL DEFAULT '',
			created_at_ns BIGINT NOT NULL,
			resolved_at_ns BIGINT NOT NULL DEFAULT 0
		)`,
		`ALTER TABLE ask_cards ADD COLUMN IF NOT EXISTS origin_session TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ask_cards ADD COLUMN IF NOT EXISTS origin_agent TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ask_cards ADD COLUMN IF NOT EXISTS correlation_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_pg_ask_cards_session_status ON ask_cards(channel, chat_id, status, created_at_ns DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_ask_cards_pending_global ON ask_cards(status, created_at_ns DESC) WHERE status = 'pending'`,

		`CREATE TABLE IF NOT EXISTS session_artifacts (
			id TEXT PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			root_channel TEXT NOT NULL DEFAULT '',
			root_chat_id TEXT NOT NULL DEFAULT '',
			origin_agent TEXT NOT NULL DEFAULT '',
			slug TEXT NOT NULL,
			title TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			file_name TEXT NOT NULL,
			rel_path TEXT NOT NULL,
			mime_type TEXT NOT NULL,
			kind TEXT NOT NULL,
			size_bytes BIGINT NOT NULL DEFAULT 0,
			sha256 TEXT NOT NULL DEFAULT '',
			version INTEGER NOT NULL DEFAULT 1,
			request_feedback INTEGER NOT NULL DEFAULT 0,
			review_status TEXT NOT NULL DEFAULT 'none',
			created_at_ns BIGINT NOT NULL,
			updated_at_ns BIGINT NOT NULL,
			UNIQUE(channel, chat_id, slug)
		)`,
		`ALTER TABLE session_artifacts ADD COLUMN IF NOT EXISTS root_channel TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_artifacts ADD COLUMN IF NOT EXISTS root_chat_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE session_artifacts ADD COLUMN IF NOT EXISTS origin_agent TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_pg_session_artifacts_session ON session_artifacts(channel, chat_id, updated_at_ns DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_session_artifacts_root ON session_artifacts(root_channel, root_chat_id, updated_at_ns DESC)`,

		`CREATE TABLE IF NOT EXISTS artifact_revisions (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			rel_path TEXT NOT NULL,
			size_bytes BIGINT NOT NULL DEFAULT 0,
			sha256 TEXT NOT NULL DEFAULT '',
			created_at_ns BIGINT NOT NULL,
			PRIMARY KEY (artifact_id, version)
		)`,

		`CREATE TABLE IF NOT EXISTS review_comments (
			id TEXT PRIMARY KEY,
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			target_version INTEGER NOT NULL DEFAULT 0,
			file_path TEXT NOT NULL DEFAULT '',
			anchor_type TEXT NOT NULL,
			anchor_json TEXT NOT NULL DEFAULT '{}',
			body TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'draft',
			batch_id TEXT NOT NULL DEFAULT '',
			created_at_ns BIGINT NOT NULL,
			updated_at_ns BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_review_comments_target ON review_comments(target_type, target_id, status, created_at_ns ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_review_comments_session_draft ON review_comments(channel, chat_id, status) WHERE status = 'draft'`,

		// ── Seed: shared tenant ──
		`INSERT INTO tenants (id, channel, chat_id) OVERRIDING SYSTEM VALUE
		 VALUES (0, '_shared', '_shared')
		 ON CONFLICT (channel, chat_id) DO NOTHING`,
	}

	for _, q := range queries {
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("exec DDL: %w\nquery: %s", err, q)
		}
	}
	return nil
}
