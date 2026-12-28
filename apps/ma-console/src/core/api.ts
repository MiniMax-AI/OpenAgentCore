import { ConsoleHTTPClient } from './http';
import type {
  Agent,
  AgentConnect,
  Automation,
  AutomationRun,
  CreateAutomationInput,
  UpdateAutomationInput,
  APIKeyCreated,
  APIKeyView,
  BootstrapConfig,
  EdgeDispatcher,
  Environment,
  EnvironmentBuild,
  EnvironmentBuildLogs,
  EnvironmentNetworking,
  EnvironmentPackages,
  EnvironmentResources,
  FileMetadata,
  GroupInfo,
  GroupMember,
  MeResponse,
  MemoryEntry,
  MemoryListItem,
  MemoryStore,
  MemoryVersion,
  CatalogModel,
  DiscoveredModel,
  ModelConfig,
  ModelConfigInput,
  Session,
  SessionEvent,
  SessionTrace,
  BudgetLimit,
  OutcomeEvaluation,
  RuntimeSegment,
  SessionThread,
  SkillHead,
  SkillVersion,
  Template,
  TemplateUsed,
  UserInfo,
  Vault,
  WebhookDelivery,
  WebhookEndpoint,
  VaultCredential,
  VaultOAuthConnectResult,
  ClusterView,
  HarnessList,
  WorkspaceSummary,
} from './types';

export class ConsoleAPI {
  private http: ConsoleHTTPClient;
  private cfg: BootstrapConfig;

  constructor(http: ConsoleHTTPClient, cfg: BootstrapConfig) {
    this.http = http;
    this.cfg = cfg;
  }

  private get cBase(): string {
    return this.cfg.console_api_base || '/v1/console';
  }

  private get aBase(): string {
    return this.cfg.api_base || '/v1';
  }

  // Console IAM
  signup(email: string, password: string): Promise<{ user: UserInfo; token: string }> {
    return this.http.request('POST', `${this.cBase}/signup`, { email, password });
  }

  login(email: string, password: string): Promise<{ user: UserInfo; token: string }> {
    return this.http.request('POST', `${this.cBase}/auth/login`, { email, password });
  }

  loginWithKey(apiKey: string): Promise<{ group_id: string }> {
    return this.http.request('POST', `${this.cBase}/auth/login`, { api_key: apiKey });
  }

  logout(): Promise<unknown> {
    return this.http.request('POST', `${this.cBase}/auth/logout`);
  }

  me(overrideGroupId?: string): Promise<MeResponse> {
    return this.http.request(
      'GET',
      `${this.cBase}/auth/me`,
      undefined,
      overrideGroupId ? { 'X-Group-Id': overrideGroupId } : undefined
    );
  }

  listWorkspaces(): Promise<{ data: WorkspaceSummary[] }> {
    return this.http.request('GET', `${this.cBase}/workspaces`);
  }

  // A new workspace comes with its first API key, which is all its user needs.
  createWorkspace(name: string): Promise<GroupInfo & { first_key: APIKeyCreated }> {
    return this.http.request('POST', `${this.cBase}/groups`, { name, with_key: true });
  }

  getSandbox(): Promise<{ online: boolean; provider: string; max_resources?: EnvironmentResources }> {
    return this.http.request('GET', `${this.cBase}/sandbox`);
  }

  listMembers(): Promise<{ data: GroupMember[] }> {
    return this.http.request('GET', `${this.cBase}/groups/${encodeURIComponent(this.http.groupId())}/members`);
  }

  addMember(email: string, role: 'admin' | 'member'): Promise<GroupMember> {
    return this.http.request('POST', `${this.cBase}/groups/${encodeURIComponent(this.http.groupId())}/members`, { email, role });
  }

  listAPIKeys(): Promise<{ data: APIKeyView[] }> {
    return this.http.request('GET', `${this.cBase}/api_keys`);
  }

  createAPIKey(name: string): Promise<APIKeyCreated> {
    return this.http.request('POST', `${this.cBase}/api_keys`, { name });
  }

  revokeAPIKey(keyId: string): Promise<{ revoked: boolean; key_id: string }> {
    return this.http.request('DELETE', `${this.cBase}/api_keys/${encodeURIComponent(keyId)}`);
  }

  // Model Configs. A user's list holds the usable models with their ModelName fields only.
  listModels(): Promise<{ data: ModelConfig[] }> {
    return this.http.request('GET', `${this.aBase}/model_configs`);
  }

