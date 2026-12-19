/** One installed harness build, from GET /v1/harnesses. */
export interface HarnessBuild {
  id: string;
  version: string;
  // The version an agent naming only the id runs with.
  default: boolean;
  status: 'available' | 'failed';
  reason?: string;
  protocol: number;
  capabilities: string[];
  model_protocols: string[];
  thinking: boolean;
}

export interface HarnessList {
  data: HarnessBuild[];
  // The harness of an agent that names none.
  default_harness: { id: string; version: string | null; status: 'available' | 'unavailable'; reason?: string } | null;
  // Administrators only: what kept the manifest or the default from naming a build.
  problems?: string[];
}

export interface BootstrapConfig {
  shell: 'standalone' | 'embedded';
  base_path: string;
  api_base: string;
  console_api_base: string;
  auth_mode: string;
  allow_signup: boolean;
  // True while no account exists yet.
  first_run?: boolean;
  authenticated?: boolean;
  brand: string;
  automations_enabled?: boolean;
  trace_ui_url?: string;
}

export interface UserInfo {
  user_id: string;
  email: string;
  group_id: string;
  session_ver: number;
}

export interface GroupInfo {
  group_id: string;
  group_name: string;
  role: string;
  status: string;
  created_at: number;
  updated_at: number;
}

export interface MeResponse {
  // Absent when signed in with a workspace's API key: a key has no account.
  user?: UserInfo;
  current_group_id: string;
  role: string;
  groups: GroupInfo[];
  // An administrator runs the installation: its cluster, models and workspaces.
  is_admin: boolean;
  // The administrators' own workspace; only an administrator is told.
  admin_group_id?: string;
}

// A workspace as the administrator's overview shows it: how much is in it, none of its content.
export interface WorkspaceSummary {
  group_id: string;
  group_name: string;
  created_at: number;
  agents: number;
  sessions: number;
  last_active_at: number;
  input_tokens: number;
  output_tokens: number;
  active_ms: number;
}

export interface GroupMember {
  group_id: string;
  user_id: string;
  email: string;
  role: string;
  status: string;
  created_at: number;
}

export interface APIKeyView {
  key_id: string;
  group_id: string;
  created_by: string;
  name: string;
  key_prefix: string;
  expires_at: number;
  revoked_at: number;
  created_at: number;
}

export interface APIKeyCreated {
  key_id: string;
  group_id: string;
  name: string;
  key_prefix: string;
  api_key: string;
  expires_at: number;
  created_at: number;
}

// A model's record, in the public catalog's names. A value nobody has stated is null.
export interface ModelInfo {
  name: string | null;
  description: string | null;
  family: string | null;
  release_date: string | null;
  knowledge: string | null;
  open_weights: boolean | null;
  status: string | null;
  modalities: { input: string[] | null; output: string[] | null } | null;
  attachment: boolean | null;
  tool_call: boolean | null;
  reasoning: boolean | null;
  reasoning_options: Array<{ type: string; values?: string[]; min?: number; max?: number }> | null;
  interleaved: unknown;
  structured_output: boolean | null;
  temperature: boolean | null;
  // In tokens.
  limit: { context: number | null; input: number | null; output: number | null } | null;
  // In USD per million tokens.
  cost: { input: number; output: number; cache_read: number | null; cache_write: number | null } | null;
  source?: Record<string, string>;
}

// What everyone sees of a model: enough to choose it by name, and its record.
export interface ModelName {
  model_alias: string;
  provider_type: 'anthropic-messages' | 'openai-completions';
  upstream_model: string;
  info?: ModelInfo;
}

// A model an endpoint lists, and one the catalog has.
export interface DiscoveredModel {
  id: string;
  catalog_model: string | null;
  info: ModelInfo;
}

export interface CatalogModel {
  id: string;
  name: string | null;
}

// The rest is the administrator's: where the model is and how it is called.
export interface ModelConfig extends ModelName {
  group_id: string;
  catalog_model: string | null;
  base_url: string;
  thinking_level: string;
  headers?: Record<string, string>;
  enabled: boolean;
  has_api_key: boolean;
  masked_api_key?: string;
  created_at: number;
  updated_at: number;
}

