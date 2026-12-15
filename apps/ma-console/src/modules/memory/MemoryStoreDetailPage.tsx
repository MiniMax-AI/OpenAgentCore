import React, { useState } from 'react';
import { APIRequestError, type MemoryEntry, type MemoryVersion } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, Pair, Pairs, Panel, RowActions, Tabs } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { StoreDialog } from './StoreDialog';

const OPERATION_LABEL: Record<string, string> = {
  created: t('created'),
  modified: t('modified'),
  deleted: t('deleted'),
};

function formatActor(actor: MemoryVersion['created_by']): string {
  if (!actor) return 'system';
  if (actor.type === 'session_actor') return `session:${actor.session_id || '-'}`;
  if (actor.type === 'user_actor') return `user:${actor.user_id || '-'}`;
  if (actor.type === 'service_account_actor') return `svc:${actor.service_account_id || '-'}`;
  return `api:${actor.api_key_id || '-'}`;
}

/** One memory store: what it is, the memories in it, and how they changed. */
export const MemoryStoreDetailPage: React.FC<{ storeId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ storeId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [tab, setTab] = useState<'memories' | 'versions'>('memories');
  const [error, setError] = useState('');
  const [editingStore, setEditingStore] = useState(false);
  useLeaveOnSpaceChange(navigate, '/memory-stores');

  // Memory dialog (create or edit)
  const [memModalOpen, setMemModalOpen] = useState(false);
  const [editingMem, setEditingMem] = useState<MemoryEntry | null>(null);
  const [memPath, setMemPath] = useState('/notes/fact.md');
  const [memContent, setMemContent] = useState('');
  const [savingMem, setSavingMem] = useState(false);
  const [memFormErr, setMemFormErr] = useState('');

  const { data, setData, error: loadError, reload } = useLoad(
    async () => {
      const store = await api.getMemoryStore(storeId);
      const allMems: MemoryEntry[] = [];
      let mPage: string | undefined;
      for (let i = 0; i < 50; i += 1) {
        const memRes = await api.listMemories(storeId, { view: 'full', page: mPage, limit: 20 });
        for (const it of memRes.data || []) {
          if (it.type === 'memory') allMems.push(it);
        }
        if (!memRes.next_page) break;
        mPage = memRes.next_page;
      }
      const allVers: MemoryVersion[] = [];
      let vPage: string | undefined;
      for (let i = 0; i < 50; i += 1) {
        const verRes = await api.listMemoryVersions(storeId, { view: 'full', page: vPage, limit: 20 });
        allVers.push(...(verRes.data || []));
        if (!verRes.next_page) break;
        vPage = verRes.next_page;
      }
      return { store, memories: allMems, versions: allVers };
    },
    t('Failed to load store contents'),
    [api, storeId],
  );

  const closeMemModal = () => {
    setMemModalOpen(false);
    setEditingMem(null);
    setMemPath('/notes/fact.md');
    setMemContent('');
    setMemFormErr('');
  };

  const openCreateMem = () => {
    closeMemModal();
    setMemModalOpen(true);
  };

  const openEditMem = (m: MemoryEntry) => {
    setEditingMem(m);
    setMemPath(m.path);
    setMemContent(m.content || '');
    setMemFormErr('');
    setMemModalOpen(true);
  };

  const submitMemory = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!memPath.trim().startsWith('/')) {
      setMemFormErr(t('Memory path must start with "/".'));
      return;
    }
    setSavingMem(true);
    setMemFormErr('');
    try {
      if (editingMem) {
        await api.updateMemory(storeId, editingMem.id, {
          path: memPath.trim(),
          content: memContent,
          precondition: {
            type: 'content_sha256',
            content_sha256: editingMem.content_sha256,
          },
        });
      } else {
        await api.createMemory(storeId, {
          path: memPath.trim(),
          content: memContent,
        });
      }
      closeMemModal();
      await reload();
    } catch (err) {
      setMemFormErr(err instanceof APIRequestError ? err.message : t('Failed to save memory'));
    } finally {
      setSavingMem(false);
    }
  };

  const run = async (work: () => Promise<unknown>, failed: string, leave = false) => {
    setError('');
    try {
      await work();
      if (leave) navigate('/memory-stores');
      else await reload();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : failed);
    }
  };
  const handleDeleteMemory = (m: MemoryEntry) => run(() => api.deleteMemory(storeId, m.id, m.content_sha256), t('Failed to delete memory'));
  const handleRedactVersion = (v: MemoryVersion) => run(() => api.redactMemoryVersion(storeId, v.id), t('Failed to redact memory version'));

  if (!data) {
    return (
      <div>
        <PageHead title={t('Memory Stores')} onBack={() => navigate('/memory-stores')} />
        {loadError ? <div className="alert alert-error" data-testid="memory-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { store, memories, versions } = data;
  const metadata = Object.entries(store.metadata || {});

  return (
    <div data-testid="memory-store-detail">
      <PageHead
        title={store.name}
        onBack={() => navigate('/memory-stores')}
        under={
          <>
            <IdChip id={store.id} />
            <span className={`pill ${store.archived_at ? 'pill-warn' : 'pill-success'}`}>{store.archived_at ? t('archived') : t('active##in-use')}</span>
          </>
        }
      >
        {!store.archived_at && (
          <>
            {canEdit && (
              <button type="button" className="btn" data-testid="btn-edit-memory-store" onClick={() => setEditingStore(true)}>
                <Icon name="pencil" />
                {t('Edit')}
              </button>
            )}
            <button type="button" className="btn" data-testid="btn-archive-memory-store" onClick={() => void run(() => api.archiveMemoryStore(store.id), t('Failed to archive memory store'))}>
              <Icon name="archive" />
              {t('Archive')}
            </button>
          </>
        )}
        <button type="button" className="btn btn-danger" data-testid="btn-delete-memory-store" onClick={() => void run(() => api.deleteMemoryStore(store.id), t('Failed to delete memory store'), true)}>
          <Icon name="trash" />
          {t('Delete')}
        </button>
      </PageHead>

      {(error || loadError) && <div className="alert alert-error" data-testid="memory-error">{error || loadError}</div>}

      <Panel title={t('Basic info')}>
        <Pairs>
          <Pair label={t('Name')} testId="memory-store-detail-name">{store.name}</Pair>
          <Pair label={t('Created')}>{new Date(store.created_at).toLocaleString()}</Pair>
          {store.description && <Pair label={t('Description')} testId="memory-store-detail-desc">{store.description}</Pair>}
          <Pair label={t('Updated')}>{new Date(store.updated_at).toLocaleString()}</Pair>
          {metadata.length > 0 && (
            <Pair label={t('Metadata')} testId="memory-store-detail-meta" wide>
              <span className="chip-row">
                {metadata.map(([k, v]) => <span key={k} className="badge is-mono">{k}={v}</span>)}
              </span>
            </Pair>
          )}
        </Pairs>
      </Panel>

      <div className="section-head">
        <Tabs
          value={tab}
          onChange={setTab}
          tabs={[
            { id: 'memories', label: t('Memories ({n})', { n: memories.length }), testId: 'tab-memories' },
            { id: 'versions', label: t('Versions ({n})', { n: versions.length }), testId: 'tab-memory-versions' },
          ]}
        />
        {canEdit && !store.archived_at && <CreateButton testId="btn-create-memory" label={t('New Memory')} onClick={openCreateMem} />}
      </div>

      {tab === 'memories' ? (
        <ListBody loading={false} count={memories.length} empty={t('No memories yet.')}>
          <table>
            <thead>
              <tr>
                <th>{t('Path')}</th>
                <th>{t('Content')}</th>
                <th>SHA-256</th>
                <th className="cell-actions" />
              </tr>
            </thead>
            <tbody>
              {memories.map((m) => (
                <tr key={m.id}>
                  <td className="mono">{m.path}</td>
                  <td>
                    <pre className="cell-pre">{m.content ?? ''}</pre>
                  </td>
                  <td className="mono">{m.content_sha256.slice(0, 12)}</td>
                  <td className="cell-actions">
                    <RowActions
                      testId={`memory-actions-${m.id}`}
                      actions={[
                        canEdit && !store.archived_at && { label: t('Edit'), icon: 'pencil', testId: `edit-memory-${m.id}`, onClick: () => openEditMem(m) },
                        { label: t('Delete'), icon: 'trash', danger: true, testId: `delete-memory-${m.id}`, onClick: () => void handleDeleteMemory(m) },
                      ]}
                    />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </ListBody>
      ) : (
        <ListBody loading={false} count={versions.length} empty={t('No versions yet.')}>
          <table>
            <thead>
              <tr>
                <th>{t('Version ID')}</th>
                <th>{t('Operation')}</th>
                <th>{t('Path')}</th>
                <th>{t('Actor')}</th>
                <th>{t('Status')}</th>
                <th className="cell-actions" />
              </tr>
            </thead>
            <tbody>
              {versions.map((v) => (
                <tr key={v.id}>
                  <td><IdChip id={v.id} /></td>
                  <td>{OPERATION_LABEL[v.operation] ?? v.operation}</td>
                  <td className="mono">{v.path ?? <span style={{ color: 'var(--ink-muted)' }}>{t('[redacted]')}</span>}</td>
                  <td className="mono">{formatActor(v.created_by)}</td>
                  <td>
                    {v.redacted_at ? (
                      <span className="pill pill-warn">{t('redacted')}</span>
                    ) : (
                      <span className="pill pill-idle">{t('active')}</span>
                    )}
                  </td>
                  <td className="cell-actions">
                    <RowActions
                      actions={[
                        canEdit && !v.redacted_at && { label: t('Redact'), icon: 'ban', danger: true, testId: `redact-version-${v.id}`, onClick: () => void handleRedactVersion(v) },
                      ]}
                    />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </ListBody>
      )}

      {canEdit && editingStore && (
        <StoreDialog
          store={store}
          onClose={() => setEditingStore(false)}
          onSaved={(saved) => {
            setEditingStore(false);
            setData({ ...data, store: saved });
          }}
        />
      )}

      {canEdit && memModalOpen && (
        <div className="modal-backdrop" role="dialog" aria-modal="true">
          <div className="modal">
            <h2 className="modal-title">{editingMem ? t('Edit Memory') : t('New Memory')}</h2>
            <form onSubmit={(e) => void submitMemory(e)}>
              <div className="field">
                <label htmlFor="mem-path">{t('Path')}</label>
                <input
                  id="mem-path"
                  data-testid="memory-path-input"
                  className="input mono"
                  value={memPath}
                  onChange={(e) => setMemPath(e.target.value)}
                  placeholder="/notes/fact.md"
                />
              </div>
              <div className="field">
                <label htmlFor="mem-content">{t('Content (UTF-8, max 100 KiB)')}</label>
                <textarea
                  id="mem-content"
                  data-testid="memory-content-input"
                  className="textarea mono"
                  rows={8}
                  value={memContent}
                  onChange={(e) => setMemContent(e.target.value)}
                />
              </div>
              {memFormErr && <div className="alert alert-error">{memFormErr}</div>}
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeMemModal} disabled={savingMem}>
                  {t('Cancel')}
                </button>
                <button
                  type="submit"
                  data-testid="btn-save-memory"
                  className="btn btn-primary"
                  disabled={savingMem}
                >
                  {savingMem ? t('Saving...') : t('Save')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