  createModel(input: ModelConfigInput): Promise<ModelConfig> {
    return this.http.request('POST', `${this.aBase}/model_configs`, input);
  }

  updateModel(alias: string, input: Partial<ModelConfigInput>): Promise<ModelConfig> {
    return this.http.request('POST', `${this.aBase}/model_configs/${encodeURIComponent(alias)}`, input);
  }

  deleteModel(alias: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/model_configs/${encodeURIComponent(alias)}`);
  }

  // The models an endpoint lists, with what it and the catalog say of each.
  discoverModels(input: Pick<ModelConfigInput, 'provider_type' | 'base_url' | 'api_key'>): Promise<{ data: DiscoveredModel[]; reason?: string }> {
    return this.http.request('POST', `${this.aBase}/model_configs/discover`, input);
  }

  refreshModel(alias: string): Promise<ModelConfig> {
    return this.http.request('POST', `${this.aBase}/model_configs/${encodeURIComponent(alias)}/refresh`);
  }

  searchModelCatalog(q: string): Promise<{ data: CatalogModel[] }> {
    return this.http.request('GET', `${this.aBase}/model_catalog?q=${encodeURIComponent(q)}`);
  }

  // Environments
  listEnvironments(includeArchived = false, limit = 100): Promise<{ data: Environment[] }> {
    const q = includeArchived ? `?include_archived=true&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/environments${q}`);
  }

  createEnvironment(input: {
    name: string;
    description?: string;
    envType?: 'cloud' | 'self_hosted';
    edge_pool?: string;
    networking: EnvironmentNetworking;
    from_image?: string;
    packages?: EnvironmentPackages;
    setup?: string;
    resources?: EnvironmentResources;
    env?: Record<string, string>;
  }): Promise<Environment> {
    const resolvedType = input.envType || 'cloud';
    const trimmedPool = input.edge_pool?.trim();
    return this.http.request('POST', `${this.aBase}/environments`, {
      name: input.name,
      description: input.description || '',
      config: {
        type: resolvedType,
        ...(resolvedType === 'self_hosted' && trimmedPool ? { edge_pool: trimmedPool } : {}),
        networking: input.networking,
        ...(input.from_image ? { from_image: input.from_image } : {}),
        ...(input.packages ? { packages: input.packages } : {}),
        ...(input.setup?.trim() ? { setup: input.setup } : {}),
        ...(input.resources && Object.keys(input.resources).length > 0 ? { resources: input.resources } : {}),
        ...(input.env && Object.keys(input.env).length > 0 ? { env: input.env } : {}),
      },
    });
  }

  updateEnvironment(
    id: string,
    input: {
      name?: string;
      description?: string;
      envType?: 'cloud' | 'self_hosted';
      edge_pool?: string;
      networking?: EnvironmentNetworking;
      from_image?: string;
      packages?: EnvironmentPackages | null;
      setup?: string;
      resources?: EnvironmentResources;
      env?: Record<string, string>;
      baseConfig?: Record<string, unknown>;
    }
  ): Promise<Environment> {
    const hasConfigEdit =
      input.networking !== undefined ||
      input.from_image !== undefined ||
      input.packages !== undefined ||
      input.setup !== undefined ||
      input.resources !== undefined ||
      input.env !== undefined ||
      input.envType !== undefined ||
      input.edge_pool !== undefined;
    const resolvedType =
      input.envType || (input.baseConfig?.type as string | undefined) || 'cloud';
    const mergedConfig: Record<string, unknown> | undefined = hasConfigEdit
      ? {
          ...(input.baseConfig || {}),
          type: resolvedType,
          ...(input.networking ? { networking: input.networking } : {}),
          ...(input.packages ? { packages: input.packages } : {}),
        }
      : undefined;
    if (mergedConfig) {
      if (input.packages === null) {
        delete mergedConfig.packages;
      }
      if (input.from_image !== undefined) {
        if (input.from_image) {
          mergedConfig.from_image = input.from_image;
        } else {
          delete mergedConfig.from_image;
        }
      }
      if (input.setup !== undefined) {
        if (input.setup.trim()) {
          mergedConfig.setup = input.setup;
        } else {
          delete mergedConfig.setup;
        }
      }
      // What is left empty is taken out, so the config holds only what was set.
      for (const [key, value] of [['resources', input.resources], ['env', input.env]] as const) {
        if (value === undefined) continue;
        if (Object.keys(value).length > 0) {
          mergedConfig[key] = value;
        } else {
          delete mergedConfig[key];
        }
      }
      if (resolvedType === 'self_hosted') {
        if (input.edge_pool !== undefined) {
          const trimmedPool = input.edge_pool.trim();
          if (trimmedPool) {
            mergedConfig.edge_pool = trimmedPool;
          } else {
            delete mergedConfig.edge_pool;
          }
        }
      } else {
        delete mergedConfig.edge_pool;
      }
    }
    return this.http.request('POST', `${this.aBase}/environments/${encodeURIComponent(id)}`, {
      name: input.name,
      description: input.description,
      config: mergedConfig,
    });
  }

  listEnvironmentBuilds(envId: string, limit = 20): Promise<{ data: EnvironmentBuild[] }> {
    return this.http.request('GET', `${this.aBase}/environments/${encodeURIComponent(envId)}/builds?limit=${limit}`);
  }

  // A build is of the environment as it is saved, so it sends nothing.
  getEnvironmentBuild(envId: string, buildId: string): Promise<EnvironmentBuild> {
    return this.http.request('GET', `${this.aBase}/environments/${encodeURIComponent(envId)}/builds/${encodeURIComponent(buildId)}`);
  }

  buildEnvironment(envId: string): Promise<EnvironmentBuild> {
    return this.http.request('POST', `${this.aBase}/environments/${encodeURIComponent(envId)}/builds`);
  }

  activateEnvironmentBuild(envId: string, buildId: string): Promise<Environment> {
    return this.http.request(
      'POST',
      `${this.aBase}/environments/${encodeURIComponent(envId)}/builds/${encodeURIComponent(buildId)}/activate`
    );
  }

  getEnvironmentBuildLogs(envId: string, buildId: string): Promise<EnvironmentBuildLogs> {
    return this.http.request(
      'GET',
      `${this.aBase}/environments/${encodeURIComponent(envId)}/builds/${encodeURIComponent(buildId)}/logs`
    );
  }

  // Webhook Endpoints & Outbox Deliveries
  listWebhookEndpoints(limit = 50): Promise<{ data: WebhookEndpoint[] }> {
    return this.http.request('GET', `${this.aBase}/webhook_endpoints?limit=${limit}`);
  }

  createWebhookEndpoint(input: {
    url: string;
    description?: string;
    event_types?: string[];
  }): Promise<WebhookEndpoint> {
    return this.http.request('POST', `${this.aBase}/webhook_endpoints`, input);
  }

  updateWebhookEndpoint(
    id: string,
    input: { url?: string; description?: string; event_types?: string[]; status?: 'enabled' | 'disabled' }
  ): Promise<WebhookEndpoint> {
    return this.http.request('PATCH', `${this.aBase}/webhook_endpoints/${encodeURIComponent(id)}`, input);
  }

  deleteWebhookEndpoint(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/webhook_endpoints/${encodeURIComponent(id)}`);
  }

  listWebhookDeliveries(limit = 50): Promise<{ data: WebhookDelivery[] }> {
    return this.http.request('GET', `${this.aBase}/webhooks?limit=${limit}`);
  }

  archiveEnvironment(id: string): Promise<Environment> {
    return this.http.request('POST', `${this.aBase}/environments/${encodeURIComponent(id)}/archive`);
  }

  deleteEnvironment(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/environments/${encodeURIComponent(id)}`);
  }

  getEnvironment(id: string): Promise<Environment> {
    return this.http.request('GET', `${this.aBase}/environments/${encodeURIComponent(id)}`);
  }

  // Agents
  listAgents(includeArchived = false, limit = 100): Promise<{ data: Agent[] }> {
    const q = includeArchived ? `?include_archived=true&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/agents${q}`);
  }

  createAgent(input: Record<string, unknown>): Promise<Agent> {
    return this.http.request('POST', `${this.aBase}/agents`, input);
  }

  getAgent(id: string): Promise<Agent> {
    return this.http.request('GET', `${this.aBase}/agents/${encodeURIComponent(id)}`);
  }

  // Every version of an agent, the newest first.
  listAgentVersions(id: string, limit = 100): Promise<{ data: Agent[] }> {
    return this.http.request('GET', `${this.aBase}/agents/${encodeURIComponent(id)}/versions?limit=${limit}`);
  }

  updateAgent(id: string, input: Record<string, unknown>): Promise<Agent> {
    return this.http.request('POST', `${this.aBase}/agents/${encodeURIComponent(id)}`, input);
  }

  archiveAgent(id: string): Promise<Agent> {
    return this.http.request('POST', `${this.aBase}/agents/${encodeURIComponent(id)}/archive`);
  }

  createAgentConnect(id: string): Promise<AgentConnect> {
    return this.http.request('POST', `${this.aBase}/agents/${encodeURIComponent(id)}/connect`);
  }

  getAgentConnect(id: string, connectId: string): Promise<AgentConnect> {
    return this.http.request('GET', `${this.aBase}/agents/${encodeURIComponent(id)}/connect/${encodeURIComponent(connectId)}`);
  }

  // Templates: this space's own and the published ones.
  listTemplates(limit = 100): Promise<{ data: Template[] }> {
    return this.http.request('GET', `${this.aBase}/templates?limit=${limit}`);
  }

  getTemplate(id: string): Promise<Template> {
    return this.http.request('GET', `${this.aBase}/templates/${encodeURIComponent(id)}`);
  }

  // A whole document, or agent_id and environment_id to save what the space has.
  createTemplate(input: Record<string, unknown>): Promise<Template> {
    return this.http.request('POST', `${this.aBase}/templates`, input);
  }

  deleteTemplate(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/templates/${encodeURIComponent(id)}`);
  }

  useTemplate(id: string, input: { name?: string; model?: string }): Promise<TemplateUsed> {
    return this.http.request('POST', `${this.aBase}/templates/${encodeURIComponent(id)}/use`, input);
  }

  publishTemplate(id: string, published: boolean): Promise<Template> {
    return this.http.request('POST', `${this.aBase}/templates/${encodeURIComponent(id)}/${published ? 'publish' : 'unpublish'}`);
  }

  // Sessions & Events
  listSessions(includeArchived = false, parentSessionId?: string, limit?: number): Promise<{ data: Session[] }> {
    const params = new URLSearchParams();
    if (includeArchived) params.set('include_archived', 'true');
    if (parentSessionId && parentSessionId.trim()) params.set('parent_session_id', parentSessionId.trim());
    if (limit && limit > 0) params.set('limit', String(limit));
    const qs = params.toString();
    return this.http.request('GET', `${this.aBase}/sessions${qs ? `?${qs}` : ''}`);
  }

  getSession(id: string): Promise<Session> {
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(id)}`);
  }

  createSession(input: {
    agent: { id: string; version?: number } | string;
    environment_id: string;
    parent_session_id?: string;
    model_alias?: string;
    title?: string;
    budget?: BudgetLimit;
    initial_events?: Array<Record<string, unknown>>;
    resources?: Array<
      | { type: 'file'; file_id: string; mount_path?: string }
      | { type: 'memory_store'; memory_store_id: string; access: 'read_write' | 'read_only'; instructions?: string }
      | {
          type: 'github_repository';
          url: string;
          mount_path?: string;
          checkout?: { type: 'branch' | 'commit'; name?: string; sha?: string };
          authorization_token?: string;
        }
    >;
    vault_ids?: string[];
  }): Promise<Session> {
    return this.http.request('POST', `${this.aBase}/sessions`, input);
  }

  updateSession(id: string, input: { title?: string; metadata?: Record<string, string>; budget?: BudgetLimit | null }): Promise<Session> {
    return this.http.request('POST', `${this.aBase}/sessions/${encodeURIComponent(id)}`, input);
  }

  listSessionThreads(sessionId: string): Promise<{ data: SessionThread[] }> {
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(sessionId)}/threads`);
  }

  archiveSessionThread(sessionId: string, threadId: string): Promise<SessionThread> {
    return this.http.request('POST', `${this.aBase}/sessions/${encodeURIComponent(sessionId)}/threads/${encodeURIComponent(threadId)}/archive`);
  }

  listThreadEvents(sessionId: string, threadId: string, limit = 200): Promise<{ data: SessionEvent[] }> {
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(sessionId)}/threads/${encodeURIComponent(threadId)}/events?limit=${limit}&order=asc`);
  }

  listSessionOutcomes(sessionId: string): Promise<{ data: OutcomeEvaluation[] }> {
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(sessionId)}/outcomes`);
  }

  listHarnesses(): Promise<HarnessList> {
    return this.http.request('GET', `${this.aBase}/harnesses`);
  }

  getCluster(): Promise<ClusterView> {
    return this.http.request('GET', `${this.aBase}/cluster`);
  }

  getSessionTrace(sessionId: string): Promise<SessionTrace> {
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(sessionId)}/trace`);
  }

  listUsageSegments(opts?: { session_id?: string; limit?: number; page?: string }): Promise<{ data: RuntimeSegment[]; has_more: boolean; next_page: string | null; total_active_ms: number }> {
    const params = new URLSearchParams();
    if (opts?.session_id?.trim()) params.set('session_id', opts.session_id.trim());
    if (opts?.limit) params.set('limit', String(opts.limit));
    if (opts?.page) params.set('page', opts.page);
    const qs = params.toString();
    return this.http.request('GET', `${this.aBase}/usage/segments${qs ? `?${qs}` : ''}`);
  }

  archiveSession(id: string): Promise<Session> {
    return this.http.request('POST', `${this.aBase}/sessions/${encodeURIComponent(id)}/archive`);
  }

  deleteSession(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/sessions/${encodeURIComponent(id)}`);
  }

  listSessionEvents(id: string, limit = 500, page?: string): Promise<{ data: SessionEvent[]; next_page?: string | null }> {
    const pq = page ? `&page=${encodeURIComponent(page)}` : '';
    return this.http.request('GET', `${this.aBase}/sessions/${encodeURIComponent(id)}/events?limit=${limit}&order=asc${pq}`);
  }

  sendSessionEvents(id: string, events: Array<Record<string, unknown>>): Promise<{ data: SessionEvent[] }> {
    return this.http.request('POST', `${this.aBase}/sessions/${encodeURIComponent(id)}/events`, { events });
  }

  // Skills & Versions
  listSkills(source?: string, limit = 100): Promise<{ data: SkillHead[] }> {
    const q = source ? `?source=${encodeURIComponent(source)}&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/skills${q}`);
  }

  createSkill(files: Array<{ relPath: string; blob: Blob }>, displayName?: string): Promise<SkillHead> {
    const fd = new FormData();
    if (displayName && displayName.trim()) fd.append('display_name', displayName.trim());
    for (const f of files) {
      fd.append('files[]', f.blob, f.relPath);
    }
    return this.http.requestFormData('POST', `${this.aBase}/skills`, fd);
  }

  deleteSkill(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/skills/${encodeURIComponent(id)}`);
  }

  getSkill(id: string): Promise<SkillHead> {
    return this.http.request('GET', `${this.aBase}/skills/${encodeURIComponent(id)}`);
  }

  listSkillVersions(skillId: string): Promise<{ data: SkillVersion[] }> {
    return this.http.request('GET', `${this.aBase}/skills/${encodeURIComponent(skillId)}/versions`);
  }

  createSkillVersion(skillId: string, files: Array<{ relPath: string; blob: Blob }>): Promise<SkillVersion> {
    const fd = new FormData();
    for (const f of files) {
      fd.append('files[]', f.blob, f.relPath);
    }
    return this.http.requestFormData('POST', `${this.aBase}/skills/${encodeURIComponent(skillId)}/versions`, fd);
  }

  deleteSkillVersion(skillId: string, version: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/skills/${encodeURIComponent(skillId)}/versions/${encodeURIComponent(version)}`);
  }

  downloadSkillVersionZip(skillId: string, version: string): Promise<Blob> {
    return this.http.downloadBlob(`${this.aBase}/skills/${encodeURIComponent(skillId)}/versions/${encodeURIComponent(version)}/content`);
  }

  // Files
  listFiles(scopeId?: string, limit = 100): Promise<{ data: FileMetadata[] }> {
    const q = scopeId ? `?scope_id=${encodeURIComponent(scopeId)}&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/files${q}`);
  }

  uploadFile(file: File, expiresInSeconds?: number): Promise<FileMetadata> {
    const fd = new FormData();
    fd.append('file', file, file.name);
    if (expiresInSeconds && expiresInSeconds > 0) {
      fd.append('expires_in_seconds', String(expiresInSeconds));
    }
    return this.http.requestFormData('POST', `${this.aBase}/files`, fd);
  }

  downloadFile(fileId: string): Promise<Blob> {
    return this.http.downloadBlob(`${this.aBase}/files/${encodeURIComponent(fileId)}/content`);
  }

  deleteFile(fileId: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/files/${encodeURIComponent(fileId)}`);
  }

  // Vaults & Credentials
  listVaults(includeArchived = false, limit = 100): Promise<{ data: Vault[] }> {
    const q = includeArchived ? `?include_archived=true&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/vaults${q}`);
  }

  createVault(input: { display_name: string; metadata?: Record<string, string> }): Promise<Vault> {
    return this.http.request('POST', `${this.aBase}/vaults`, input);
  }

  archiveVault(id: string): Promise<Vault> {
    return this.http.request('POST', `${this.aBase}/vaults/${encodeURIComponent(id)}/archive`);
  }

  deleteVault(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/vaults/${encodeURIComponent(id)}`);
  }

  getVault(id: string): Promise<Vault> {
    return this.http.request('GET', `${this.aBase}/vaults/${encodeURIComponent(id)}`);
  }

  getVaultCredential(vaultId: string, credId: string): Promise<VaultCredential> {
    return this.http.request('GET', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials/${encodeURIComponent(credId)}`);
  }

  listVaultCredentials(vaultId: string, includeArchived = false): Promise<{ data: VaultCredential[] }> {
    const q = includeArchived ? '?include_archived=true' : '';
    return this.http.request('GET', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials${q}`);
  }

  createVaultCredential(vaultId: string, input: {
    display_name?: string;
    metadata?: Record<string, string>;
    auth: Record<string, unknown>;
  }): Promise<VaultCredential> {
    return this.http.request('POST', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials`, input);
  }

  archiveVaultCredential(vaultId: string, credId: string): Promise<VaultCredential> {
    return this.http.request('POST', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials/${encodeURIComponent(credId)}/archive`);
  }

  deleteVaultCredential(vaultId: string, credId: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials/${encodeURIComponent(credId)}`);
  }

  connectVaultOAuth(vaultId: string, input: {
    mcp_server_url: string;
    redirect_uri?: string;
    client_id?: string;
    scopes?: string;
    display_name?: string;
  }): Promise<VaultOAuthConnectResult> {
    return this.http.request('POST', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials/oauth/connect`, input);
  }

  refreshVaultCredential(vaultId: string, credId: string): Promise<VaultCredential> {
    return this.http.request('POST', `${this.aBase}/vaults/${encodeURIComponent(vaultId)}/credentials/${encodeURIComponent(credId)}/refresh`, {});
  }

  // Memory Stores & Versions
  listMemoryStores(includeArchived = false, limit = 100): Promise<{ data: MemoryStore[] }> {
    const q = includeArchived ? `?include_archived=true&limit=${limit}` : `?limit=${limit}`;
    return this.http.request('GET', `${this.aBase}/memory_stores${q}`);
  }

  createMemoryStore(input: { name: string; description?: string; metadata?: Record<string, string> }): Promise<MemoryStore> {
    return this.http.request('POST', `${this.aBase}/memory_stores`, input);
  }

  getMemoryStore(id: string): Promise<MemoryStore> {
    return this.http.request('GET', `${this.aBase}/memory_stores/${encodeURIComponent(id)}`);
  }

  updateMemoryStore(
    id: string,
    input: { name?: string; description?: string; metadata?: Record<string, string | null> },
  ): Promise<MemoryStore> {
    return this.http.request('POST', `${this.aBase}/memory_stores/${encodeURIComponent(id)}`, input);
  }

  archiveMemoryStore(id: string): Promise<MemoryStore> {
    return this.http.request('POST', `${this.aBase}/memory_stores/${encodeURIComponent(id)}/archive`);
  }

  deleteMemoryStore(id: string): Promise<unknown> {
    return this.http.request('DELETE', `${this.aBase}/memory_stores/${encodeURIComponent(id)}`);
  }

  listMemories(
    storeId: string,
    opts?: { view?: 'basic' | 'full'; path_prefix?: string; depth?: number; page?: string; limit?: number },
  ): Promise<{ data: MemoryListItem[]; next_page?: string | null }> {
    const params = new URLSearchParams();
    if (opts?.view) params.set('view', opts.view);
    if (opts?.path_prefix) params.set('path_prefix', opts.path_prefix);
    if (opts?.depth !== undefined) params.set('depth', String(opts.depth));
    if (opts?.page) params.set('page', opts.page);
    params.set('limit', String(opts?.limit ?? 100));
    return this.http.request('GET', `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memories?${params.toString()}`);
  }

  createMemory(storeId: string, input: { path: string; content: string }): Promise<MemoryEntry> {
    return this.http.request('POST', `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memories?view=full`, input);
  }

  updateMemory(
    storeId: string,
    memId: string,
    input: { path?: string; content?: string; precondition?: { type: 'content_sha256'; content_sha256?: string } },
  ): Promise<MemoryEntry> {
    return this.http.request(
      'POST',
      `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memories/${encodeURIComponent(memId)}?view=full`,
      input,
    );
  }

  deleteMemory(storeId: string, memId: string, expectedSha256?: string): Promise<unknown> {
    const q = expectedSha256 ? `?expected_content_sha256=${encodeURIComponent(expectedSha256)}` : '';
    return this.http.request(
      'DELETE',
      `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memories/${encodeURIComponent(memId)}${q}`,
    );
  }

  listMemoryVersions(
    storeId: string,
    opts?: { memory_id?: string; view?: 'basic' | 'full'; page?: string; limit?: number },
  ): Promise<{ data: MemoryVersion[]; next_page?: string | null }> {
    const params = new URLSearchParams();
    if (opts?.memory_id) params.set('memory_id', opts.memory_id);
    if (opts?.view) params.set('view', opts.view);
    if (opts?.page) params.set('page', opts.page);
    params.set('limit', String(opts?.limit ?? 100));
    return this.http.request(
      'GET',
      `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memory_versions?${params.toString()}`,
    );
  }

  redactMemoryVersion(storeId: string, versionId: string): Promise<MemoryVersion> {
    return this.http.request(
      'POST',
      `${this.aBase}/memory_stores/${encodeURIComponent(storeId)}/memory_versions/${encodeURIComponent(versionId)}/redact`,
    );
  }

  // rpc_addr and worker_addr are where the server's two RPC listeners are bound.
  listEdgeDispatchers(): Promise<{ data: EdgeDispatcher[]; rpc_addr: string; worker_addr: string }> {
    return this.http.request('GET', `${this.aBase}/edge_dispatchers`);
  }

  createEdgeDispatcher(input: { name: string; labels?: Record<string, string> }): Promise<EdgeDispatcher> {
    return this.http.request('POST', `${this.aBase}/edge_dispatchers`, input);
  }

  revokeEdgeDispatcher(id: string): Promise<EdgeDispatcher> {
    return this.http.request('DELETE', `${this.aBase}/edge_dispatchers/${encodeURIComponent(id)}`);
  }

  listAutomations(includeArchived = false): Promise<{ data: Automation[] }> {
    const q = includeArchived ? '?include_archived=true' : '';
    return this.http.request('GET', `${this.aBase}/automations${q}`);
  }

  createAutomation(input: CreateAutomationInput): Promise<Automation> {
    return this.http.request('POST', `${this.aBase}/automations`, input);
  }

  getAutomation(id: string): Promise<Automation> {
    return this.http.request('GET', `${this.aBase}/automations/${encodeURIComponent(id)}`);
  }

  updateAutomation(id: string, input: UpdateAutomationInput): Promise<Automation> {
    return this.http.request('PATCH', `${this.aBase}/automations/${encodeURIComponent(id)}`, input);
  }

  pauseAutomation(id: string, reason?: string): Promise<Automation> {
    return this.http.request('POST', `${this.aBase}/automations/${encodeURIComponent(id)}/pause`, reason ? { reason } : {});
  }

  unpauseAutomation(id: string): Promise<Automation> {
    return this.http.request('POST', `${this.aBase}/automations/${encodeURIComponent(id)}/resume`, {});
  }

  archiveAutomation(id: string): Promise<Automation> {
    return this.http.request('POST', `${this.aBase}/automations/${encodeURIComponent(id)}/archive`, {});
  }

  triggerAutomationRun(id: string): Promise<AutomationRun> {
    return this.http.request('POST', `${this.aBase}/automations/${encodeURIComponent(id)}/run`, {});
  }

  listAutomationRuns(id: string, limit = 50): Promise<{ data: AutomationRun[] }> {
    return this.http.request('GET', `${this.aBase}/automations/${encodeURIComponent(id)}/runs?limit=${limit}`);
  }

  previewAutomationSchedule(schedule_cron: string, schedule_timezone?: string): Promise<{ next_fire_times: string[] }> {
    return this.http.request('POST', `${this.aBase}/automations/preview-schedule`, {
      schedule_cron,
      schedule_timezone: schedule_timezone || 'UTC',
    });
  }
}
