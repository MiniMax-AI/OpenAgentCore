import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  APIRequestError,
  type MemoryEntry,
  type MemoryStore,
  type MemoryVersion,
} from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { t } from '../../core/i18n';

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

export const MemoryStoresPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [stores, setStores] = useState<MemoryStore[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  // Store modal (create or edit)
  const [storeModalOpen, setStoreModalOpen] = useState(false);
  const [editingStore, setEditingStore] = useState<MemoryStore | null>(null);
  // A user opens the form of a store to read it: every field disabled, nothing to save.
  const viewingStore = canEdit ? null : editingStore;
  const [storeName, setStoreName] = useState('');
  const [storeDesc, setStoreDesc] = useState('');
  const [storeMeta, setStoreMeta] = useState('{}');
  const [savingStore, setSavingStore] = useState(false);
  const [storeFormErr, setStoreFormErr] = useState('');

  // Selected store + memories + versions
  const [selectedStore, setSelectedStore] = useState<MemoryStore | null>(null);
  const [memories, setMemories] = useState<MemoryEntry[]>([]);
  const [versions, setVersions] = useState<MemoryVersion[]>([]);
  const [detailTab, setDetailTab] = useState<'memories' | 'versions'>('memories');
  const [detailLoading, setDetailLoading] = useState(false);

  // Memory modal (create or edit)
  const [memModalOpen, setMemModalOpen] = useState(false);
  const [editingMem, setEditingMem] = useState<MemoryEntry | null>(null);
  const [memPath, setMemPath] = useState('/notes/fact.md');
  const [memContent, setMemContent] = useState('');
  const [savingMem, setSavingMem] = useState(false);
  const [memFormErr, setMemFormErr] = useState('');

  const listReqRef = useRef(0);
  const detailReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);

  const closeStoreModal = () => {
    setStoreModalOpen(false);
    setEditingStore(null);
    setStoreName('');
    setStoreDesc('');
    setStoreMeta('{}');
    setStoreFormErr('');
  };

  const closeMemModal = () => {
    setMemModalOpen(false);
    setEditingMem(null);
    setMemPath('/notes/fact.md');
    setMemContent('');
    setMemFormErr('');
  };

  useEffect(() => {
    epochRef.current = workspaceEpoch;
    setSelectedStore(null);
    setMemories([]);
    setVersions([]);
    setDetailTab('memories');
    setDetailLoading(false);
    setError('');
    setSavingStore(false);
    setSavingMem(false);
    closeStoreModal();
    closeMemModal();
    detailReqRef.current += 1;
  }, [workspaceEpoch]);

  const loadStores = useCallback(async () => {
    const reqId = ++listReqRef.current;
    const opEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listMemoryStores(includeArchived, 100);
      if (reqId !== listReqRef.current || opEpoch !== epochRef.current) return;
      const list = res.data || [];
      setStores(list);
      setSelectedStore((prev) => (prev ? list.find((s) => s.id === prev.id) || null : null));
    } catch (err) {
      if (reqId !== listReqRef.current || opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load memory stores'));
    } finally {
      if (reqId === listReqRef.current && opEpoch === epochRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void loadStores();
  }, [loadStores]);

  const loadStoreDetails = useCallback(
    async (storeId: string) => {
      const reqId = ++detailReqRef.current;
      const opEpoch = epochRef.current;
      setDetailLoading(true);
      setError('');
      try {
        const allMems: MemoryEntry[] = [];
        let mPage: string | undefined;
        for (let i = 0; i < 50; i += 1) {
          const memRes = await api.listMemories(storeId, { view: 'full', page: mPage, limit: 20 });
          if (reqId !== detailReqRef.current || opEpoch !== epochRef.current) return;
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
          if (reqId !== detailReqRef.current || opEpoch !== epochRef.current) return;
          allVers.push(...(verRes.data || []));
          if (!verRes.next_page) break;
          vPage = verRes.next_page;
        }

        setMemories(allMems);
        setVersions(allVers);
      } catch (err) {
        if (reqId !== detailReqRef.current || opEpoch !== epochRef.current) return;
        setError(err instanceof APIRequestError ? err.message : t('Failed to load store contents'));
      } finally {
        if (reqId === detailReqRef.current && opEpoch === epochRef.current) setDetailLoading(false);
      }
    },
    [api],
  );

  const selectStore = (st: MemoryStore) => {
    setSelectedStore(st);
    setDetailTab('memories');
    void loadStoreDetails(st.id);
  };

  const openCreateStore = () => {
    setEditingStore(null);
    setStoreName('');
    setStoreDesc('');
    setStoreMeta('{}');
    setStoreFormErr('');
    setStoreModalOpen(true);
  };

  const openEditStore = (st: MemoryStore) => {
    setEditingStore(st);
    setStoreName(st.name);
    setStoreDesc(st.description || '');
    setStoreMeta(JSON.stringify(st.metadata || {}, null, 2));
    setStoreFormErr('');
    setStoreModalOpen(true);
  };

  const submitStore = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!storeName.trim()) {
      setStoreFormErr(t('Store name is required.'));
      return;
    }
    const parsedMeta: Record<string, string> = {};
    if (storeMeta.trim()) {
      try {
        const obj = JSON.parse(storeMeta);
        if (!obj || Array.isArray(obj) || typeof obj !== 'object') {
          throw new Error(t('Metadata must be a JSON object'));
        }
        for (const [k, v] of Object.entries(obj)) {
          if (typeof v !== 'string') {
            throw new Error(t('Metadata value for "{k}" must be a string', { k }));
          }
          parsedMeta[k] = v;
        }
      } catch (err) {
        setStoreFormErr(err instanceof Error ? err.message : t('Invalid metadata JSON'));
        return;
      }
    }
    const opEpoch = epochRef.current;
    setSavingStore(true);
    setStoreFormErr('');
    try {
      if (editingStore) {
        const metaPatch: Record<string, string | null> = { ...parsedMeta };
        for (const oldKey of Object.keys(editingStore.metadata || {})) {
          if (!(oldKey in parsedMeta)) {
            metaPatch[oldKey] = null;
          }
        }
        const updated = await api.updateMemoryStore(editingStore.id, {
          name: storeName.trim(),
          description: storeDesc,
          metadata: metaPatch,
        });
        if (opEpoch !== epochRef.current) return;
        setSelectedStore((prev) => (prev?.id === editingStore.id ? updated : prev));
      } else {
        const created = await api.createMemoryStore({
          name: storeName.trim(),
          description: storeDesc || undefined,
          metadata: parsedMeta,
        });
        if (opEpoch !== epochRef.current) return;
        setSelectedStore(created);
        setMemories([]);
        setVersions([]);
      }
      closeStoreModal();
      await loadStores();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setStoreFormErr(err instanceof APIRequestError ? err.message : t('Failed to save store'));
    } finally {
      if (opEpoch === epochRef.current) setSavingStore(false);
    }
  };

  const handleArchiveStore = async (st: MemoryStore) => {
    const opEpoch = epochRef.current;
    setError('');
    try {
      await api.archiveMemoryStore(st.id);
      if (opEpoch !== epochRef.current) return;
      await loadStores();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive memory store'));
    }
  };

  const handleDeleteStore = async (st: MemoryStore) => {
    const opEpoch = epochRef.current;
    setError('');
    try {
      await api.deleteMemoryStore(st.id);
      if (opEpoch !== epochRef.current) return;
      if (selectedStore?.id === st.id) {
        setSelectedStore(null);
        setMemories([]);
        setVersions([]);
      }
      await loadStores();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete memory store'));
    }
  };

  const openCreateMem = () => {
    setEditingMem(null);
    setMemPath('/notes/fact.md');
    setMemContent('');
    setMemFormErr('');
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
    if (!selectedStore) return;
    if (!memPath.trim().startsWith('/')) {
      setMemFormErr(t('Memory path must start with "/".'));
      return;
    }
    const targetStoreId = selectedStore.id;
    const opEpoch = epochRef.current;
    setSavingMem(true);
    setMemFormErr('');
    try {
      if (editingMem) {
        await api.updateMemory(targetStoreId, editingMem.id, {
          path: memPath.trim(),
          content: memContent,
          precondition: {
            type: 'content_sha256',
            content_sha256: editingMem.content_sha256,
          },
        });
      } else {
        await api.createMemory(targetStoreId, {
          path: memPath.trim(),
          content: memContent,
        });
      }
      if (opEpoch !== epochRef.current) return;
      closeMemModal();
      await loadStoreDetails(targetStoreId);
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setMemFormErr(err instanceof APIRequestError ? err.message : t('Failed to save memory'));
    } finally {
      if (opEpoch === epochRef.current) setSavingMem(false);
    }
  };

  const handleDeleteMemory = async (m: MemoryEntry) => {
    if (!selectedStore) return;
    const targetStoreId = selectedStore.id;
    const opEpoch = epochRef.current;
    setError('');
    try {
      await api.deleteMemory(targetStoreId, m.id, m.content_sha256);
      if (opEpoch !== epochRef.current) return;
      await loadStoreDetails(targetStoreId);
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete memory'));
    }
  };

  const handleRedactVersion = async (v: MemoryVersion) => {
    if (!selectedStore) return;
    const targetStoreId = selectedStore.id;
    const opEpoch = epochRef.current;
    setError('');
    try {
      await api.redactMemoryVersion(targetStoreId, v.id);
      if (opEpoch !== epochRef.current) return;
      await loadStoreDetails(targetStoreId);
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to redact memory version'));
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Memory Stores')}</h1>
        <div className="page-actions">
          <label className="check-row" style={{ marginRight: 8 }}>
            <input
              type="checkbox"
              data-testid="memory-include-archived"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            <span>{t('Include archived')}</span>
          </label>
          {canEdit && (
            <button
              type="button"
              data-testid="btn-create-memory-store"
              className="btn btn-primary"
              onClick={openCreateStore}
            >
              {t('New Memory Store')}
            </button>
          )}
        </div>
      </div>

      {error && <div className="alert alert-error" data-testid="memory-error">{error}</div>}

      <div className="card">
        {loading ? (
          <div className="empty-state">{t('Loading...')}</div>
        ) : stores.length === 0 ? (
          <div className="empty-state">{t('No memory stores yet.')}</div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>{t('Name')}</th>
                  <th>{t('Description')}</th>
                  <th>{t('Status')}</th>
                  <th>{t('Updated')}</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {stores.map((st) => {
                  const isSel = selectedStore?.id === st.id;
                  return (
                    <tr key={st.id} style={isSel ? { background: 'var(--hover)' } : undefined}>
                      <td>
                        <button
                          type="button"
                          className="btn btn-sm"
                          data-testid={`select-memory-store-${st.id}`}
                          onClick={() => selectStore(st)}
                          style={{ fontWeight: 600 }}
                        >
                          {st.name}
                        </button>
                        <div className="mono" style={{ fontSize: 12, color: 'var(--ink-muted)', marginTop: 4 }}>{st.id}</div>
                      </td>
                      <td>{st.description || <span style={{ color: 'var(--ink-muted)' }}>—</span>}</td>
                      <td>
                        <span className={`pill ${st.archived_at ? 'pill-warn' : 'pill-idle'}`}>
                          {st.archived_at ? t('archived') : t('active##in-use')}
                        </span>
                      </td>
                      <td className="mono" style={{ fontSize: 12 }}>{new Date(st.updated_at).toLocaleString()}</td>
                      <td style={{ textAlign: 'right' }}>
                        <div className="row-gap" style={{ justifyContent: 'flex-end' }}>
                          {canEdit && !st.archived_at && (
                            <button
                              type="button"
                              className="btn btn-sm"
                              data-testid={`edit-memory-store-${st.id}`}
                              onClick={() => openEditStore(st)}
                            >
                              {t('Edit')}
                            </button>
                          )}
                          {!st.archived_at && (
                            <button
                              type="button"
                              className="btn btn-sm"
                              data-testid={`archive-memory-store-${st.id}`}
                              onClick={() => void handleArchiveStore(st)}
                            >
                              {t('Archive')}
                            </button>
                          )}
                          <button
                            type="button"
                            className="btn btn-sm btn-danger"
                            data-testid={`delete-memory-store-${st.id}`}
                            onClick={() => void handleDeleteStore(st)}
                          >
                            {t('Delete')}
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {selectedStore && (
        <div className="card" data-testid="memory-store-detail" style={{ marginTop: 16 }}>
          <div className="page-header" style={{ marginBottom: 12 }}>
            <div>
              <h2 className="card-title" style={{ margin: 0 }}>
                {canEdit ? selectedStore.name : (
                  <button type="button" className="text-link" data-testid="memory-store-open" onClick={() => openEditStore(selectedStore)}>{selectedStore.name}</button>
                )}
              </h2>
              <div className="mono" style={{ fontSize: 12, color: 'var(--ink-muted)', marginTop: 4 }}>
                {selectedStore.id} {selectedStore.archived_at ? t('· archived (read-only except delete)') : ''}
              </div>
            </div>
            <div className="row-gap">
              <button
                type="button"
                data-testid="tab-memories"
                className={`btn btn-sm ${detailTab === 'memories' ? 'btn-primary' : ''}`}
                onClick={() => setDetailTab('memories')}
              >
                {t('Memories ({n})', { n: memories.length })}
              </button>
              <button
                type="button"
                data-testid="tab-memory-versions"
                className={`btn btn-sm ${detailTab === 'versions' ? 'btn-primary' : ''}`}
                onClick={() => setDetailTab('versions')}
              >
                {t('Versions ({n})', { n: versions.length })}
              </button>
              {canEdit && !selectedStore.archived_at && (
                <button
                  type="button"
                  data-testid="btn-create-memory"
                  className="btn btn-sm btn-primary"
                  onClick={openCreateMem}
                >
                  {t('New Memory')}
                </button>
              )}
            </div>
          </div>

          {detailLoading ? (
            <div className="empty-state">{t('Loading...')}</div>
          ) : detailTab === 'memories' ? (
            memories.length === 0 ? (
              <div className="empty-state">{t('No memories yet.')}</div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>{t('Path')}</th>
                      <th>{t('Content')}</th>
                      <th>SHA-256</th>
                      <th />
                    </tr>
                  </thead>
                  <tbody>
                    {memories.map((m) => (
                      <tr key={m.id}>
                        <td className="mono">{m.path}</td>
                        <td>
                          <pre style={{ margin: 0, whiteSpace: 'pre-wrap', maxHeight: 80, overflowY: 'auto', fontSize: 12 }}>
                            {m.content ?? ''}
                          </pre>
                        </td>
                        <td className="mono" style={{ fontSize: 11 }}>{m.content_sha256.slice(0, 12)}</td>
                        <td style={{ textAlign: 'right' }}>
                          <div className="row-gap" style={{ justifyContent: 'flex-end' }}>
                            {canEdit && !selectedStore.archived_at && (
                              <button
                                type="button"
                                className="btn btn-sm"
                                data-testid={`edit-memory-${m.id}`}
                                onClick={() => openEditMem(m)}
                              >
                                {t('Edit')}
                              </button>
                            )}
                            <button
                              type="button"
                              className="btn btn-sm btn-danger"
                              data-testid={`delete-memory-${m.id}`}
                              onClick={() => void handleDeleteMemory(m)}
                            >
                              {t('Delete')}
                            </button>
                          </div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )
          ) : versions.length === 0 ? (
            <div className="empty-state">{t('No versions yet.')}</div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>{t('Version ID')}</th>
                    <th>{t('Operation')}</th>
                    <th>{t('Path')}</th>
                    <th>{t('Actor')}</th>
                    <th>{t('Status')}</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {versions.map((v) => (
                    <tr key={v.id}>
                      <td className="mono" style={{ fontSize: 12 }}>{v.id}</td>
                      <td><span className="pill pill-idle">{OPERATION_LABEL[v.operation] ?? v.operation}</span></td>
                      <td className="mono">{v.path ?? <span style={{ color: 'var(--ink-muted)' }}>{t('[redacted]')}</span>}</td>
                      <td className="mono" style={{ fontSize: 12 }}>{formatActor(v.created_by)}</td>
                      <td>
                        {v.redacted_at ? (
                          <span className="pill pill-warn">{t('redacted')}</span>
                        ) : (
                          <span className="pill pill-idle">{t('active')}</span>
                        )}
                      </td>
                      <td style={{ textAlign: 'right' }}>
                        {canEdit && !v.redacted_at && (
                          <button
                            type="button"
                            className="btn btn-sm btn-danger"
                            data-testid={`redact-version-${v.id}`}
                            onClick={() => void handleRedactVersion(v)}
                          >
                            {t('Redact')}
                          </button>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}

      {storeModalOpen && (canEdit || editingStore) && (
        <div className="modal-backdrop" role="dialog" aria-modal="true">
          <div className="modal">
            <h2 className="modal-title">{viewingStore ? viewingStore.name : editingStore ? t('Edit Memory Store') : t('New Memory Store')}</h2>
            <form onSubmit={(e) => (viewingStore ? e.preventDefault() : void submitStore(e))}>
              <fieldset className="form-lock" disabled={!!viewingStore}>
                <div className="field">
                  <label htmlFor="ms-name">{t('Name')}</label>
                  <input
                    id="ms-name"
                    data-testid="memory-store-name-input"
                    className="input"
                    value={storeName}
                    onChange={(e) => setStoreName(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="ms-desc">{t('Description')}</label>
                  <input
                    id="ms-desc"
                    data-testid="memory-store-desc-input"
                    className="input"
                    value={storeDesc}
                    onChange={(e) => setStoreDesc(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="ms-meta">{t('Metadata JSON')}</label>
                  <textarea
                    id="ms-meta"
                    data-testid="memory-store-meta-input"
                    className="textarea mono"
                    rows={3}
                    value={storeMeta}
                    onChange={(e) => setStoreMeta(e.target.value)}
                  />
                </div>
                {storeFormErr && <div className="alert alert-error">{storeFormErr}</div>}
              </fieldset>
              {viewingStore ? (
                <div className="modal-footer">
                  <button type="button" className="btn" onClick={closeStoreModal}>{t('Close')}</button>
                </div>
              ) : (
                <div className="modal-footer">
                  <button type="button" className="btn" onClick={closeStoreModal} disabled={savingStore}>
                    {t('Cancel')}
                  </button>
                  <button
                    type="submit"
                    data-testid="btn-save-memory-store"
                    className="btn btn-primary"
                    disabled={savingStore}
                  >
                    {savingStore ? t('Saving...') : t('Save')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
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
