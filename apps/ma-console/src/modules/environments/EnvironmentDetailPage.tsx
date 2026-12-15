import React, { useState } from 'react';
import { APIRequestError, type EnvironmentBuild, type EnvironmentPackages } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { IdChip, ListBody, PageHead, Pair, Pairs, Panel, RowActions, Tabs } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

const BUILD_STATUS_LABEL: Record<string, string> = {
  waiting: t('waiting'),
  building: t('building'),
  ready: t('ready'),
  error: t('error'),
};
const MANAGERS = ['apt', 'cargo', 'gem', 'go', 'npm', 'pip'] as const;

/** One environment: what it is set to, its builds, and the object as the API returns it. */
export const EnvironmentDetailPage: React.FC<{ envId: string; builds?: boolean; navigate: (subpath: string, replace?: boolean) => void }> = ({ envId, builds: openOnBuilds, navigate }) => {
  const { api, canEdit } = useAuth();
  const [tab, setTab] = useState<'overview' | 'builds' | 'json'>(openOnBuilds ? 'builds' : 'overview');
  const [actionError, setActionError] = useState('');
  const [buildBusy, setBuildBusy] = useState(false);
  const [selectedLogs, setSelectedLogs] = useState<{ buildId: string; status: string; logs: string } | null>(null);
  useLeaveOnSpaceChange(navigate, '/environments');

  const { data, error, reload } = useLoad(
    async () => {
      const [env, builds] = await Promise.all([api.getEnvironment(envId), api.listEnvironmentBuilds(envId)]);
      return { env, builds: (builds.data || []) as EnvironmentBuild[] };
    },
    t('Failed to load environments'),
    [api, envId],
  );

  if (!data) {
    return (
      <div>
        <PageHead title={t('Environments')} onBack={() => navigate('/environments')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { env, builds } = data;
  const selfHosted = (env.config?.type || env.kind) === 'self_hosted';
  const nw = env.networking || { type: 'limited' };
  const pkgs = (env.config?.packages || {}) as EnvironmentPackages;
  const managers = MANAGERS.filter((m) => (pkgs[m] || []).length > 0);

  const archive = async () => {
    setActionError('');
    try {
      await api.archiveEnvironment(env.id);
      await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to archive environment'));
    }
  };

  const remove = async () => {
    setActionError('');
    try {
      await api.deleteEnvironment(env.id);
      navigate('/environments');
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to delete environment'));
    }
  };

  const triggerBuild = async () => {
    const cfg = (env.config || {}) as Record<string, unknown>;
    const hasPkgs = managers.length > 0;
    const buildPayload: Record<string, unknown> = { force: true };
    if (hasPkgs) buildPayload.packages = pkgs;
    for (const k of ['from_image', 'from_template', 'dockerfile', 'steps', 'start_cmd', 'ready_cmd']) {
      if (cfg[k] !== undefined && cfg[k] !== '' && !(Array.isArray(cfg[k]) && (cfg[k] as unknown[]).length === 0)) {
        buildPayload[k] = cfg[k];
      }
    }
    if (Object.keys(buildPayload).length === 1) {
      setActionError(t('Environment has no packages, image/template, dockerfile, or build steps configured.'));
      return;
    }
    setBuildBusy(true);
    setActionError('');
    try {
      await api.triggerEnvironmentBuild(env.id, buildPayload as { packages?: EnvironmentPackages; from_image?: string; force?: boolean });
      await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to trigger build'));
    } finally {
      setBuildBusy(false);
    }
  };

  const showLogs = async (buildId: string) => {
    setActionError('');
    try {
      const res = await api.getEnvironmentBuildLogs(env.id, buildId);
      setSelectedLogs({ buildId: res.id, status: res.status, logs: res.logs });
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to load build logs'));
    }
  };

  return (
    <div data-testid="env-detail">
      <PageHead
        title={env.name}
        onBack={() => navigate('/environments')}
        under={
          <>
            <IdChip id={env.id} />
            <span className={`pill ${env.archived_at ? 'pill-warn' : 'pill-success'}`}>{env.archived_at ? t('archived') : t('active##in-use')}</span>
          </>
        }
      >
        {!env.archived_at && (
          <>
            {canEdit && (
              <button type="button" className="btn" data-testid="btn-edit-env" onClick={() => navigate(`/environments/${env.id}/edit`)}>
                <Icon name="pencil" />
                {t('Edit')}
              </button>
            )}
            <button type="button" className="btn" data-testid="btn-archive-env" onClick={() => void archive()}>
              <Icon name="archive" />
              {t('Archive')}
            </button>
          </>
        )}
        <button type="button" className="btn btn-danger" data-testid="btn-delete-env" onClick={() => void remove()}>
          <Icon name="trash" />
          {t('Delete')}
        </button>
      </PageHead>

      {actionError && <div className="alert alert-error" data-testid="env-detail-error">{actionError}</div>}

      <div className="detail-tabs">
        <Tabs
          value={tab}
          onChange={setTab}
          tabs={[
            { id: 'overview', label: t('Overview'), testId: 'env-tab-overview' },
            { id: 'builds', label: t('Builds'), testId: 'env-tab-builds' },
            { id: 'json', label: 'JSON', testId: 'env-tab-json' },
          ]}
        />
      </div>

      {tab === 'overview' && (
        <>
          <Panel title={t('Basic info')}>
            <Pairs>
              <Pair label={t('Name')} testId="env-detail-name">{env.name}</Pair>
              <Pair label={t('Runtime')} testId="env-detail-type">{selfHosted ? t('self_hosted') : t('cloud')}</Pair>
              {selfHosted && env.config?.edge_pool && <Pair label={t('Edge Pool')}><span className="mono">{env.config.edge_pool}</span></Pair>}
              {env.description && <Pair label={t('Description')} wide>{env.description}</Pair>}
              {env.active_build_id && <Pair label={t('Active build')}><IdChip id={env.active_build_id} /></Pair>}
              <Pair label={t('Created')}>{new Date(env.created_at).toLocaleString()}</Pair>
              <Pair label={t('Updated')}>{new Date(env.updated_at).toLocaleString()}</Pair>
            </Pairs>
          </Panel>

          {managers.length > 0 && (
            <Panel title={t('Packages')} testId="env-detail-packages">
              <Pairs>
                {managers.map((m) => (
                  <Pair key={m} label={<span className="mono">{m}</span>} wide>
                    <span className="chip-row">
                      {(pkgs[m] || []).map((name) => <span key={name} className="badge is-mono">{name}</span>)}
                    </span>
                  </Pair>
                ))}
              </Pairs>
            </Panel>
          )}

          <Panel title={t('Networking')} testId="env-detail-networking">
            <Pairs>
              <Pair label={t('Networking')} testId="env-detail-net">{nw.type === 'unrestricted' ? t('unrestricted') : t('limited')}</Pair>
              {nw.type !== 'unrestricted' && (
                <Pair label={t('Allowed Hosts')} testId="env-detail-hosts">
                  {(nw.allowed_hosts || []).length > 0 ? (
                    <span className="chip-row">
                      {(nw.allowed_hosts || []).map((h) => <span key={h} className="badge is-mono">{h}</span>)}
                    </span>
                  ) : (
                    t('no hosts')
                  )}
                </Pair>
              )}
              <Pair label={t('Allow remote MCP servers')} testId="env-detail-mcp">{nw.allow_mcp_servers === true || (nw.type === 'unrestricted' && nw.allow_mcp_servers !== false) ? t('Yes') : t('No')}</Pair>
              <Pair label={t('Allow package managers at runtime')} testId="env-detail-pkg">{nw.allow_package_managers === true ? t('Yes') : t('No')}</Pair>
            </Pairs>
          </Panel>
        </>
      )}

      {tab === 'builds' && (
        <>
          {canEdit && (
            <div className="toolbar">
              <div className="toolbar-side" />
              <div className="toolbar-side">
                <button type="button" data-testid="btn-trigger-env-build" className="btn btn-primary" disabled={buildBusy} onClick={() => void triggerBuild()}>
                  <Icon name="play" />
                  {buildBusy ? t('Working...') : t('Trigger Build')}
                </button>
              </div>
            </div>
          )}
          <ListBody loading={false} count={builds.length} empty={t('No builds yet.')}>
            <table data-testid="env-builds-table">
              <thead>
                <tr>
                  <th>{t('Build ID')}</th>
                  <th>{t('Status')}</th>
                  <th>{t('Created')}</th>
                  <th className="cell-actions" />
                </tr>
              </thead>
              <tbody>
                {builds.map((b) => (
                  <tr key={b.id}>
                    <td>
                      <IdChip id={b.id} />
                      {b.id === env.active_build_id && <span className="badge is-accent" style={{ marginLeft: 6 }}>{t('current')}</span>}
                    </td>
                    <td>
                      <span className={`pill ${b.status === 'ready' ? 'pill-success' : b.status === 'error' ? 'pill-terminated' : 'pill-warn'}`}>
                        {BUILD_STATUS_LABEL[b.status] || b.status}
                      </span>
                    </td>
                    <td>{new Date(b.created_at).toLocaleString()}</td>
                    <td className="cell-actions">
                      <RowActions actions={[{ label: t('View Logs'), icon: 'list', testId: `btn-build-logs-${b.id}`, onClick: () => void showLogs(b.id) }]} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </ListBody>
          {selectedLogs && (
            <Panel title={<IdChip id={selectedLogs.buildId} />}>
              <pre data-testid="env-build-logs-pre" className="text-block">{selectedLogs.logs || t('(empty logs)')}</pre>
            </Panel>
          )}
        </>
      )}

      {tab === 'json' && (
        <Panel title="JSON">
          <pre className="text-block is-tall" data-testid="env-detail-json">{JSON.stringify(env, null, 2)}</pre>
        </Panel>
      )}
    </div>
  );
};