export interface ModelConfigInput {
  model_alias: string;
  provider_type: 'anthropic-messages' | 'openai-completions';
  upstream_model: string;
  base_url?: string;
  api_key?: string;
  thinking_level?: string;
  enabled?: boolean;
  // The values of the record to set, null to clear one.
  catalog_model?: string | null;
  info?: Record<string, unknown>;
}

export interface EnvironmentNetworking {
  type: 'unrestricted' | 'limited';
  allowed_hosts?: string[];
  allow_mcp_servers?: boolean;
  allow_package_managers?: boolean;
}

export interface EnvironmentPackages {
  apt?: string[];
  cargo?: string[];
  gem?: string[];
  go?: string[];
  npm?: string[];
  pip?: string[];
}

export interface EnvironmentResources {
  cpus?: number;
  memory_mib?: number;
}

export interface EnvironmentBuild {
  type: 'environment_build';
  id: string;
  environment_id: string;
  status: 'waiting' | 'building' | 'ready' | 'error';
  provider: string;
  build_spec?: Record<string, unknown>;
  provider_ref?: Record<string, unknown>;
  status_reason?: { message?: string; step?: string };
  // What the build found once it had installed the software.
  installed?: { os?: string; packages?: Array<{ manager: string; name: string; version: string }> };
  started_at?: string;
  finished_at?: string;
  created_at: string;
}

export interface EnvironmentBuildLogs {
  type: 'environment_build_logs';
  id: string;
  environment_id: string;
  status: string;
  status_reason?: { message?: string; step?: string };
  logs: string;
}

export interface WebhookEndpoint {
  type: 'webhook_endpoint';
  id: string;
  url: string;
  description: string;
  event_types: string[];
  status: 'enabled' | 'disabled';
  disabled_reason?: string;
  failing_since_ms?: number;
  secret?: string;
  created_at: string;
  updated_at: string;
}

export interface WebhookDelivery {
  id: string;
  event_type: string;
  endpoint_id: string;
  url: string;
  topic: string;
  status: string;
  attempts: number;
  next_retry_at: number;
  created_at: number;
}

export interface Environment {
  type: 'environment';
  id: string;
  name: string;
  description?: string;
  kind?: string;
  active_build_id?: string;
  latest_build_id?: string;
  config?: {
    type?: 'cloud' | 'self_hosted' | string;
    edge_pool?: string;
    from_image?: string;
    packages?: EnvironmentPackages;
    steps?: Array<{ type: string; args: string[] }>;
    setup?: string;
    resources?: EnvironmentResources;
    env?: Record<string, string>;
    networking?: EnvironmentNetworking;
  };
  networking: EnvironmentNetworking;
  metadata?: Record<string, unknown>;
  created_at: string;
  updated_at: string;
  archived_at: string | null;
}

export interface AgentToolConfig {
  name: string;
  enabled?: boolean;
  permission_policy?: { type: 'always_allow' | 'always_ask' };
  allowed_domains?: string[];
  blocked_domains?: string[];
  max_content_tokens?: number;
  url_sources?: Record<string, unknown>;
  user_location?: Record<string, unknown>;
}

export interface AgentMCPServerDef {
  type: 'url' | 'sse';
  name: string;
  url: string;
  timeout_ms?: number;
}

export interface AgentToolDef {
  type: string;
  name?: string;
  mcp_server_name?: string;
  description?: string;
  input_schema?: Record<string, unknown>;
  default_config?: {
    enabled?: boolean;
    permission_policy?: { type: 'always_allow' | 'always_ask' };
  };
  configs?: AgentToolConfig[];
}

export interface Agent {
  type: 'agent';
  id: string;
  version: number;
  name: string;
  description?: string;
  model: string | { id: string; speed?: string; effort?: string };
  fallback_model?: { id: string };
  harness?: { id: string; version?: string };
  system?: string;
  mcp_servers?: AgentMCPServerDef[];
  tools?: AgentToolDef[];
  skills?: AgentSkillRef[];
  /** The vaults every session of the agent gets. */
  vault_ids?: string[];
  /** What the agent needs from them. */
  credentials?: AgentCredentialNeed[];
  created_at: string;
  updated_at: string;
  archived_at: string | null;
}

export interface AgentCredentialNeed {
  name: string;
  secret?: boolean;
  allowed_hosts?: string[];
}

/** A link for entering the credentials an agent still needs. path is given once, when it is made. */
export interface AgentConnect {
  id: string;
  agent_id: string;
  vault_id: string;
  status: 'pending' | 'used' | 'expired';
  path?: string;
}

