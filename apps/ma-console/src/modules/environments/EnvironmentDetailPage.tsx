import React, { useEffect, useRef, useState } from 'react';
import { APIRequestError, type EnvironmentBuild, type EnvironmentBuildLogs, type EnvironmentPackages } from '../../core/types';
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
  // The build whose log is open; none chosen means the newest.
  const [chosen, setChosen] = useState('');
  const [log, setLog] = useState<EnvironmentBuildLogs | null>(null);
  const logRef = useRef<HTMLPreElement | null>(null);
  useLeaveOnSpaceChange(navigate, '/environments');

  const { data, error, reload } = useLoad(
    async () => {
      const [env, builds] = await Promise.all([api.getEnvironment(envId), api.listEnvironmentBuilds(envId)]);
      return { env, builds: (builds.data || []) as EnvironmentBuild[] };
    },
    t('Failed to load environments'),
    [api, envId],
  );

  const shownId = chosen || data?.builds[0]?.id || '';
  const running = (data?.builds || []).some((b) => b.status === 'waiting' || b.status === 'building');

  // While a build has not ended, its status and the open log are read again.
  useEffect(() => {
    if (!running) return;
    const timer = window.setInterval(() => void reload(), 1500);
    return () => window.clearInterval(timer);
  }, [running, reload]);

  useEffect(() => {
    if (tab !== 'builds' || !shownId) return;
    let current = true;
    api.getEnvironmentBuildLogs(envId, shownId).then(
      (res) => current && setLog(res),
      (err) => current && setActionError(err instanceof APIRequestError ? err.message : t('Failed to load build logs')),
    );
    return () => {
      current = false;
    };
  }, [api, envId, shownId, tab, data]);

  // A log that grows stays at its end.
  useEffect(() => {
    if (logRef.current) logRef.current.scrollTop = logRef.current.scrollHeight;
  }, [log?.logs]);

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
  const baseImage = env.config?.from_image || '';
  const setup = env.config?.setup || '';
  const hasSoftware = managers.length > 0 || baseImage !== '' || (env.config?.steps || []).length > 0;
  const shownLog = log && log.id === shownId ? log : null;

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

  const build = async () => {
    setBuildBusy(true);
    setActionError('');
    try {
      const started = await api.buildEnvironment(env.id);
      setChosen(started.id);
      await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to start the build'));
    } finally {
      setBuildBusy(false);
    }
  };

  const makeActive = async (buildId: string) => {
    setActionError('');
    try {
      await api.activateEnvironmentBuild(env.id, buildId);
      await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to make the build active'));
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

          {(managers.length > 0 || baseImage || setup) && (
            <Panel title={t('Software')} testId="env-detail-packages">
              <Pairs>
                {baseImage && <Pair label={t('Base image')} testId="env-detail-image" wide><span className="mono">{baseImage}</span></Pair>}
                {managers.map((m) => (
                  <Pair key={m} label={<span className="mono">{m}</span>} wide>
                    <span className="chip-row">
                      {(pkgs[m] || []).map((name) => <span key={name} className="badge is-mono">{name}</span>)}
                    </span>
                  </Pair>
                ))}
                {setup && <Pair label={t('Run in each new sandbox')} testId="env-detail-setup" wide><pre className="text-block">{setup}</pre></Pair>}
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
          {canEdit && hasSoftware && !env.archived_at && (
            <div className="toolbar">
              <div className="toolbar-side" />
              <div className="toolbar-side">
                <button type="button" data-testid="btn-trigger-env-build" className="btn btn-primary" disabled={buildBusy || running} onClick={() => void build()}>
                  <Icon name="play" />
                  {t('Build')}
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
                  <tr key={b.id} data-testid={`env-build-${b.id}`} className={b.id === shownId ? 'is-selected' : undefined}>
                    <td>
                      <IdChip id={b.id} />
                      {b.id === env.active_build_id && <span className="badge is-accent" data-testid="env-build-active" style={{ marginLeft: 6 }}>{t('current')}</span>}
                    </td>
                    <td>
                      <span data-testid={`env-build-status-${b.id}`} className={`pill ${b.status === 'ready' ? 'pill-success' : b.status === 'error' ? 'pill-terminated' : 'pill-warn'}`}>
                        {BUILD_STATUS_LABEL[b.status] || b.status}
                      </span>
                    </td>
                    <td>{new Date(b.created_at).toLocaleString()}</td>
                    <td className="cell-actions">
                      <RowActions
                        actions={[
                          { label: t('View Logs'), icon: 'list', testId: `btn-build-logs-${b.id}`, onClick: () => setChosen(b.id) },
                          canEdit && b.status === 'ready' && b.id !== env.active_build_id && { label: t('Make active'), icon: 'check', testId: `btn-build-activate-${b.id}`, onClick: () => void makeActive(b.id) },
                        ]}
                      />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </ListBody>
          {shownLog && (
            <Panel title={<IdChip id={shownLog.id} />}>
              {shownLog.status === 'error' && shownLog.status_reason && (
                <div className="alert alert-error" data-testid="env-build-reason">
                  {[shownLog.status_reason.step, shownLog.status_reason.message].filter(Boolean).join(': ')}
                </div>
              )}
              <pre ref={logRef} data-testid="env-build-logs-pre" className="text-block">{shownLog.logs}</pre>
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
