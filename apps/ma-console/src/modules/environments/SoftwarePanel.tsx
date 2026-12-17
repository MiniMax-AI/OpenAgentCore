import React from 'react';
import type { Environment, EnvironmentBuild, EnvironmentPackages } from '../../core/types';
import { t } from '../../core/i18n';
import { IdChip, Pair, Pairs, Panel } from '../ui/controls';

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

/** The build new sessions start from, and what it found installed. */
export const ActiveBuildPanel: React.FC<{ build: EnvironmentBuild }> = ({ build }) => {
  const found = build.installed?.packages || [];
  return (
    <Panel title={t('Active build')} right={<IdChip id={build.id} />} testId="env-detail-active-build">
      {(build.installed?.os || found.length > 0) && (
        <Pairs>
          {build.installed?.os && <Pair label={t('Operating system')} testId="env-detail-os" wide>{build.installed.os}</Pair>}
          {MANAGERS.filter((m) => found.some((p) => p.manager === m)).map((m) => (
            <Pair key={m} label={<span className="mono">{m}</span>} wide>
              <span className="chip-row">
                {found.filter((p) => p.manager === m).map((p) => (
                  <span key={p.name} className="badge is-mono" data-testid={`env-detail-installed-${p.name}`}>{p.name} {p.version}</span>
                ))}
              </span>
            </Pair>
          ))}
        </Pairs>
      )}
    </Panel>
  );
};

/** What each sandbox of the environment is given besides its software: CPUs, memory and variables. */
export const SandboxPanel: React.FC<{ config?: Environment['config'] }> = ({ config }) => {
  const res = config?.resources || {};
  const vars = Object.entries(config?.env || {});
  return (
    <>
      {res.cpus || res.memory_mib ? (
        <Panel title={t('Resources##sandbox')} testId="env-detail-resources">
          <Pairs>
            {res.cpus ? <Pair label={t('CPUs')} testId="env-detail-cpus">{res.cpus}</Pair> : null}
            {res.memory_mib ? <Pair label={t('Memory')} testId="env-detail-memory">{res.memory_mib} MiB</Pair> : null}
          </Pairs>
        </Panel>
      ) : null}
      {vars.length > 0 && (
        <Panel title={t('Environment variables')} testId="env-detail-env">
          <Pairs>
            {vars.map(([name, value]) => (
              <Pair key={name} label={<span className="mono">{name}</span>} wide>
                <span className="mono" data-testid={`env-detail-var-${name}`}>{value}</span>
              </Pair>
            ))}
          </Pairs>
        </Panel>
      )}
    </>
  );
};