/** A working setup saved as one document. The fields after updated_at are the document. */
export interface Template {
  type: 'template';
  id: string;
  version: number;
  /** Published to the installation: every space lists, reads and uses it. */
  published: boolean;
  created_at: string;
  updated_at: string;
  name: string;
  description?: string;
  icon?: string;
  tags?: string[];
  examples?: string[];
  author?: string;
  agent?: {
    name: string;
    model: string | { id: string };
    credentials?: AgentCredentialNeed[];
  };
  environment?: { name: string; config?: Environment['config'] };
  skills?: Array<{ name: string; display_name?: string }>;
}

/** What using a template made in this space. */
export interface TemplateUsed {
  type: 'template_use';
  skills: Array<{ id: string; name: string; version: string; action: 'created' | 'reused' | 'new_version' }>;
  agent?: Agent;
  environment?: Environment;
  build: { id: string; status: string } | null;
}

export interface BudgetLimit {
  type: 'limit';
  max_list_cost?: { amount: string | number; currency: 'USD' };
  max_active_seconds?: number;
  max_tokens?: number;
}

export interface OutcomeEvaluation {
  type: 'outcome_evaluation';
  outcome_id: string;
  description: string;
  result: string;
  iteration: number;
  explanation: string | null;
  completed_at: string | null;
  rubric?: Record<string, unknown>;
  max_iterations?: number;
  usage?: {
    input_tokens?: number;
    output_tokens?: number;
    cache_creation_input_tokens?: number;
    cache_read_input_tokens?: number;
  };
  created_at?: string;
  updated_at?: string;
}

export interface SessionThread {
  id: string;
  type: 'session_thread';
  session_id: string;
  parent_thread_id: string | null;
  agent?: Record<string, unknown>;
  status: 'running' | 'idle' | 'rescheduling' | 'terminated';
  stats?: {
    active_seconds?: number;
    duration_seconds?: number;
    startup_seconds?: number;
  } | null;
  usage?: {
    active_seconds?: number;
    input_tokens?: number;
    output_tokens?: number;
    cache_creation_input_tokens?: number;
    cache_read_input_tokens?: number;
  } | null;
  workflow_run_id?: string | null;
  created_at: string;
  updated_at: string;
  archived_at: string | null;
}

export interface RuntimeSegment {
  id: string;
  type: 'runtime_segment';
  group_id: string;
  session_id: string;
  spec_tier: string;
  started_at: string;
  ended_at: string | null;
  last_heartbeat_at: string;
  active_ms: number;
  close_reason: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
}

export interface Session {
  type: 'session';
  id: string;
  parent_session_id?: string | null;
  agent?: Agent;
  environment_id: string;
  model_alias?: string;
  status: 'idle' | 'running' | 'terminated';
  title?: string | null;
  metadata?: Record<string, unknown>;
  resources?: SessionResource[];
  budget?: BudgetLimit | null;
  outcome_evaluations?: OutcomeEvaluation[];
  stats?: {
    active_seconds?: number;
    duration_seconds?: number;
  };
  vault_ids?: string[];
  // Token counts, and list_cost: what they cost at the model's price, null when it has none.
  usage?: Record<string, unknown> & { list_cost?: { amount: string; currency: string } | null };
  created_at: string;
  updated_at: string;
  archived_at: string | null;
}

export interface SessionEvent {
  id: string;
  type: string;
  processed_at?: string;
  content?: Array<{ type: string; text?: string; [k: string]: unknown }>;
  thinking?: string;
  name?: string;
  input?: Record<string, unknown>;
  tool_use_id?: string;
  mcp_tool_use_id?: string;
  custom_tool_use_id?: string;
  is_error?: boolean;
  evaluated_permission?: string;
  stop_reason?: {
    type: string;
    event_ids?: string[];
  };
  error?: {
    type?: string;
    message?: string;
    retry_status?: { type?: string };
  };
  /** session.model_switched: the model that failed, and the one the turn goes on with. */
  model?: { id?: string };
  fallback_model?: { id?: string };
  [k: string]: unknown;
}

export interface BannerAlert {
  status: number;
  type: string;
  message: string;
}

export class APIRequestError extends Error {
  status: number;
  errorType: string;

