import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Environment, type EnvironmentBuild, type EnvironmentNetworking, type EnvironmentPackages } from '../../core/types';
import { t } from '../../core/i18n';
import { useSandbox } from '../../core/sandbox';
import { useAuth } from '../auth/AuthContext';

const BUILD_STATUS_LABEL: Record<string, string> = {
  waiting: t('waiting'),
  building: t('building'),
  ready: t('ready'),
  error: t('error'),
};

export const EnvironmentsPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [envs, setEnvs] = useState<Environment[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Environment | null>(null);
  // A user opens the form of an environment to read it: every field disabled, nothing to save.
  const viewing = canEdit ? null : editing;
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [envType, setEnvType] = useState<'cloud' | 'self_hosted'>('cloud');
  const [edgePool, setEdgePool] = useState('');
  const [netType, setNetType] = useState<'unrestricted' | 'limited'>('unrestricted');
  const sandbox = useSandbox();
  const noLimited = sandbox != null && !sandbox.limitedNetworking;
  const [allowMcpServers, setAllowMcpServers] = useState(false);
  const [allowedHostsText, setAllowedHostsText] = useState('');
  const [allowPkgManagers, setAllowPkgManagers] = useState(false);
  const [aptText, setAptText] = useState('');
  const [npmText, setNpmText] = useState('');
  const [pipText, setPipText] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');
  const [buildsModalEnv, setBuildsModalEnv] = useState<Environment | null>(null);
  const [builds, setBuilds] = useState<EnvironmentBuild[]>([]);
  const [selectedLogs, setSelectedLogs] = useState<{ buildId: string; status: string; logs: string } | null>(null);
  const [buildBusy, setBuildBusy] = useState(false);
  const [modalError, setModalError] = useState('');
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setEnvs([]);
    setError('');
    setModalOpen(false);
    setEditing(null);
    setBuildsModalEnv(null);
    setSelectedLogs(null);
    setSaving(false);
    setBuildBusy(false);
    setEnvType('cloud');
    setEdgePool('');
    setFormError('');
    setModalError('');
  }, [workspaceEpoch]);

  const load = useCallback(async (): Promise<Environment[]> => {
    const startEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listEnvironments(includeArchived);
      if (epochRef.current !== startEpoch) return [];
      const list = res.data || [];
      setEnvs(list);
      return list;
    } catch (err) {
      if (epochRef.current !== startEpoch) return [];
      setError(err instanceof APIRequestError ? err.message : t('Failed to load environments'));
      return [];
    } finally {
      if (epochRef.current === startEpoch) {
        setLoading(false);
      }
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const openCreate = () => {
    setEditing(null);
    setName('');
    setDescription('');
    setEnvType('cloud');
    setEdgePool('');
    setNetType('unrestricted');
    setAllowMcpServers(true);
    setAllowPkgManagers(false);
    setAllowedHostsText('');
    setAptText('');
    setNpmText('');
    setPipText('');
    setFormError('');
    setModalOpen(true);
  };

  const openEdit = (env: Environment) => {
    setEditing(env);
    setName(env.name);
    setDescription(env.description || '');
    setEnvType((env.config?.type || env.kind) === 'self_hosted' ? 'self_hosted' : 'cloud');
    setEdgePool(env.config?.edge_pool || '');
    const nw = env.networking || { type: 'limited' };
    const isUnr = nw.type === 'unrestricted';
    setNetType(isUnr ? 'unrestricted' : 'limited');
    setAllowMcpServers(isUnr ? nw.allow_mcp_servers !== false : nw.allow_mcp_servers === true);
    setAllowedHostsText((nw.allowed_hosts || []).join('\n'));
    setAllowPkgManagers(nw.allow_package_managers === true);
    const pkgs = env.config?.packages || {};
    setAptText((pkgs.apt || []).join(', '));
    setNpmText((pkgs.npm || []).join(', '));
    setPipText((pkgs.pip || []).join(', '));
    setFormError('');
    setModalOpen(true);
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    const startEpoch = epochRef.current;
    setSaving(true);
    setFormError('');
    try {
      const hosts = allowedHostsText
        .split(/[\n,]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const networking: EnvironmentNetworking =
        netType === 'unrestricted'
          ? { type: 'unrestricted', allow_mcp_servers: allowMcpServers, allow_package_managers: allowPkgManagers }
          : { type: 'limited', allowed_hosts: hosts, allow_mcp_servers: allowMcpServers, allow_package_managers: allowPkgManagers };
      const splitPkgs = (txt: string) => txt.split(/[\n,]/).map((s) => s.trim()).filter(Boolean);
      const apt = splitPkgs(aptText);
      const npm = splitPkgs(npmText);
      const pip = splitPkgs(pipText);
      const existingPkgs = editing?.config?.packages;
      const mergedPkgs: EnvironmentPackages = {
        ...(existingPkgs?.cargo?.length ? { cargo: existingPkgs.cargo } : {}),
        ...(existingPkgs?.gem?.length ? { gem: existingPkgs.gem } : {}),
        ...(existingPkgs?.go?.length ? { go: existingPkgs.go } : {}),
        ...(apt.length ? { apt } : {}),
        ...(npm.length ? { npm } : {}),
        ...(pip.length ? { pip } : {}),
      };
      const pkgs: EnvironmentPackages | undefined =
        Object.keys(mergedPkgs).length > 0 ? mergedPkgs : undefined;

      if (editing) {
        await api.updateEnvironment(editing.id, {
          name: name.trim(),
          description: description.trim(),
          envType,
          edge_pool: envType === 'self_hosted' ? edgePool.trim() : '',
          networking,
          packages: pkgs ?? null,
          baseConfig: editing.config as unknown as Record<string, unknown>,
        });
      } else {
        await api.createEnvironment({
          name: name.trim(),
          description: description.trim(),
          envType,
          edge_pool: envType === 'self_hosted' ? edgePool.trim() : undefined,
          networking,
          packages: pkgs,
        });
      }
      if (epochRef.current !== startEpoch) return;
      setModalOpen(false);
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save environment'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

  const archive = async (id: string) => {
    const startEpoch = epochRef.current;
    try {
      await api.archiveEnvironment(id);
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive environment'));
    }
  };

  const remove = async (id: string) => {
    const startEpoch = epochRef.current;
    try {
      await api.deleteEnvironment(id);
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete environment'));
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Environments')}</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              data-testid="env-include-archived"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            {t('Include archived')}
          </label>
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          {canEdit && (
            <button type="button" data-testid="btn-new-env" className="btn btn-primary" onClick={openCreate}>
              {t('New Environment')}
            </button>
          )}
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="environments-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('ID')}</th>
              <th>{t('Runtime')}</th>
              <th>{t('Networking')}</th>
              <th>{t('Status')}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={6} className="empty-state">{t('Loading...')}</td></tr>
            ) : envs.length === 0 ? (
              <tr><td colSpan={6} className="empty-state">{t('No environments yet.')}</td></tr>
            ) : (
              envs.map((env) => {
                const nw = env.networking || { type: 'limited' };
                const netDesc =
                  nw.type === 'unrestricted'
                    ? t('unrestricted')
                    : t('limited ({hosts})', { hosts: (nw.allowed_hosts || []).join(', ') || t('no hosts') });
                return (
                  <tr key={env.id} data-testid={`env-row-${env.name}`}>
                    <td>
                      {canEdit ? (
                        <div style={{ fontWeight: 600 }}>{env.name}</div>
                      ) : (
                        <button type="button" className="text-link" data-testid={`env-open-${env.name}`} onClick={() => openEdit(env)}>{env.name}</button>
                      )}
                      {env.description && <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>{env.description}</div>}
                    </td>
                    <td className="mono">{env.id}</td>
                    <td>
                      <span className={`pill ${(env.config?.type || env.kind) === 'self_hosted' ? 'pill-warn' : 'pill-success'}`}>
                        {(env.config?.type || env.kind) === 'self_hosted' ? t('self_hosted') : t('cloud')}
                      </span>
                      {(env.config?.type || env.kind) === 'self_hosted' && env.config?.edge_pool && (
                        <div className="mono" style={{ fontSize: 11, marginTop: 4 }}>{env.config.edge_pool}</div>
                      )}
                    </td>
                    <td className="mono">{netDesc}</td>
                    <td>
                      <span className={`pill ${env.archived_at ? 'pill-warn' : 'pill-success'}`}>
                        {env.archived_at ? t('archived') : t('active##in-use')}
                      </span>
                    </td>
                    <td>
                      <div className="row-gap">
                        <button
                          type="button"
                          data-testid={`btn-env-builds-${env.name}`}
                          className="btn btn-sm"
                          onClick={async () => {
                            const startEpoch = epochRef.current;
                            setBuilds([]);
                            setModalError('');
                            setBuildsModalEnv(env);
                            setSelectedLogs(null);
                            setBuildBusy(true);
                            try {
                              const res = await api.listEnvironmentBuilds(env.id);
                              if (epochRef.current === startEpoch) {
                                setBuilds(res.data || []);
                              }
                            } catch (err) {
                              if (epochRef.current === startEpoch) {
                                setModalError(err instanceof APIRequestError ? err.message : t('Failed to load builds'));
                              }
                            } finally {
                              if (epochRef.current === startEpoch) {
                                setBuildBusy(false);
                              }
                            }
                          }}
                        >
                          {t('Builds')}
                        </button>
                        {!env.archived_at && (
                          <>
                            {canEdit && (
                              <button type="button" data-testid={`btn-edit-env-${env.name}`} className="btn btn-sm" onClick={() => openEdit(env)}>
                                {t('Edit')}
                              </button>
                            )}
                            <button
                              type="button"
                              data-testid={`btn-archive-env-${env.name}`}
                              className="btn btn-sm"
                              onClick={() => void archive(env.id)}
                            >
                              {t('Archive')}
                            </button>
                          </>
                        )}
                        <button
                          type="button"
                          data-testid={`btn-delete-env-${env.name}`}
                          className="btn btn-sm btn-danger"
                          onClick={() => void remove(env.id)}
                        >
                          {t('Delete')}
                        </button>
                      </div>
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>

      {modalOpen && (canEdit || editing) && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={viewing ? viewing.name : editing ? t('Edit Environment') : t('New Environment')}>
            <div className="modal-header">
              <h2 className="modal-title">{viewing ? viewing.name : editing ? t('Edit {name}', { name: editing.name }) : t('New Environment')}</h2>
              <button type="button" className="btn btn-sm" disabled={saving} onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={viewing ? (e) => e.preventDefault() : submit}>
              <fieldset className="form-lock" disabled={!!viewing}>
                <div className="field">
                  <label htmlFor="env-name">{t('Name')}</label>
                  <input
                    id="env-name"
                    data-testid="env-name"
                    className="input"
                    required
                    value={name}
                    onChange={(e) => setName(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="env-desc">{t('Description')}</label>
                  <input
                    id="env-desc"
                    data-testid="env-desc"
                    className="input"
                    value={description}
                    onChange={(e) => setDescription(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="env-type">{t('Runtime')}</label>
                  <select
                    id="env-type"
                    data-testid="env-type"
                    className="select"
                    value={envType}
                    onChange={(e) => setEnvType(e.target.value as 'cloud' | 'self_hosted')}
                  >
                    <option value="cloud">{t('cloud (sandboxes run by this installation)')}</option>
                    <option value="self_hosted">{t('self_hosted (sandboxes run by an edge dispatcher)')}</option>
                  </select>
                </div>
                {envType === 'self_hosted' && (
                  <div className="field">
                    <label htmlFor="env-edge-pool">{t('Edge Pool (optional)')}</label>
                    <input
                      id="env-edge-pool"
                      data-testid="env-edge-pool"
                      className="input"
                      maxLength={128}
                      value={edgePool}
                      onChange={(e) => setEdgePool(e.target.value)}
                    />
                  </div>
                )}
                <div className="field">
                  <label htmlFor="env-net-type">{t('Networking')}</label>
                  <select
                    id="env-net-type"
                    data-testid="env-net-type"
                    className="select"
                    value={netType}
                    onChange={(e) => {
                      const next = e.target.value as 'unrestricted' | 'limited';
                      setNetType(next);
                      setAllowMcpServers(next === 'unrestricted');
                    }}
                  >
                    <option value="unrestricted">{t('unrestricted')}</option>
                    <option value="limited" disabled={noLimited && netType !== 'limited'}>{t('limited')}</option>
                  </select>
                  {noLimited && (!viewing || netType === 'limited') && (
                    <p className="field-note" data-testid="env-net-note">
                      {netType === 'limited'
                        ? t('Sessions in this environment will not start: {sandbox} sandboxes cannot restrict network access. Choose unrestricted, or run MicroSandbox.', { sandbox: sandbox.label })
                        : t('Limited is not available: {sandbox} sandboxes cannot restrict network access.', { sandbox: sandbox.label })}
                    </p>
                  )}
                </div>
                <div className="field">
                  <label className="check-row">
                    <input
                      type="checkbox"
                      data-testid="env-allow-mcp"
                      checked={allowMcpServers}
                      onChange={(e) => setAllowMcpServers(e.target.checked)}
                    />
                    {t('Allow remote MCP servers')}
                  </label>
                </div>
                {netType === 'limited' && (
                  <div className="field">
                    <label htmlFor="env-allowed-hosts">{t('Allowed Hosts (comma or newline separated)')}</label>
                    <textarea
                      id="env-allowed-hosts"
                      data-testid="env-allowed-hosts"
                      className="textarea mono"
                      placeholder="api.example.com&#10;*.github.com"
                      value={allowedHostsText}
                      onChange={(e) => setAllowedHostsText(e.target.value)}
                    />
                  </div>
                )}
                <div className="field">
                  <label className="check-row">
                    <input
                      type="checkbox"
                      data-testid="env-allow-pkg-managers"
                      checked={allowPkgManagers}
                      onChange={(e) => setAllowPkgManagers(e.target.checked)}
                    />
                    {t('Allow package managers at runtime')}
                  </label>
                </div>
                <div className="field">
                  <label>{t('Packages to preinstall (optional; starts a build in the background)')}</label>
                  <div className="row-gap" style={{ gap: 8 }}>
                    <input
                      data-testid="env-pkg-apt"
                      className="input mono"
                      placeholder="apt: jq, curl"
                      value={aptText}
                      onChange={(e) => setAptText(e.target.value)}
                    />
                    <input
                      data-testid="env-pkg-npm"
                      className="input mono"
                      placeholder="npm: tsx"
                      value={npmText}
                      onChange={(e) => setNpmText(e.target.value)}
                    />
                    <input
                      data-testid="env-pkg-pip"
                      className="input mono"
                      placeholder="pip: pandas"
                      value={pipText}
                      onChange={(e) => setPipText(e.target.value)}
                    />
                  </div>
                </div>
              </fieldset>
              {!viewing && (
                <div className="modal-footer">
                  <button type="button" className="btn" disabled={saving} onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                  <button type="submit" data-testid="env-submit" className="btn btn-primary" disabled={saving}>
                    {saving ? t('Saving...') : t('Save')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
      )}

      {buildsModalEnv && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Builds for {name}', { name: buildsModalEnv.name })}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Builds for {name}', { name: buildsModalEnv.name })}</h2>
              <div className="row-gap">
                {canEdit && <button
                  type="button"
                  data-testid="btn-trigger-env-build"
                  className="btn btn-sm btn-primary"
                  disabled={buildBusy}
                  onClick={async () => {
                    const startEpoch = epochRef.current;
                    const cfg = (buildsModalEnv.config || {}) as Record<string, unknown>;
                    const rawPkgs = (cfg.packages || {}) as EnvironmentPackages;
                    const hasPkgs = Boolean(['apt', 'cargo', 'gem', 'go', 'npm', 'pip'].some((k) => {
                      const arr = rawPkgs[k as keyof EnvironmentPackages];
                      return Array.isArray(arr) && arr.length > 0;
                    }));
                    const buildPayload: Record<string, unknown> = { force: true };
                    if (hasPkgs) buildPayload.packages = rawPkgs;
                    for (const k of ['from_image', 'from_template', 'dockerfile', 'steps', 'start_cmd', 'ready_cmd']) {
                      if (cfg[k] !== undefined && cfg[k] !== '' && !(Array.isArray(cfg[k]) && (cfg[k] as unknown[]).length === 0)) {
                        buildPayload[k] = cfg[k];
                      }
                    }
                    if (Object.keys(buildPayload).length === 1) {
                      setModalError(t('Environment has no packages, image/template, dockerfile, or build steps configured.'));
                      return;
                    }
                    setBuildBusy(true);
                    setModalError('');
                    try {
                      await api.triggerEnvironmentBuild(buildsModalEnv.id, buildPayload as { packages?: EnvironmentPackages; from_image?: string; force?: boolean });
                      if (epochRef.current !== startEpoch) return;
                      const res = await api.listEnvironmentBuilds(buildsModalEnv.id);
                      if (epochRef.current !== startEpoch) return;
                      setBuilds(res.data || []);
                      const updated = await load();
                      if (epochRef.current !== startEpoch) return;
                      const freshEnv = updated.find((item) => item.id === buildsModalEnv.id);
                      if (freshEnv) setBuildsModalEnv(freshEnv);
                    } catch (err) {
                      if (epochRef.current !== startEpoch) return;
                      setModalError(err instanceof APIRequestError ? err.message : t('Failed to trigger build'));
                    } finally {
                      if (epochRef.current === startEpoch) setBuildBusy(false);
                    }
                  }}
                >
                  {buildBusy ? t('Working...') : t('Trigger Build')}
                </button>}
                <button type="button" className="btn btn-sm" disabled={buildBusy} onClick={() => { setModalError(''); setBuildsModalEnv(null); }}>{t('Close')}</button>
              </div>
            </div>
            {modalError && <div data-testid="env-builds-modal-error" className="alert alert-error">{modalError}</div>}
            <div className="mono" style={{ fontSize: 12, marginBottom: 8 }}>
              {t('Active build: {id}', { id: buildsModalEnv.active_build_id || t('(none)') })}
            </div>
            <div style={{ overflowX: 'auto' }}>
              <table data-testid="env-builds-table">
                <thead>
                  <tr>
                    <th>{t('Build ID')}</th>
                    <th>{t('Status')}</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {builds.length === 0 ? (
                    <tr><td colSpan={3} className="empty-state">{t('No builds yet.')}</td></tr>
                  ) : (
                    builds.map((b) => (
                      <tr key={b.id}>
                        <td className="mono">{b.id}</td>
                        <td>
                          <span className={`pill ${b.status === 'ready' ? 'pill-success' : b.status === 'error' ? 'pill-warn' : ''}`}>
                            {BUILD_STATUS_LABEL[b.status] || b.status}
                          </span>
                        </td>
                        <td>
                          <button
                            type="button"
                            data-testid={`btn-build-logs-${b.id}`}
                            className="btn btn-sm"
                            onClick={async () => {
                              const startEpoch = epochRef.current;
                              setModalError('');
                              try {
                                const res = await api.getEnvironmentBuildLogs(buildsModalEnv.id, b.id);
                                if (epochRef.current !== startEpoch) return;
                                setSelectedLogs({ buildId: res.id, status: res.status, logs: res.logs });
                              } catch (err) {
                                if (epochRef.current !== startEpoch) return;
                                setModalError(err instanceof APIRequestError ? err.message : t('Failed to load build logs'));
                              }
                            }}
                          >
                            {t('View Logs')}
                          </button>
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
            {selectedLogs && (
              <pre data-testid="env-build-logs-pre" className="mono" style={{ marginTop: 12, padding: 10, background: 'var(--inset)', borderRadius: 6, maxHeight: 180, overflowY: 'auto', fontSize: 12 }}>
                {selectedLogs.logs || t('(empty logs)')}
              </pre>
            )}
          </div>
        </div>
      )}
    </div>
  );
};
