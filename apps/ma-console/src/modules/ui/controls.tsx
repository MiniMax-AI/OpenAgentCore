import React, { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { t } from '../../core/i18n';
import { Icon, type IconName } from './icons';

/** Text to the clipboard, also where the page has no clipboard permission. */
export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to the selection copy
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  try {
    ta.select();
    return document.execCommand('copy');
  } catch {
    return false;
  } finally {
    ta.remove();
  }
}

/** The head of a page: its title, with a way back and the object's own line where there is one. */
export const PageHead: React.FC<{
  title: React.ReactNode;
  onBack?: () => void;
  // Under the title: an id, a status.
  under?: React.ReactNode;
  // At the right: what can be done with the object the page is about.
  children?: React.ReactNode;
}> = ({ title, onBack, under, children }) => (
  <header className="page-head">
    <div className="page-head-main">
      {onBack && (
        <button type="button" className="icon-btn page-back" data-testid="btn-back" aria-label={t('Back')} title={t('Back')} onClick={onBack}>
          <Icon name="back" size={18} />
        </button>
      )}
      <div className="page-head-text">
        <h1 className="page-title">{title}</h1>
        {under && <div className="page-under">{under}</div>}
      </div>
    </div>
    {children && <div className="page-head-actions">{children}</div>}
  </header>
);

/** The row under the title: what narrows the list at the left, what acts on it at the right. */
export const Toolbar: React.FC<{ left?: React.ReactNode; children?: React.ReactNode }> = ({ left, children }) => (
  <div className="toolbar">
    <div className="toolbar-side">{left}</div>
    <div className="toolbar-side">{children}</div>
  </div>
);

export const Switch: React.FC<{
  checked: boolean;
  onChange: (next: boolean) => void;
  // Beside the switch. A switch in a form row is named by the row's label instead: pass its id.
  label?: React.ReactNode;
  id?: string;
  testId?: string;
  disabled?: boolean;
}> = ({ checked, onChange, label, id, testId, disabled }) => (
  <label className="switch-row">
    <input
      type="checkbox"
      role="switch"
      className="switch"
      id={id}
      data-testid={testId}
      checked={checked}
      disabled={disabled}
      onChange={(e) => onChange(e.target.checked)}
    />
    {label}
  </label>
);

export const RefreshButton: React.FC<{ onClick: () => void; disabled?: boolean; testId?: string }> = ({ onClick, disabled, testId }) => (
  <button type="button" className="btn btn-icon" data-testid={testId} aria-label={t('Refresh')} title={t('Refresh')} disabled={disabled} onClick={onClick}>
    <Icon name="refresh" />
  </button>
);

/** The one filled button of a page: what makes a new one of what the page lists. */
export const CreateButton: React.FC<{ label: string; onClick: () => void; testId?: string; icon?: IconName; disabled?: boolean }> = ({ label, onClick, testId, icon = 'plus', disabled }) => (
  <button type="button" className="btn btn-primary" data-testid={testId} disabled={disabled} onClick={onClick}>
    <Icon name={icon} />
    {label}
  </button>
);

/** An id as people paste it: a grey chip and a button that copies it. */
export const IdChip: React.FC<{ id: string; testId?: string }> = ({ id, testId }) => {
  const [copied, setCopied] = useState(false);
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), []);
  return (
    <span className="id-chip">
      <code title={id} data-testid={testId}>{id}</code>
      <button
        type="button"
        className="icon-btn icon-btn-sm"
        aria-label={copied ? t('Copied') : t('Copy')}
        title={copied ? t('Copied') : t('Copy')}
        onClick={(e) => {
          e.stopPropagation();
          void copyText(id).then((ok) => {
            if (!ok) return;
            setCopied(true);
            window.clearTimeout(timer.current);
            timer.current = window.setTimeout(() => setCopied(false), 1500);
          });
        }}
      >
        <Icon name={copied ? 'check' : 'copy'} size={14} />
      </button>
    </span>
  );
};

export interface RowAction {
  label: string;
  icon: IconName;
  onClick: () => void;
  testId?: string;
  danger?: boolean;
  disabled?: boolean;
}

/**
 * What can be done with one row. One action is an icon button; several fold into a menu,
 * where each keeps its name.
 */