  constructor(status: number, errorType: string, message: string) {
    super(message);
    this.status = status;
    this.errorType = errorType;
  }
}

export interface AgentSkillRef {
  type: 'custom' | 'anthropic';
  skill_id: string;
  version?: string | null;
}

export interface SkillHead {
  id: string;
  type: 'skill';
  name?: string;
  display_name: string;
  latest_version_id: string;
  source: { type: string };
  created_at: string;
  updated_at: string;
}

export interface SkillVersion {
  id: string;
  type: 'skill_version';
  skill_id: string;
  name: string;
  description: string;
  created_at: string;
}

export interface FileMetadata {
  id: string;
  type: 'file';
  filename: string;
  mime_type: string;
  size_bytes: number;
  downloadable?: boolean;
  created_at: string;
  expires_at?: string | null;
  scope?: { type: string; id: string } | null;
}

export interface Vault {
  id: string;
  type: 'vault';
  display_name: string;
  metadata: Record<string, string>;
  archived_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface VaultCredential {
  id: string;
  type: 'vault_credential';
  vault_id: string;
  display_name?: string | null;
  auth: {
    type: 'static_bearer' | 'environment_variable' | 'mcp_oauth';
    mcp_server_url?: string;
    secret_name?: string;
    /** Set on a value that is no secret, which is shown as it is. */
    value?: string;
    networking?: { type: 'unrestricted' | 'limited'; allowed_hosts?: string[] };
    injection_location?: { header: boolean; body: boolean; bearer?: boolean };
    expires_at?: string | null;
    needs_reauth?: boolean;
    refresh_failures?: number;
    scopes?: string;
    refresh?: {
      client_id?: string;
      token_endpoint?: string;
    };
  };
  metadata: Record<string, string>;
  archived_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface SessionFileResource {
  id: string;
  type: 'file';
  file_id: string;
  mount_path: string;
  created_at: string;
  updated_at: string;
}

export interface SessionMemoryStoreResource {
  id: string;
  type: 'memory_store';
  memory_store_id: string;
  access: 'read_write' | 'read_only';
  name?: string;
  description?: string;
  instructions?: string;
  mount_path: string;
  created_at: string;
  updated_at: string;
}

export interface SessionGitHubRepoResource {
  id: string;
  type: 'github_repository';
  url: string;
  mount_path: string;
  checkout?: { type: string; name?: string; sha?: string };
  has_authorization?: boolean;
  created_at: string;
  updated_at: string;
}

export type SessionResource = SessionFileResource | SessionMemoryStoreResource | SessionGitHubRepoResource;

export interface MemoryStore {
  id: string;
  type: 'memory_store';
  name: string;
  description: string;
  metadata: Record<string, string>;
  archived_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface MemoryEntry {
  id: string;
  type: 'memory';
  memory_store_id: string;
  path: string;
  content: string | null;
  content_size_bytes: number;
  content_sha256: string;
  memory_version_id: string;
  created_at: string;
  updated_at: string;
}

export interface MemoryPrefix {
  type: 'memory_prefix';
  path: string;
}

export type MemoryListItem = MemoryEntry | MemoryPrefix;

export interface MemoryActor {
  type: 'session_actor' | 'api_actor' | 'user_actor' | 'service_account_actor';
  session_id?: string;
  api_key_id?: string;
  user_id?: string;
  service_account_id?: string;
}

export interface MemoryVersion {
  id: string;
  type: 'memory_version';
  memory_id: string;
  memory_store_id: string;
  operation: 'created' | 'modified' | 'deleted';
  path: string | null;
  content: string | null;
  content_size_bytes: number | null;
  content_sha256: string | null;
  created_by: MemoryActor;
  redacted_at: string | null;
  redacted_by: MemoryActor | null;
  created_at: string;
}

export interface EdgeDispatcher {
  id: string;
  type: 'edge_dispatcher';
  name: string;
  status: 'active' | 'revoked';
  labels?: Record<string, string>;
  token?: string;
  last_seen_at?: string | null;
  created_at: string;
  updated_at: string;
  revoked_at?: string | null;
}

export interface AutomationSessionParams {
  agent: string | { id: string; version?: number };
  environment_id: string;
  title?: string;
  [key: string]: unknown;
}

export interface AutomationInitialMessage {
  type: 'user.message';
  content: Array<{ type: string; text?: string; [key: string]: unknown }>;
}

export interface Automation {
  id: string;
  type: 'deployment';
  name: string;
  description?: string;
  created_by_subject_id: string;
  session_params: AutomationSessionParams;
  initial_message: AutomationInitialMessage;
  schedule_cron?: string;
  schedule_timezone: string;
  overlap_policy: 'forbid' | 'allow';
  max_lateness_seconds: number;
  webhook_endpoint_id?: string;
  trigger_enabled: boolean;
  trigger_secret?: string;
  enabled: boolean;
  status: 'active' | 'paused' | 'archived';
  paused_reason?: string;
  next_fire_at?: string | null;
  next_fire_times?: string[];
  last_session_id?: string;
  last_run_id?: string;
  last_run_status?: string;
  archived_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface AutomationRun {
  id: string;
  type: 'deployment_run';
  deployment_id: string;
  trigger_source: 'cron' | 'manual' | 'webhook' | 'channel';
  fire_key: string;
  planned_at: string;
  dispatch_after: string;
  status: 'pending' | 'dispatching' | 'succeeded' | 'failed' | 'skipped';
  attempt: number;
  session_id?: string;
  input_event_id?: string;
  reply_status?: string;
  error_code?: string;
  error_message?: string;
  skip_reason?: string;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface CreateAutomationInput {
  name: string;
  description?: string;
  session_params: AutomationSessionParams;
  initial_message: AutomationInitialMessage;
  schedule_cron?: string;
  schedule_timezone?: string;
  overlap_policy?: 'forbid' | 'allow';
  webhook_endpoint_id?: string;
  enable_trigger?: boolean;
}

export interface UpdateAutomationInput {
  name?: string;
  description?: string;
  session_params?: AutomationSessionParams;
  initial_message?: AutomationInitialMessage;
  schedule_cron?: string;
  schedule_timezone?: string;
  overlap_policy?: 'forbid' | 'allow';
  webhook_endpoint_id?: string;
  rotate_trigger?: boolean;
}

export interface VaultOAuthConnectResult {
  type: string;
  state: string;
  authorization_url: string;
  authorization_endpoint: string;
  token_endpoint: string;
  client_id: string;
  redirect_uri: string;
  expires_at: number;
}


export interface TraceSummary {
  total_duration_ms: number;
  critical_path_ms: number;
  turn_count: number;
  llm_calls: number;
  tool_calls: number;
  sandbox_calls: number;
  mcp_calls: number;
  child_threads: number;
  error_count: number;
  input_tokens: number;
  output_tokens: number;
}

export interface TraceTopologyNode {
  id: string;
  label: string;
  layer: string | number;
  count: number;
  total_ms: number;
  error_count: number;
  status: string;
}

export interface TraceTopologyEdge {
  from: string;
  to: string;
  protocol: string;
  count: number;
  avg_ms: number;
  error_count: number;
}

export interface TraceSpan {
  span_id: string;
  parent_span_id?: string;
  trace_id?: string;
  service: string;
  component: string;
  kind: string;
  name: string;
  thread_id: string;
  start_ms: number;
  end_ms: number;
  duration_ms: number;
  status: string;
  is_critical_path: boolean;
  model?: string;
  input_tokens?: number;
  output_tokens?: number;
  input_preview?: string;
  output_preview?: string;
  attributes?: Record<string, string>;
}

export interface SessionTrace {
  session_id: string;
  session_status: string;
  start_ms: number;
  end_ms: number;
  trace_ids: string[];
  trace_ui_url_template?: string;
  summary: TraceSummary;
  nodes: TraceTopologyNode[];
  edges: TraceTopologyEdge[];
  spans: TraceSpan[];
}

export interface ClusterInstance {
  id: string;
  role: 'control-plane' | 'runner' | 'dispatcher' | string;
  kind?: string;
  addr?: string;
  provider?: string;
  status: 'up' | 'down';
  load: number;
  last_heartbeat_ms: number;
}

export interface ClusterSandbox {
  session_id: string;
  generation: number;
  sandbox_id?: string;
  state: string;
  owner?: string;
  updated_at_ms: number;
}

export interface ClusterView {
  type: 'cluster';
  now_ms: number;
  stale_after_ms: number;
  store_status: 'up' | 'down';
  metrics_enabled: boolean;
  instances: ClusterInstance[];
  sandboxes: ClusterSandbox[];
}
