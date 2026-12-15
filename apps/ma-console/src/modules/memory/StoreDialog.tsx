import React, { useState } from 'react';
import { APIRequestError, type MemoryStore } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';

/** Create a memory store, or change the one given. */
export const StoreDialog: React.FC<{ store: MemoryStore | null; onClose: () => void; onSaved: (store: MemoryStore) => void }> = ({ store, onClose, onSaved }) => {
  const { api } = useAuth();
  const [storeName, setStoreName] = useState(store?.name || '');
  const [storeDesc, setStoreDesc] = useState(store?.description || '');
  const [storeMeta, setStoreMeta] = useState(store ? JSON.stringify(store.metadata || {}, null, 2) : '{}');
  const [savingStore, setSavingStore] = useState(false);
  const [storeFormErr, setStoreFormErr] = useState('');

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
    setSavingStore(true);
    setStoreFormErr('');
    try {
      if (store) {
        const metaPatch: Record<string, string | null> = { ...parsedMeta };
        for (const oldKey of Object.keys(store.metadata || {})) {
          if (!(oldKey in parsedMeta)) {
            metaPatch[oldKey] = null;
          }
        }
        onSaved(await api.updateMemoryStore(store.id, { name: storeName.trim(), description: storeDesc, metadata: metaPatch }));
      } else {
        onSaved(await api.createMemoryStore({ name: storeName.trim(), description: storeDesc || undefined, metadata: parsedMeta }));
      }
    } catch (err) {
      setStoreFormErr(err instanceof APIRequestError ? err.message : t('Failed to save store'));
      setSavingStore(false);
    }
  };

  return (
    <div className="modal-backdrop" role="dialog" aria-modal="true">
      <div className="modal">
        <h2 className="modal-title">{store ? t('Edit Memory Store') : t('New Memory Store')}</h2>
        <form onSubmit={(e) => void submitStore(e)}>
          <div className="field">
            <label htmlFor="ms-name">{t('Name')}</label>
            <input id="ms-name" data-testid="memory-store-name-input" className="input" value={storeName} onChange={(e) => setStoreName(e.target.value)} />
          </div>
          <div className="field">
            <label htmlFor="ms-desc">{t('Description')}</label>
            <input id="ms-desc" data-testid="memory-store-desc-input" className="input" value={storeDesc} onChange={(e) => setStoreDesc(e.target.value)} />
          </div>
          <div className="field">
            <label htmlFor="ms-meta">{t('Metadata JSON')}</label>
            <textarea id="ms-meta" data-testid="memory-store-meta-input" className="textarea mono" rows={3} value={storeMeta} onChange={(e) => setStoreMeta(e.target.value)} />
          </div>
          {storeFormErr && <div className="alert alert-error">{storeFormErr}</div>}
          <div className="modal-footer">
            <button type="button" className="btn" onClick={onClose} disabled={savingStore}>
              {t('Cancel')}
            </button>
            <button type="submit" data-testid="btn-save-memory-store" className="btn btn-primary" disabled={savingStore}>
              {savingStore ? t('Saving...') : t('Save')}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
};