export const RowActions: React.FC<{ actions: Array<RowAction | false | null | undefined>; testId?: string }> = ({ actions, testId }) => {
  const list = actions.filter(Boolean) as RowAction[];
  const [open, setOpen] = useState(false);
  const [place, setPlace] = useState<React.CSSProperties>({});
  const btnRef = useRef<HTMLButtonElement | null>(null);
  const menuRef = useRef<HTMLDivElement | null>(null);

  useLayoutEffect(() => {
    if (!open || !btnRef.current) return;
    const r = btnRef.current.getBoundingClientRect();
    const height = list.length * 32 + 10;
    const right = Math.max(8, window.innerWidth - r.right);
    setPlace(window.innerHeight - r.bottom < height + 12 && r.top > height + 12 ? { right, bottom: window.innerHeight - r.top + 4 } : { right, top: r.bottom + 4 });
  }, [open, list.length]);

  useEffect(() => {
    if (!open) return;
    const close = () => setOpen(false);
    const onDown = (e: MouseEvent) => {
      const target = e.target as Node;
      if (menuRef.current?.contains(target) || btnRef.current?.contains(target)) return;
      close();
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      close();
      btnRef.current?.focus();
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    window.addEventListener('resize', close);
    window.addEventListener('scroll', close, true);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
      window.removeEventListener('resize', close);
      window.removeEventListener('scroll', close, true);
    };
  }, [open]);

  if (list.length === 0) return null;
  if (list.length === 1) {
    const a = list[0];
    return (
      <button
        type="button"
        className={`icon-btn ${a.danger ? 'is-danger' : ''}`}
        data-testid={a.testId}
        aria-label={a.label}
        title={a.label}
        disabled={a.disabled}
        onClick={a.onClick}
      >
        <Icon name={a.icon} />
      </button>
    );
  }
  return (
    <>
      <button
        ref={btnRef}
        type="button"
        className="icon-btn"
        data-testid={testId}
        aria-label={t('Actions')}
        title={t('Actions')}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <Icon name="more" />
      </button>
      {open &&
        createPortal(
          <div ref={menuRef} className="menu" role="menu" style={place}>
            {list.map((a) => (
              <button
                key={a.testId || a.label}
                type="button"
                role="menuitem"
                className={`menu-item ${a.danger ? 'is-danger' : ''}`}
                data-testid={a.testId}
                disabled={a.disabled}
                onClick={() => {
                  setOpen(false);
                  a.onClick();
                }}
              >
                <Icon name={a.icon} />
                {a.label}
              </button>
            ))}
          </div>,
          document.body,
        )}
    </>
  );
};

/** The box a list sits in while it has nothing to show. */
export const EmptyBox: React.FC<{ text: React.ReactNode; icon?: IconName; children?: React.ReactNode; testId?: string }> = ({ text, icon = 'inbox', children, testId }) => (
  <div className="empty-box" role="status" data-testid={testId}>
    <span className="empty-icon" aria-hidden="true">
      <Icon name={icon} size={22} />
    </span>
    <p className="empty-text">{text}</p>
    {children && <div className="empty-actions">{children}</div>}
  </div>
);

/** A list: its table, or the box that says it is loading or empty. */
export const ListBody: React.FC<{
  loading: boolean;
  count: number;
  empty: React.ReactNode;
  // For someone who may create: the same button as in the toolbar.
  action?: React.ReactNode;
  children: React.ReactNode;
}> = ({ loading, count, empty, action, children }) => {
  if (count === 0 && loading) return <div className="empty-box is-loading" role="status">{t('Loading...')}</div>;
  if (count === 0) return <EmptyBox text={empty}>{action}</EmptyBox>;
  return <div className="table-wrap">{children}</div>;
};

/** A row of tabs: one of a few views of the same object. */
export function Tabs<T extends string>({ value, onChange, tabs }: {
  value: T;
  onChange: (next: T) => void;
  tabs: Array<{ id: T; label: React.ReactNode; testId?: string }>;
}): React.ReactElement {
  return (
    <div className="seg" role="tablist">
      {tabs.map((tab) => (
        <button
          key={tab.id}
          type="button"
          role="tab"
          aria-selected={value === tab.id}
          data-testid={tab.testId}
          className={`seg-btn ${value === tab.id ? 'is-on' : ''}`}
          onClick={() => onChange(tab.id)}
        >
          {tab.label}
        </button>
      ))}
    </div>
  );
}

/** A titled box on a page about one object: its facts, or one of its lists. */
export const Panel: React.FC<{ title: React.ReactNode; right?: React.ReactNode; children: React.ReactNode; testId?: string }> = ({ title, right, children, testId }) => (
  <section className="panel" data-testid={testId}>
    <div className="panel-head">
      <h2>{title}</h2>
      {right && <div className="row-gap">{right}</div>}
    </div>
    <div className="panel-body">{children}</div>
  </section>
);

/** Facts as label and value, two to a line. */
export const Pairs: React.FC<{ children: React.ReactNode }> = ({ children }) => <dl className="pairs">{children}</dl>;

export const Pair: React.FC<{ label: React.ReactNode; children: React.ReactNode; wide?: boolean; testId?: string }> = ({ label, children, wide, testId }) => (
  <div className={`pair ${wide ? 'is-wide' : ''}`}>
    <dt>{label}</dt>
    <dd data-testid={testId}>{children}</dd>
  </div>
);

/** A file's size in the unit it is read in. */
export function fileSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  return bytes < 1024 * 1024 ? `${(bytes / 1024).toFixed(1)} KB` : `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}
