import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type MemoryStore } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Switch, Toolbar } from '../ui/controls';
import { t } from '../../core/i18n';
import { StoreDialog } from './StoreDialog';

export const MemoryStoresPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [stores, setStores] = useState<MemoryStore[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  // The dialog that creates a store ('new') or changes one.
  const [dialog, setDialog] = useState<MemoryStore | 'new' | null>(null);

  const listReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);

  useEffect(() => {
    epochRef.current = workspaceEpoch;
    setError('');
    setDialog(null);
  }, [workspaceEpoch]);

  const loadStores = useCallback(async () => {
    const reqId = ++listReqRef.current;
    const opEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listMemoryStores(includeArchived, 100);
      if (reqId !== listReqRef.current || opEpoch !== epochRef.current) return;
      setStores(res.data || []);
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
      await loadStores();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete memory store'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Memory Store')} onClick={() => setDialog('new')} />;

  return (
    <div>
      <PageHead title={t('Memory Stores')} />
      <Toolbar left={<Switch testId="memory-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />}>
        <RefreshButton onClick={() => void loadStores()} />
        {canEdit && newButton('btn-create-memory-store')}
      </Toolbar>

      {error && <div className="alert alert-error" data-testid="memory-error">{error}</div>}

      <ListBody loading={loading} count={stores.length} empty={t('No memory stores yet.')} action={canEdit && newButton('btn-create-memory-store-empty')}>
        <table data-testid="memory-stores-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Description')}</th>
              <th>{t('Status')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {stores.map((st) => (
              <tr key={st.id}>
                <td>
                  <div className="cell-main">
                    <button type="button" className="text-link" data-testid={`select-memory-store-${st.id}`} onClick={() => navigate(`/memory-stores/${st.id}`)}>
                      {st.name}
                    </button>
                    <IdChip id={st.id} />
                  </div>
                </td>
                <td>{st.description || '—'}</td>
                <td>
                  <span className={`pill ${st.archived_at ? 'pill-warn' : 'pill-success'}`}>
                    {st.archived_at ? t('archived') : t('active##in-use')}
                  </span>
                </td>
                <td>{new Date(st.updated_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`memory-store-actions-${st.id}`}
                    actions={[
                      canEdit && !st.archived_at && { label: t('Edit'), icon: 'pencil', testId: `edit-memory-store-${st.id}`, onClick: () => setDialog(st) },
                      !st.archived_at && { label: t('Archive'), icon: 'archive', testId: `archive-memory-store-${st.id}`, onClick: () => void handleArchiveStore(st) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `delete-memory-store-${st.id}`, onClick: () => void handleDeleteStore(st) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {canEdit && dialog && (
        <StoreDialog
          store={dialog === 'new' ? null : dialog}
          onClose={() => setDialog(null)}
          onSaved={(saved) => {
            const made = dialog === 'new';
            setDialog(null);
            if (made) navigate(`/memory-stores/${saved.id}`);
            else void loadStores();
          }}
        />
      )}
    </div>
  );
};
