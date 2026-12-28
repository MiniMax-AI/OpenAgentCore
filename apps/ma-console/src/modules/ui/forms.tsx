import React, { useState } from 'react';
import { t } from '../../core/i18n';
import { PageHead } from './controls';
import { Icon } from './icons';

/**
 * A form that is a page of its own: a column of cards, and a bar at the bottom of
 * the page that stays in sight with Cancel and the button that saves.
 */
export const FormPage: React.FC<{
  title: React.ReactNode;
  onCancel: () => void;
  onSubmit: (e: React.FormEvent) => void;
  submitLabel: string;
  submitTestId?: string;
  busy?: boolean;
  error?: string;
  // Under the title: what the page is editing.
  under?: React.ReactNode;
  // What the form answered with, when saving does not leave the page.
  notice?: React.ReactNode;
  children: React.ReactNode;
}> = ({ title, onCancel, onSubmit, submitLabel, submitTestId, busy, error, under, notice, children }) => (
  <form className="form-page" onSubmit={onSubmit}>
    <div className="form-col">
      <PageHead title={title} onBack={onCancel} under={under} />
      {error && <div className="alert alert-error" role="alert" data-testid="form-error">{error}</div>}
      {notice}
      <div className="form-cards">{children}</div>
    </div>
    <div className="form-bar">
      <div className="form-col form-bar-inner">
        <button type="button" className="btn btn-quiet btn-lg" data-testid="form-cancel" disabled={busy} onClick={onCancel}>
          {t('Cancel')}
        </button>
        <button type="submit" className="btn btn-primary btn-lg" data-testid={submitTestId} disabled={busy}>
          {submitLabel}
        </button>
      </div>
    </div>
  </form>
);

/** One card of a form page. What the form is about needs no title: the page has it. */
export const FormCard: React.FC<{ title?: string; children: React.ReactNode }> = ({ title, children }) => (
  <section className="form-card">
    {title && <h2 className="form-card-title">{title}</h2>}
    <div className="form-rows">{children}</div>
  </section>
);

/** What most people never need, closed until asked for, or until a field in it needs mending. */
export const Fold: React.FC<{ children: React.ReactNode; testId?: string }> = ({ children, testId }) => (
  <details className="fold" data-testid={testId} onInvalidCapture={(e) => { e.currentTarget.open = true; }}>
    <summary>{t('Advanced')}</summary>
    <div className="fold-body">{children}</div>
  </details>
);

/** A part of a card with a heading of its own, set off by a rule. */
export const FormPart: React.FC<{ title: string; right?: React.ReactNode; children: React.ReactNode }> = ({ title, right, children }) => (
  <div className="form-part">
    <div className="form-part-head">
      <h3>{title}</h3>
      {right}
    </div>
    <div className="form-rows">{children}</div>
  </div>
);

/** A field: its label at the left, the control at the right, and what the choice does under it. */
export const FormRow: React.FC<{
  label: React.ReactNode;
  htmlFor?: string;
  required?: boolean;
  children: React.ReactNode;
}> = ({ label, htmlFor, required, children }) => (
  <div className="form-row">
    <label className="form-label" htmlFor={htmlFor}>
      {label}
      {required && <span className="form-req" aria-hidden="true">*</span>}
    </label>
    <div className="form-control">{children}</div>
  </div>
);

/** One of two or three ways, each a card; the chosen one is outlined and ticked. */
export function Choice<T extends string>({ label, value, onChange, options }: {
  label: string;
  value: T;
  onChange: (next: T) => void;
  options: Array<{ value: T; title: string; disabled?: boolean; testId?: string }>;
}): React.ReactElement {
  const name = React.useId();
  return (
    <fieldset className="choices" aria-label={label}>
      {options.map((opt) => (
        <label key={opt.value} className={`choice ${value === opt.value ? 'is-on' : ''} ${opt.disabled ? 'is-off' : ''}`}>
          <input
            type="radio"
            name={name}
            value={opt.value}
            data-testid={opt.testId}
            checked={value === opt.value}
            disabled={opt.disabled}
            onChange={() => onChange(opt.value)}
          />
          <span className="choice-title">{opt.title}</span>
          {value === opt.value && (
            <span className="choice-tick" aria-hidden="true">
              <Icon name="check" size={12} />
            </span>
          )}
        </label>
      ))}
    </fieldset>
  );
}

/** A list inside a form that has nothing in it yet. */
export const FormEmpty: React.FC<{ children: React.ReactNode }> = ({ children }) => <p className="form-empty">{children}</p>;

/** A small button that adds a row to a list inside a form. */
export const AddButton: React.FC<{ label: string; onClick: () => void; testId?: string }> = ({ label, onClick, testId }) => (
  <button type="button" className="btn btn-sm" data-testid={testId} onClick={onClick}>
    <Icon name="plus" size={14} />
    {label}
  </button>
);

/** Something to settle before the form can do its work. */
export const FormAlert: React.FC<{ children: React.ReactNode; testId?: string }> = ({ children, testId }) => (
  <div className="alert alert-warn" data-testid={testId}>
    <Icon name="alert" />
    <span>{children}</span>
  </div>
);

/** A text field that offers values to pick from under it, and takes any other text typed. */
export const Suggest: React.FC<{
  id?: string;
  testId?: string;
  value: string;
  onChange: (value: string) => void;
  options: Array<{ value: string }>;
  required?: boolean;
  className?: string;
}> = ({ id, testId, value, onChange, options, required, className = 'input mono' }) => {
  const [open, setOpen] = useState(false);
  const [at, setAt] = useState(-1);
  const typed = value.trim().toLowerCase();
  // A value that is one of the options has been picked: the whole list is offered again.
  const picked = options.some((o) => o.value === value);
  const shown = options.filter((o) => picked || o.value.toLowerCase().includes(typed)).slice(0, 50);
  const pick = (v: string) => {
    onChange(v);
    setOpen(false);
    setAt(-1);
  };
  const onKey = (e: React.KeyboardEvent) => {
    if (e.key === 'Escape') {
      setOpen(false);
    } else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      if (shown.length === 0) return;
      e.preventDefault();
      setOpen(true);
      setAt((cur) => (cur + (e.key === 'ArrowDown' ? 1 : shown.length - 1) + (cur < 0 && e.key === 'ArrowUp' ? 1 : 0)) % shown.length);
    } else if (e.key === 'Enter' && open && shown[at]) {
      e.preventDefault();
      pick(shown[at].value);
    }
  };
  return (
    <div className="suggest">
      <input id={id} data-testid={testId} className={className} value={value} required={required} autoComplete="off"
        role="combobox" aria-expanded={open && shown.length > 0} aria-autocomplete="list"
        onChange={(e) => { onChange(e.target.value); setOpen(true); setAt(-1); }}
        onFocus={() => setOpen(true)} onBlur={() => setOpen(false)} onKeyDown={onKey} />
      {open && shown.length > 0 && (
        <div className="suggest-menu" role="listbox">
          {shown.map((o, i) => (
            <button key={o.value} type="button" role="option" tabIndex={-1} aria-selected={i === at}
              className={`menu-item ${i === at ? 'is-on' : ''}`} data-testid={testId ? `${testId}-option` : undefined}
              // Before the field loses focus and the list closes under the pointer.
              onMouseDown={(e) => { e.preventDefault(); pick(o.value); }}>
              <span className="mono">{o.value}</span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
};
