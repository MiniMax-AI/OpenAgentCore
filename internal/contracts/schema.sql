-- schema.sql: MySQL 8.0 canonical schema for OpenAgentCore.
-- Rules:
--   1. ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin (zero physical FKs).
--   2. Every connection runs with SET SESSION transaction_isolation = 'READ-COMMITTED'.
--   3. Raw JSON payloads use LONGTEXT (never MySQL JSON columns) to preserve exact key order & byte identity.
--   4. Timestamps and lease deadlines use DB clock CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED).
--   5. Fixed global write lock order:
--        session_metadata(session_id) -> sessions (non-'main' thread_id ASC, then 'main') -> run_leases -> work -> sandboxes / runtime_segments.

CREATE TABLE IF NOT EXISTS `session_metadata` (
  `session_id`                VARCHAR(64) NOT NULL,
  `group_id`                  VARCHAR(128) NOT NULL,
  `parent_session_id`         VARCHAR(64) NOT NULL DEFAULT '',
  `principal_id`              VARCHAR(128) NOT NULL DEFAULT '',
  `agent_id`                  VARCHAR(64) NOT NULL,
  `agent_version`             BIGINT NOT NULL,
  `harness_id`                VARCHAR(64) NOT NULL,
  `harness_version`           VARCHAR(64) NOT NULL,
  `harness_driver_digest`     VARCHAR(64) NOT NULL DEFAULT '',
  `harness_worker_sha256`     VARCHAR(64) NOT NULL DEFAULT '',
  `environment_id`            VARCHAR(64) NOT NULL,
  `environment_build_id`      VARCHAR(64) NOT NULL DEFAULT '',
  `environment_snapshot_json` LONGTEXT NULL,
  `model_alias`               VARCHAR(128) NOT NULL DEFAULT '',
  `title`                     VARCHAR(512) NOT NULL DEFAULT '',
  `metadata_json`             LONGTEXT NULL,
  `attributes_json`           LONGTEXT NULL,
  `resources_json`            LONGTEXT NULL,
  `budget_json`               LONGTEXT NULL,
  `budget_webhook_armed`      TINYINT(1) NOT NULL DEFAULT 1,
  `vault_ids_json`            LONGTEXT NULL,
  `archived_at`               BIGINT NULL,
  `deleted_at`                BIGINT NULL,
  `volume_deleted_at`         BIGINT NULL,
  `created_at`                BIGINT NOT NULL,
  `updated_at`                BIGINT NOT NULL,
  PRIMARY KEY (`session_id`),
  KEY `idx_sm_group_created` (`group_id`, `created_at` DESC),
  KEY `idx_sm_group_lifecycle` (`group_id`, `archived_at`, `deleted_at`),
  KEY `idx_sm_vol_delete` (`deleted_at`, `volume_deleted_at`),
  KEY `idx_sm_parent` (`parent_session_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `sessions` (
  `session_id`          VARCHAR(64) NOT NULL,
  `thread_id`           VARCHAR(96) NOT NULL,
  `last_seq`            BIGINT NOT NULL DEFAULT 0,
  `last_created_at`     BIGINT NOT NULL DEFAULT 0,
  `context_seq`         BIGINT NOT NULL DEFAULT 0,
  `base_seq`            BIGINT NOT NULL DEFAULT 0,
  `settled_seq`         BIGINT NOT NULL DEFAULT 0,
  `status`              VARCHAR(16) NOT NULL DEFAULT 'idle',
  `external_status`     VARCHAR(24) NOT NULL DEFAULT 'idle',
  `wake_at`             BIGINT NULL,
  `sandbox_pending`     INT NOT NULL DEFAULT 0,
  `usage_projected_seq` BIGINT NOT NULL DEFAULT 0,
  `usage_snapshot_json` LONGTEXT NULL,
  `archived_at`         BIGINT NULL,
  `deleted_at`          BIGINT NULL,
  `updated_at`          BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`session_id`, `thread_id`),
  KEY `idx_sessions_runnable` (`archived_at`, `deleted_at`, `status`, `wake_at`),
  KEY `idx_sessions_wake` (`wake_at`),
  KEY `idx_sessions_sandbox` (`sandbox_pending`, `archived_at`, `deleted_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `events` (
  `session_id`  VARCHAR(64) NOT NULL,
  `thread_id`   VARCHAR(96) NOT NULL,
  `seq`         BIGINT NOT NULL,
  `event_id`    VARCHAR(64) NOT NULL DEFAULT '',
  `type`        VARCHAR(64) NOT NULL,
  `dedupe_key`  VARCHAR(255) NULL,
  `tool_use_id` VARCHAR(96) NULL,
  `body`        LONGTEXT NOT NULL,
  `trace_ctx`   VARCHAR(128) NULL DEFAULT NULL,
  `created_at`  BIGINT NOT NULL,
  PRIMARY KEY (`session_id`, `thread_id`, `seq`),
  UNIQUE KEY `uk_events_dedupe` (`session_id`, `dedupe_key`),
  KEY `idx_events_event_id` (`session_id`, `event_id`),
  KEY `idx_events_tool` (`session_id`, `tool_use_id`),
  KEY `idx_events_type` (`session_id`, `thread_id`, `type`, `seq`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `run_leases` (
  `session_id`        VARCHAR(64) NOT NULL,
  `thread_id`         VARCHAR(96) NOT NULL,
  `epoch`             BIGINT NOT NULL DEFAULT 0,
  `owner`             VARCHAR(191) NULL,
  `lease_until`       BIGINT NULL,
  `last_heartbeat_ms` BIGINT NOT NULL DEFAULT 0,
  `attempts`          INT NOT NULL DEFAULT 0,
  `last_error`        TEXT NULL,
  PRIMARY KEY (`session_id`, `thread_id`),
  KEY `idx_run_leases_until` (`lease_until`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `run_claims` (
  `session_id` VARCHAR(64) NOT NULL,
  `thread_id`  VARCHAR(96) NOT NULL,
  `epoch`      BIGINT NOT NULL,
  `owner`      VARCHAR(191) NOT NULL,
  `claimed_at` BIGINT NOT NULL,
  PRIMARY KEY (`session_id`, `thread_id`, `epoch`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `work_claims` (
  `session_id` VARCHAR(64) NOT NULL,
  `generation` BIGINT NOT NULL,
  `owner`      VARCHAR(191) NOT NULL,
  `claimed_at` BIGINT NOT NULL,
  PRIMARY KEY (`session_id`, `generation`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `cluster_instances` (
  `role`              VARCHAR(32) NOT NULL,
  `instance_id`       VARCHAR(191) NOT NULL,
  `kind`              VARCHAR(32) NOT NULL DEFAULT '',
  `addr`              VARCHAR(255) NOT NULL DEFAULT '',
  `provider`          VARCHAR(32) NOT NULL DEFAULT '',
  `home`              VARCHAR(191) NOT NULL DEFAULT '',
  `last_heartbeat_ms` BIGINT NOT NULL,
  PRIMARY KEY (`role`, `instance_id`),
  KEY `idx_cluster_instances_heartbeat` (`last_heartbeat_ms`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `work` (
  `session_id`        VARCHAR(64) NOT NULL,
  `generation`        BIGINT NOT NULL DEFAULT 1,
  `state`             VARCHAR(16) NOT NULL DEFAULT 'stopped',
  `owner`             VARCHAR(191) NULL,
  `sandbox_id`        VARCHAR(64) NOT NULL DEFAULT '',
  `home`              VARCHAR(191) NOT NULL DEFAULT '',
  `moved_from`        VARCHAR(191) NOT NULL DEFAULT '',
  `lease_until`       BIGINT NULL,
  `last_heartbeat_ms` BIGINT NOT NULL DEFAULT 0,
  `last_active_ms`    BIGINT NOT NULL DEFAULT 0,
  `started_at`        BIGINT NOT NULL DEFAULT 0,
  `updated_at`        BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`session_id`),
  KEY `idx_work_state_lease` (`state`, `lease_until`),
  KEY `idx_work_idle` (`state`, `last_active_ms`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `sandboxes` (
  `sandbox_id`            VARCHAR(64) NOT NULL,
  `group_id`              VARCHAR(128) NOT NULL,
  `session_id`            VARCHAR(64) NOT NULL,
  `generation`            BIGINT NOT NULL DEFAULT 1,
  `attempt`               INT NOT NULL DEFAULT 1,
  `provider`              VARCHAR(32) NOT NULL DEFAULT 'microsandbox',
  `provider_instance_ref` VARCHAR(191) NOT NULL DEFAULT '',
  `volume_ref`            VARCHAR(191) NOT NULL DEFAULT '',
  `environment_build_id`  VARCHAR(64) NOT NULL DEFAULT '',
  `state`                 VARCHAR(32) NOT NULL DEFAULT 'creating',
  `state_detail`          VARCHAR(255) NOT NULL DEFAULT '',
  `idle_since`            BIGINT NOT NULL DEFAULT 0,
  `paused_at`             BIGINT NOT NULL DEFAULT 0,
  `outputs_pending`       TINYINT NOT NULL DEFAULT 0,
  `volume_deleted_at`     BIGINT NULL,
  `created_at`            BIGINT NOT NULL,
  `updated_at`            BIGINT NOT NULL,
  PRIMARY KEY (`sandbox_id`),
  UNIQUE KEY `uk_sandboxes_session_gen` (`session_id`, `generation`),
  KEY `idx_sandboxes_state_idle` (`state`, `idle_since`),
  KEY `idx_sandboxes_group_state` (`group_id`, `state`),
  KEY `idx_sandboxes_vol_delete` (`session_id`, `volume_deleted_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- The sandbox_ops.v1 channel: transport only, between the runner and the worker of a session
-- whose engine builds its tools from fine-grained file and process operations. No recovery
-- decision reads this table; any row may be deleted at any time without changing an outcome.
-- A row closes with its call (DELETE on res:<tool_use_id>) and is swept after an hour.
CREATE TABLE IF NOT EXISTS `sandbox_ops` (
  `op_id`       VARCHAR(40)  NOT NULL,
  `session_id`  VARCHAR(64)  NOT NULL,
  `thread_id`   VARCHAR(96)  NOT NULL,
  `tool_use_id` VARCHAR(128) NOT NULL DEFAULT '',
  `seq`         INT          NOT NULL,
  `kind`        VARCHAR(16)  NOT NULL,
  `args`        LONGTEXT     NOT NULL,
  `journal`     TINYINT      NOT NULL,
  `state`       VARCHAR(12)  NOT NULL,
  `generation`  BIGINT       NULL,
  `cancel`      TINYINT      NOT NULL DEFAULT 0,
  `result`      LONGTEXT     NULL,
  `created_at`  BIGINT NOT NULL,
  `updated_at`  BIGINT NOT NULL,
  PRIMARY KEY (`op_id`),
  KEY `sandbox_ops_claim` (`session_id`, `state`),
  KEY `sandbox_ops_call` (`session_id`, `tool_use_id`, `seq`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `environments` (
  `env_id`          VARCHAR(64) NOT NULL,
  `group_id`        VARCHAR(128) NOT NULL,
  `name`            VARCHAR(128) NOT NULL,
  `description`     VARCHAR(1024) NOT NULL DEFAULT '',
  `kind`            VARCHAR(32) NOT NULL DEFAULT 'cloud',
  `config_json`     LONGTEXT NOT NULL,
  `networking_json` LONGTEXT NOT NULL,
  `active_build_id` VARCHAR(64) NOT NULL DEFAULT '',
  `latest_build_id` VARCHAR(64) NOT NULL DEFAULT '',
  `revision`        INT NOT NULL DEFAULT 1,
  `metadata_json`   LONGTEXT NULL,
  `archived_at`     BIGINT NULL,
  `created_at`      BIGINT NOT NULL,
  `updated_at`      BIGINT NOT NULL,
  PRIMARY KEY (`env_id`),
  KEY `idx_env_group_archived_created` (`group_id`, `archived_at`, `created_at` DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `agent_heads` (
  `agent_id`       VARCHAR(64) NOT NULL,
  `group_id`       VARCHAR(128) NOT NULL,
  `latest_version` BIGINT NOT NULL DEFAULT 1,
  `name`           VARCHAR(128) NOT NULL DEFAULT '',
  `archived_at`    BIGINT NULL,
  `created_at`     BIGINT NOT NULL,
  `updated_at`     BIGINT NOT NULL,
  PRIMARY KEY (`agent_id`),
  KEY `idx_agent_heads_group_updated` (`group_id`, `archived_at`, `updated_at` DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `agents` (
  `agent_id`        VARCHAR(64) NOT NULL,
  `version`         BIGINT NOT NULL,
  `group_id`        VARCHAR(128) NOT NULL,
  `harness_id`      VARCHAR(64) NOT NULL,
  `harness_version` VARCHAR(64) NOT NULL,
  `body`            LONGTEXT NOT NULL,
  `created_at`      BIGINT NOT NULL,
  PRIMARY KEY (`agent_id`, `version`),
  KEY `idx_agents_group` (`group_id`, `agent_id`, `version`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `session_agents` (
  `session_id` VARCHAR(64) NOT NULL,
  `group_id`   VARCHAR(128) NOT NULL,
  `agent_id`   VARCHAR(64) NOT NULL,
  `version`    BIGINT NOT NULL,
  PRIMARY KEY (`session_id`),
  KEY `idx_session_agents_agent` (`agent_id`, `version`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `skill_heads` (
  `skill_id`       VARCHAR(64) NOT NULL,
  `group_id`       VARCHAR(128) NOT NULL,
  `name`           VARCHAR(191) NOT NULL,
  `display_name`   VARCHAR(255) NOT NULL DEFAULT '',
  `source_type`    VARCHAR(32) NOT NULL DEFAULT 'custom',
  `latest_version` VARCHAR(191) NOT NULL DEFAULT '',
  `active_guard`   VARCHAR(64) NOT NULL DEFAULT '',
  `archived_at`    BIGINT NULL,
  `deleted_at`     BIGINT NULL,
  `created_at`     BIGINT NOT NULL,
  `updated_at`     BIGINT NOT NULL,
  PRIMARY KEY (`skill_id`),
  UNIQUE KEY `uk_skill_heads_group_name` (`group_id`, `name`, `active_guard`),
  KEY `idx_skill_heads_group_updated` (`group_id`, `archived_at`, `updated_at` DESC),
  KEY `idx_skill_heads_group_del` (`group_id`, `deleted_at`, `created_at`, `skill_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `skills` (
  `seq`          BIGINT NOT NULL AUTO_INCREMENT,
  `skill_id`     VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`     VARCHAR(128) NOT NULL DEFAULT '*',
  `name`         VARCHAR(191) NOT NULL,
  `version`      VARCHAR(191) NOT NULL,
  `description`  TEXT NOT NULL,
  `skill_md`     LONGTEXT NOT NULL,
  `active_guard` VARCHAR(64) NOT NULL DEFAULT '',
  `deleted_at`   BIGINT NULL,
  `created_at`   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_skills_group_name_ver` (`group_id`, `name`, `version`, `active_guard`),
  KEY `idx_skills_id` (`skill_id`),
  KEY `idx_skills_skill_ver` (`group_id`, `skill_id`, `version`, `deleted_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `skill_files` (
  `seq`        BIGINT NOT NULL AUTO_INCREMENT,
  `skill_id`   VARCHAR(64) NOT NULL,
  `group_id`   VARCHAR(128) NOT NULL,
  `version`    VARCHAR(191) NOT NULL,
  `rel_path`   VARCHAR(255) NOT NULL,
  `content`    LONGBLOB NOT NULL,
  `size_bytes` BIGINT NOT NULL,
  `created_at` BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_skill_files` (`group_id`, `skill_id`, `version`, `rel_path`),
  KEY `idx_skill_files_lookup` (`group_id`, `skill_id`, `version`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `files` (
  `seq`          BIGINT NOT NULL AUTO_INCREMENT,
  `file_id`      VARCHAR(64) NOT NULL,
  `group_id`     VARCHAR(128) NOT NULL,
  `filename`     VARCHAR(512) NOT NULL,
  `mime_type`    VARCHAR(255) NOT NULL,
  `size_bytes`   BIGINT NOT NULL,
  `sha256`       CHAR(64) NOT NULL,
  `storage_path` VARCHAR(1024) NOT NULL,
  `downloadable` TINYINT(1) NOT NULL DEFAULT 1,
  `scope_type`   VARCHAR(64) NOT NULL DEFAULT '',
  `scope_id`     VARCHAR(128) NOT NULL DEFAULT '',
  `expires_at`   BIGINT NULL,
  `created_at`   BIGINT NOT NULL,
  `deleted_at`   BIGINT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_files_id` (`file_id`),
  KEY `idx_files_group_created` (`group_id`, `deleted_at`, `created_at`, `file_id`),
  KEY `idx_files_scope` (`group_id`, `scope_id`, `deleted_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `vaults` (
  `seq`           BIGINT NOT NULL AUTO_INCREMENT,
  `vault_id`      VARCHAR(64) NOT NULL,
  `group_id`      VARCHAR(128) NOT NULL,
  `display_name`  VARCHAR(255) NOT NULL,
  `metadata_json` LONGTEXT NOT NULL,
  `archived_at`   BIGINT NULL,
  `deleted_at`    BIGINT NULL,
  `created_at`    BIGINT NOT NULL,
  `updated_at`    BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_vaults_id` (`vault_id`),
  KEY `idx_vaults_group_created` (`group_id`, `deleted_at`, `archived_at`, `created_at`, `vault_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `vault_credentials` (
  `seq`               BIGINT NOT NULL AUTO_INCREMENT,
  `credential_id`     VARCHAR(64) NOT NULL,
  `vault_id`          VARCHAR(64) NOT NULL,
  `group_id`          VARCHAR(128) NOT NULL,
  `auth_type`         VARCHAR(64) NOT NULL,
  `display_name`      VARCHAR(255) NULL,
  `metadata_json`     LONGTEXT NOT NULL,
  `public_auth_json`  LONGTEXT NOT NULL,
  `secret_ciphertext` LONGBLOB NOT NULL,
  `archived_at`       BIGINT NULL,
  `deleted_at`        BIGINT NULL,
  `created_at`        BIGINT NOT NULL,
  `updated_at`        BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_vault_creds_id` (`credential_id`),
  KEY `idx_vault_creds_vault` (`group_id`, `vault_id`, `deleted_at`, `archived_at`, `created_at`, `credential_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `model_configs` (
  `group_id`               VARCHAR(128) NOT NULL,
  `model_alias`            VARCHAR(128) NOT NULL,
  `provider_type`          VARCHAR(32) NOT NULL DEFAULT 'anthropic-messages',
  `upstream_model`         VARCHAR(191) NOT NULL,
  `base_url`               VARCHAR(512) NOT NULL DEFAULT '',
  `encrypted_dek_b64`      TEXT NOT NULL,
  `api_key_ciphertext_b64` TEXT NOT NULL,
  `thinking_level`         VARCHAR(32) NOT NULL DEFAULT 'medium',
  `extra_headers_json`     LONGTEXT NULL,
  `enabled`                TINYINT NOT NULL DEFAULT 1,
  `info_json`              LONGTEXT NULL,
  `created_at`             BIGINT NOT NULL,
  `updated_at`             BIGINT NOT NULL,
  PRIMARY KEY (`group_id`, `model_alias`),
  KEY `idx_model_configs_provider` (`provider_type`, `enabled`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `local_users` (
  `user_id`        VARCHAR(64) NOT NULL,
  `email`          VARCHAR(191) NOT NULL,
  `password_hash`  VARCHAR(255) NOT NULL DEFAULT '',
  `idp_issuer_sub` VARCHAR(255) NOT NULL DEFAULT '',
  `status`         VARCHAR(24) NOT NULL DEFAULT 'active',
  `session_ver`    INT NOT NULL DEFAULT 1,
  `created_at`     BIGINT NOT NULL,
  `updated_at`     BIGINT NOT NULL,
  PRIMARY KEY (`user_id`),
  UNIQUE KEY `uk_local_users_email` (`email`),
  KEY `idx_local_users_idp` (`idp_issuer_sub`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `local_groups` (
  `group_id`   VARCHAR(128) NOT NULL,
  `user_id`    VARCHAR(64) NOT NULL,
  `group_name` VARCHAR(128) NOT NULL DEFAULT '',
  `role`       VARCHAR(24) NOT NULL DEFAULT 'member',
  `status`     VARCHAR(24) NOT NULL DEFAULT 'active',
  `created_at` BIGINT NOT NULL,
  `updated_at` BIGINT NOT NULL,
  PRIMARY KEY (`group_id`, `user_id`),
  KEY `idx_local_groups_user` (`user_id`, `status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `local_api_keys` (
  `key_id`     VARCHAR(64) NOT NULL,
  `group_id`   VARCHAR(128) NOT NULL,
  `created_by` VARCHAR(64) NOT NULL DEFAULT '',
  `name`       VARCHAR(128) NOT NULL DEFAULT '',
  `key_prefix` VARCHAR(24) NOT NULL,
  `key_sha256` CHAR(64) NOT NULL,
  `expires_at` BIGINT NOT NULL DEFAULT 0,
  `revoked_at` BIGINT NOT NULL DEFAULT 0,
  `created_at` BIGINT NOT NULL,
  PRIMARY KEY (`key_id`),
  UNIQUE KEY `uk_local_api_keys_sha` (`key_sha256`),
  KEY `idx_local_api_keys_group` (`group_id`, `revoked_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `idempotency_keys` (
  `group_id`              VARCHAR(128) NOT NULL,
  `method`                VARCHAR(16) NOT NULL,
  `path`                  VARCHAR(255) NOT NULL,
  `idempotency_key`       VARCHAR(191) NOT NULL,
  `request_sha256`        CHAR(64) NOT NULL,
  `status_code`           INT NOT NULL DEFAULT 0,
  `response_content_type` VARCHAR(128) NOT NULL DEFAULT 'application/json',
  `response_body`         LONGTEXT NULL,
  `state`                 VARCHAR(16) NOT NULL DEFAULT 'in_progress',
  `created_at`            BIGINT NOT NULL,
  `expires_at`            BIGINT NOT NULL,
  PRIMARY KEY (`group_id`, `method`, `path`, `idempotency_key`),
  KEY `idx_idem_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS `memory_stores` (
  `seq`           BIGINT NOT NULL AUTO_INCREMENT,
  `memory_store_id` VARCHAR(64) NOT NULL,
  `group_id`      VARCHAR(128) NOT NULL,
  `name`          VARCHAR(255) NOT NULL,
  `description`   TEXT NOT NULL,
  `metadata_json` LONGTEXT NOT NULL,
  `archived_at`   BIGINT NULL,
  `deleted_at`    BIGINT NULL,
  `created_at`    BIGINT NOT NULL,
  `updated_at`    BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_ms_id` (`memory_store_id`),
  KEY `idx_ms_group_created` (`group_id`, `deleted_at`, `archived_at`, `created_at`, `memory_store_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `memories` (
  `seq`                BIGINT NOT NULL AUTO_INCREMENT,
  `memory_id`          VARCHAR(64) NOT NULL,
  `memory_store_id`    VARCHAR(64) NOT NULL,
  `group_id`           VARCHAR(128) NOT NULL,
  `path`               VARCHAR(1024) NOT NULL,
  `path_sha256`        CHAR(64) NOT NULL,
  `content`            MEDIUMTEXT NOT NULL,
  `content_size_bytes` BIGINT NOT NULL,
  `content_sha256`     CHAR(64) NOT NULL,
  `current_version_id` VARCHAR(64) NOT NULL,
  `active_guard`       VARCHAR(64) NOT NULL DEFAULT '',
  `deleted_at`         BIGINT NULL,
  `created_at`         BIGINT NOT NULL,
  `updated_at`         BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_mem_id` (`memory_id`),
  UNIQUE KEY `uk_mem_store_path` (`group_id`, `memory_store_id`, `path_sha256`, `active_guard`),
  KEY `idx_mem_list` (`group_id`, `memory_store_id`, `deleted_at`, `path`(191))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `memory_versions` (
  `seq`                BIGINT NOT NULL AUTO_INCREMENT,
  `memory_version_id`  VARCHAR(64) NOT NULL,
  `memory_id`          VARCHAR(64) NOT NULL,
  `memory_store_id`    VARCHAR(64) NOT NULL,
  `group_id`           VARCHAR(128) NOT NULL,
  `operation`          VARCHAR(24) NOT NULL,
  `path`               VARCHAR(1024) NULL,
  `content`            MEDIUMTEXT NULL,
  `content_size_bytes` BIGINT NULL,
  `content_sha256`     CHAR(64) NULL,
  `created_by_json`    LONGTEXT NULL,
  `redacted_at`        BIGINT NULL,
  `redacted_by_json`   LONGTEXT NULL,
  `created_at`         BIGINT NOT NULL,
  PRIMARY KEY (`seq`),
  UNIQUE KEY `uk_mv_id` (`memory_version_id`),
  KEY `idx_mv_store` (`group_id`, `memory_store_id`, `seq`),
  KEY `idx_mv_mem` (`group_id`, `memory_store_id`, `memory_id`, `seq`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `runtime_segments` (
  `segment_id`             VARCHAR(64) NOT NULL,
  `group_id`               VARCHAR(128) NOT NULL,
  `session_id`             VARCHAR(64) NOT NULL,
  `spec_tier`              VARCHAR(64) NOT NULL DEFAULT 'standard',
  `started_at`             BIGINT NOT NULL,
  `ended_at`               BIGINT NULL,
  `last_heartbeat_at`      BIGINT NOT NULL,
  `active_ms`              BIGINT NOT NULL DEFAULT 0,
  `close_reason`           VARCHAR(32) NOT NULL DEFAULT '',
  `input_tokens`           BIGINT NOT NULL DEFAULT 0,
  `output_tokens`          BIGINT NOT NULL DEFAULT 0,
  `cache_read_tokens`      BIGINT NOT NULL DEFAULT 0,
  `cache_creation_tokens`  BIGINT NOT NULL DEFAULT 0,
  `created_at`             BIGINT NOT NULL,
  `updated_at`             BIGINT NOT NULL,
  PRIMARY KEY (`segment_id`),
  KEY `idx_rseg_group_created` (`group_id`, `started_at`, `segment_id`),
  KEY `idx_rseg_session_open` (`session_id`, `ended_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS `environment_builds` (
  `id`                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `build_id`            VARCHAR(64) NOT NULL DEFAULT '',
  `env_id`              VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`            VARCHAR(128) NOT NULL DEFAULT '',
  `build_spec_json`     LONGTEXT NOT NULL,
  `status`              VARCHAR(24) NOT NULL DEFAULT 'waiting',
  `provider`            VARCHAR(32) NOT NULL DEFAULT '',
  `provider_ref_json`   LONGTEXT NOT NULL,
  `status_reason_json`  LONGTEXT NOT NULL,
  `logs_text`           LONGTEXT NOT NULL,
  `installed_json`      LONGTEXT NULL,
  `owner`               VARCHAR(128) NOT NULL DEFAULT '',
  `heartbeat_at`        BIGINT NOT NULL DEFAULT 0,
  `started_at`          BIGINT NOT NULL DEFAULT 0,
  `finished_at`         BIGINT NOT NULL DEFAULT 0,
  `created_at`          BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_build_id` (`build_id`),
  KEY `idx_env_created` (`env_id`, `created_at` DESC),
  KEY `idx_status_created` (`status`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `outbox` (
  `id`              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `topic`           VARCHAR(48) NOT NULL DEFAULT '',
  `target_key`      VARCHAR(96) NOT NULL DEFAULT '',
  `idempotency_key` VARCHAR(191) NOT NULL DEFAULT '',
  `payload_json`    LONGTEXT NOT NULL,
  `status`          TINYINT NOT NULL DEFAULT 0,
  `attempts`        INT NOT NULL DEFAULT 0,
  `next_retry_at`   BIGINT NOT NULL DEFAULT 0,
  `locked_by`       VARCHAR(96) NOT NULL DEFAULT '',
  `locked_until`    BIGINT NOT NULL DEFAULT 0,
  `created_at`      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_topic_idem` (`topic`, `idempotency_key`),
  KEY `idx_topic_due` (`topic`, `status`, `next_retry_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `webhook_endpoints` (
  `id`                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `endpoint_id`           VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`              VARCHAR(128) NOT NULL DEFAULT '',
  `url`                   VARCHAR(1024) NOT NULL DEFAULT '',
  `description`           VARCHAR(512) NOT NULL DEFAULT '',
  `encrypted_dek_b64`     TEXT NOT NULL,
  `secret_ciphertext_b64` TEXT NOT NULL,
  `event_types_json`      LONGTEXT NOT NULL,
  `status`                VARCHAR(24) NOT NULL DEFAULT 'enabled',
  `disabled_reason`       VARCHAR(64) NOT NULL DEFAULT '',
  `failing_since_ms`      BIGINT NOT NULL DEFAULT 0,
  `archived_at`           BIGINT NOT NULL DEFAULT 0,
  `created_at`            BIGINT NOT NULL DEFAULT 0,
  `updated_at`            BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_endpoint_id` (`endpoint_id`),
  KEY `idx_group_status` (`group_id`, `status`, `archived_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `session_resource_secrets` (
  `id`                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `resource_id`           VARCHAR(64) NOT NULL DEFAULT '',
  `session_id`            VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`              VARCHAR(128) NOT NULL DEFAULT '',
  `resource_type`         VARCHAR(48) NOT NULL DEFAULT '',
  `encrypted_dek_b64`     TEXT NOT NULL,
  `secret_ciphertext_b64` TEXT NOT NULL,
  `created_at`            BIGINT NOT NULL DEFAULT 0,
  `updated_at`            BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_session_res_secret` (`session_id`, `resource_id`),
  KEY `idx_srs_group_session` (`group_id`, `session_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS `edge_dispatchers` (
  `id`             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `dispatcher_id`  VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`       VARCHAR(128) NOT NULL DEFAULT '',
  `name`           VARCHAR(255) NOT NULL DEFAULT '',
  `token_hash`     VARCHAR(64) NOT NULL DEFAULT '',
  `status`         VARCHAR(24) NOT NULL DEFAULT 'active',
  `labels_json`    LONGTEXT NOT NULL,
  `last_seen_at`   BIGINT NOT NULL DEFAULT 0,
  `created_at`     BIGINT NOT NULL DEFAULT 0,
  `updated_at`     BIGINT NOT NULL DEFAULT 0,
  `revoked_at`     BIGINT NULL DEFAULT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_edge_dispatcher_id` (`dispatcher_id`),
  UNIQUE KEY `uk_edge_token_hash` (`token_hash`),
  KEY `idx_edge_group_status` (`group_id`, `status`, `revoked_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `deployments` (
  `id`                             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `deployment_id`                  VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`                       VARCHAR(128) NOT NULL DEFAULT '',
  `name`                           VARCHAR(255) NOT NULL DEFAULT '',
  `description`                    VARCHAR(1024) NOT NULL DEFAULT '',
  `created_by_subject_id`          VARCHAR(128) NOT NULL DEFAULT '',
  `created_by_attrs_json`          LONGTEXT NOT NULL,
  `session_params_json`            LONGTEXT NOT NULL,
  `initial_message_json`           LONGTEXT NOT NULL,
  `schedule_cron`                  VARCHAR(128) NOT NULL DEFAULT '',
  `schedule_timezone`              VARCHAR(64) NOT NULL DEFAULT 'UTC',
  `overlap_policy`                 VARCHAR(32) NOT NULL DEFAULT 'forbid',
  `max_lateness_seconds`           INT NOT NULL DEFAULT 600,
  `webhook_endpoint_id`            VARCHAR(64) NOT NULL DEFAULT '',
  `trigger_secret_encrypted_dek_b64` TEXT NOT NULL,
  `trigger_secret_ciphertext_b64`  TEXT NOT NULL,
  `enabled`                        TINYINT(1) NOT NULL DEFAULT 1,
  `status`                         VARCHAR(24) NOT NULL DEFAULT 'active',
  `paused_reason`                  VARCHAR(1024) NOT NULL DEFAULT '',
  `consecutive_402_count`          INT NOT NULL DEFAULT 0,
  `next_fire_at`                   BIGINT NULL DEFAULT NULL,
  `last_session_id`                VARCHAR(64) NOT NULL DEFAULT '',
  `last_run_id`                    VARCHAR(64) NOT NULL DEFAULT '',
  `last_run_status`                VARCHAR(24) NOT NULL DEFAULT '',
  `archived_at`                    BIGINT NULL DEFAULT NULL,
  `created_at`                     BIGINT NOT NULL DEFAULT 0,
  `updated_at`                     BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_deployment_id` (`deployment_id`),
  KEY `idx_next_fire` (`enabled`, `next_fire_at`),
  KEY `idx_dep_group_status` (`group_id`, `status`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `deployment_runs` (
  `id`                           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `run_id`                       VARCHAR(64) NOT NULL DEFAULT '',
  `deployment_id`                VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`                     VARCHAR(128) NOT NULL DEFAULT '',
  `fire_key`                     VARCHAR(191) NOT NULL DEFAULT '',
  `trigger_source`               VARCHAR(24) NOT NULL DEFAULT 'cron',
  `planned_at`                   BIGINT NOT NULL DEFAULT 0,
  `dispatch_after`               BIGINT NOT NULL DEFAULT 0,
  `deadline_at`                  BIGINT NOT NULL DEFAULT 0,
  `status`                       VARCHAR(24) NOT NULL DEFAULT 'pending',
  `attempt`                      INT NOT NULL DEFAULT 0,
  `claim_token`                  VARCHAR(64) NOT NULL DEFAULT '',
  `lease_until`                  BIGINT NULL DEFAULT NULL,
  `session_params_snapshot_json` LONGTEXT NOT NULL,
  `initial_message_snapshot_json` LONGTEXT NOT NULL,
  `overlap_policy_snapshot`      VARCHAR(32) NOT NULL DEFAULT 'forbid',
  `created_by_subject_id`        VARCHAR(128) NOT NULL DEFAULT '',
  `created_by_attrs_json`        LONGTEXT NOT NULL,
  `session_id`                   VARCHAR(64) NOT NULL DEFAULT '',
  `input_event_id`               VARCHAR(64) NOT NULL DEFAULT '',
  `channel_binding_id`           VARCHAR(64) NOT NULL DEFAULT '',
  `correlation_key`              VARCHAR(255) NOT NULL DEFAULT '',
  `reply_target_json`            LONGTEXT NOT NULL,
  `reply_status`                 VARCHAR(24) NOT NULL DEFAULT 'none',
  `error_code`                   VARCHAR(64) NOT NULL DEFAULT '',
  `error_message`                VARCHAR(1024) NOT NULL DEFAULT '',
  `skip_reason`                  VARCHAR(255) NOT NULL DEFAULT '',
  `started_at`                   BIGINT NULL DEFAULT NULL,
  `finished_at`                  BIGINT NULL DEFAULT NULL,
  `created_at`                   BIGINT NOT NULL DEFAULT 0,
  `updated_at`                   BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_run_id` (`run_id`),
  UNIQUE KEY `uk_dep_fire_key` (`deployment_id`, `fire_key`),
  KEY `idx_run_dispatch` (`status`, `dispatch_after`, `lease_until`),
  KEY `idx_run_dep_created` (`deployment_id`, `created_at`),
  KEY `idx_run_reply` (`reply_status`, `updated_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `channel_connections` (
  `id`                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `connection_id`         VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`              VARCHAR(128) NOT NULL DEFAULT '',
  `provider`              VARCHAR(32) NOT NULL DEFAULT 'webhook',
  `name`                  VARCHAR(255) NOT NULL DEFAULT '',
  `config_json`           LONGTEXT NOT NULL,
  `encrypted_dek_b64`     TEXT NOT NULL,
  `secret_ciphertext_b64` TEXT NOT NULL,
  `status`                VARCHAR(24) NOT NULL DEFAULT 'active',
  `created_by_subject_id` VARCHAR(128) NOT NULL DEFAULT '',
  `created_at`            BIGINT NOT NULL DEFAULT 0,
  `updated_at`            BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_ch_connection_id` (`connection_id`),
  KEY `idx_chc_group` (`group_id`, `status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `channel_bindings` (
  `id`                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `binding_id`            VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`              VARCHAR(128) NOT NULL DEFAULT '',
  `connection_id`         VARCHAR(64) NOT NULL DEFAULT '',
  `chat_id`               VARCHAR(255) NOT NULL DEFAULT '',
  `session_params_json`   LONGTEXT NOT NULL,
  `session_mode`          VARCHAR(24) NOT NULL DEFAULT 'reuse_session',
  `created_by_subject_id` VARCHAR(128) NOT NULL DEFAULT '',
  `created_by_attrs_json` LONGTEXT NOT NULL,
  `status`                VARCHAR(24) NOT NULL DEFAULT 'active',
  `created_at`            BIGINT NOT NULL DEFAULT 0,
  `updated_at`            BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_ch_binding_id` (`binding_id`),
  UNIQUE KEY `uk_conn_chat` (`connection_id`, `chat_id`),
  KEY `idx_chb_group` (`group_id`, `status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `channel_session_mappings` (
  `id`              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `group_id`        VARCHAR(128) NOT NULL DEFAULT '',
  `binding_id`      VARCHAR(64) NOT NULL DEFAULT '',
  `correlation_key` VARCHAR(255) NOT NULL DEFAULT '',
  `session_id`      VARCHAR(64) NOT NULL DEFAULT '',
  `last_reply_seq`  BIGINT NOT NULL DEFAULT 0,
  `created_at`      BIGINT NOT NULL DEFAULT 0,
  `updated_at`      BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_binding_corr` (`binding_id`, `correlation_key`),
  KEY `idx_csm_session` (`session_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 16. MCP OAuth PKCE States & Client Registrations & Vault Audit
CREATE TABLE IF NOT EXISTS `vault_oauth_states` (
  `id`                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `state_hash`              CHAR(64) NOT NULL DEFAULT '',
  `group_id`                VARCHAR(128) NOT NULL DEFAULT '',
  `vault_id`                VARCHAR(64) NOT NULL DEFAULT '',
  `server_origin`           VARCHAR(512) NOT NULL DEFAULT '',
  `mcp_server_url`          VARCHAR(1024) NOT NULL DEFAULT '',
  `client_id`               VARCHAR(255) NOT NULL DEFAULT '',
  `authorization_endpoint`  VARCHAR(1024) NOT NULL DEFAULT '',
  `token_endpoint`          VARCHAR(1024) NOT NULL DEFAULT '',
  `redirect_uri`            VARCHAR(1024) NOT NULL DEFAULT '',
  `scopes`                  VARCHAR(1024) NOT NULL DEFAULT '',
  `display_name`            VARCHAR(255) NOT NULL DEFAULT '',
  `encrypted_dek_b64`       TEXT NOT NULL,
  `verifier_ciphertext_b64` LONGTEXT NOT NULL,
  `used_at`                 BIGINT NULL DEFAULT NULL,
  `expires_at`              BIGINT NOT NULL DEFAULT 0,
  `created_at`              BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_vos_state_hash` (`state_hash`),
  KEY `idx_vos_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `vault_oauth_client_regs` (
  `id`                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `reg_id`                VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`              VARCHAR(128) NOT NULL DEFAULT '*',
  `server_origin`         VARCHAR(512) NOT NULL DEFAULT '',
  `client_id`             VARCHAR(255) NOT NULL DEFAULT '',
  `encrypted_dek_b64`     TEXT NOT NULL,
  `secret_ciphertext_b64` LONGTEXT NOT NULL,
  `redirect_uri`          VARCHAR(1024) NOT NULL DEFAULT '',
  `created_at`            BIGINT NOT NULL DEFAULT 0,
  `updated_at`            BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_vocr_reg_id` (`reg_id`),
  UNIQUE KEY `uk_vocr_origin_group` (`server_origin`(191), `group_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `agent_connects` (
  `id`          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `connect_id`  VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`    VARCHAR(128) NOT NULL DEFAULT '',
  `agent_id`    VARCHAR(64) NOT NULL DEFAULT '',
  `vault_id`    VARCHAR(64) NOT NULL DEFAULT '',
  `token_hash`  CHAR(64) NOT NULL DEFAULT '',
  `expires_at`  BIGINT NOT NULL DEFAULT 0,
  `used_at`     BIGINT NULL DEFAULT NULL,
  `created_at`  BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_ac_connect_id` (`connect_id`),
  UNIQUE KEY `uk_ac_token_hash` (`token_hash`),
  KEY `idx_ac_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `vault_audit` (
  `id`            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `audit_id`      VARCHAR(64) NOT NULL DEFAULT '',
  `group_id`      VARCHAR(128) NOT NULL DEFAULT '',
  `vault_id`      VARCHAR(64) NOT NULL DEFAULT '',
  `credential_id` VARCHAR(64) NOT NULL DEFAULT '',
  `session_id`    VARCHAR(64) NOT NULL DEFAULT '',
  `action`        VARCHAR(48) NOT NULL DEFAULT '',
  `status`        VARCHAR(24) NOT NULL DEFAULT 'ok',
  `detail`        VARCHAR(1024) NOT NULL DEFAULT '',
  `created_at`    BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_va_audit_id` (`audit_id`),
  KEY `idx_va_group_vault` (`group_id`, `vault_id`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `templates` (
  `template_id`    VARCHAR(64) NOT NULL,
  `group_id`       VARCHAR(128) NOT NULL,
  `name`           VARCHAR(128) NOT NULL,
  `latest_version` BIGINT NOT NULL DEFAULT 1,
  `published_at`   BIGINT NULL,
  `created_at`     BIGINT NOT NULL,
  `updated_at`     BIGINT NOT NULL,
  PRIMARY KEY (`template_id`),
  KEY `idx_templates_group` (`group_id`, `updated_at`),
  KEY `idx_templates_published` (`published_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS `template_versions` (
  `template_id` VARCHAR(64) NOT NULL,
  `version`     BIGINT NOT NULL,
  `body`        LONGTEXT NOT NULL,
  `created_at`  BIGINT NOT NULL,
  PRIMARY KEY (`template_id`, `version`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
