import React from 'react';
import type { Environment, EnvironmentPackages } from '../../core/types';
import { t } from '../../core/i18n';
import { Pair, Pairs, Panel } from '../ui/controls';

export const MANAGERS = ['apt', 'cargo', 'gem', 'go', 'npm', 'pip'] as const;

/** The software an environment's config asks for: its image, its packages, and the script each new sandbox runs. */
export const SoftwarePanel: React.FC<{ config?: Environment['config'] }> = ({ config }) => {
  const pkgs = (config?.packages || {}) as EnvironmentPackages;
  const managers = MANAGERS.filter((m) => (pkgs[m] || []).length > 0);
  const baseImage = config?.from_image || '';
  const setup = config?.setup || '';
  if (managers.length === 0 && !baseImage && !setup) return null;
  return (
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
  );
};
