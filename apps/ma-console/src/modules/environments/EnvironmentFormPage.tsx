import React, { useEffect, useRef, useState } from 'react';
import { APIRequestError, type Environment, type EnvironmentNetworking, type EnvironmentPackages, type EnvironmentResources } from '../../core/types';
import { t } from '../../core/i18n';
import { useSandbox } from '../../core/sandbox';
import { useAuth } from '../auth/AuthContext';
import { IdChip, Switch } from '../ui/controls';
import { AddButton, Choice, FormAlert, FormCard, FormPage, FormRow } from '../ui/forms';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

/** Create an environment or change one: a page of numbered cards. */
export const EnvironmentFormPage: React.FC<{ envId?: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ envId, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  useLeaveOnSpaceChange(navigate, '/environments');
  const back = envId ? `/environments/${encodeURIComponent(envId)}` : '/environments';

  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [envType, setEnvType] = useState<'cloud' | 'self_hosted'>('cloud');
  const [edgePool, setEdgePool] = useState('');
  const [netType, setNetType] = useState<'unrestricted' | 'limited'>('unrestricted');
  const sandbox = useSandbox();
  const noLimited = sandbox != null && !sandbox.limitedNetworking;
  const [allowMcpServers, setAllowMcpServers] = useState(true);
  const [allowedHostsText, setAllowedHostsText] = useState('');
  const [allowPkgManagers, setAllowPkgManagers] = useState(false);
  const [baseImage, setBaseImage] = useState('');
  const [aptText, setAptText] = useState('');
  const [npmText, setNpmText] = useState('');
  const [pipText, setPipText] = useState('');
  const [setup, setSetup] = useState('');
  const [cpus, setCpus] = useState('');
  const [memory, setMemory] = useState('');
  const [vars, setVars] = useState<Array<{ id: number; name: string; value: string }>>([]);
  const nextVarId = useRef(1);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const { data: editing, error: loadError, loading } = useLoad<Environment | null>(
    () => (envId ? api.getEnvironment(envId) : Promise.resolve(null)),
    t('Failed to load environments'),
    [api, envId],
  );

  // The form takes the environment's current settings.
  useEffect(() => {
    const env = editing;
    if (!env) return;
    setName(env.name);
    setDescription(env.description || '');
    setEnvType((env.config?.type || env.kind) === 'self_hosted' ? 'self_hosted' : 'cloud');
    setEdgePool(env.config?.edge_pool || '');
    const nw = env.networking || { type: 'limited' };
    const isUnr = nw.type === 'unrestricted';
    setNetType(isUnr ? 'unrestricted' : 'limited');
    setAllowMcpServers(isUnr ? nw.allow_mcp_servers !== false : nw.allow_mcp_servers === true);
    setAllowedHostsText((nw.allowed_hosts || []).join('\n'));
    setAllowPkgManagers(nw.allow_package_managers === true);
    setBaseImage(env.config?.from_image || '');
    const pkgs = env.config?.packages || {};
    setAptText((pkgs.apt || []).join(', '));
    setNpmText((pkgs.npm || []).join(', '));
    setPipText((pkgs.pip || []).join(', '));
    setSetup(env.config?.setup || '');
    setCpus(env.config?.resources?.cpus ? String(env.config.resources.cpus) : '');
    setMemory(env.config?.resources?.memory_mib ? String(env.config.resources.memory_mib) : '');
    setVars(Object.entries(env.config?.env || {}).map(([name, value]) => ({ id: nextVarId.current++, name, value })));
  }, [editing]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    const startEpoch = epochRef.current;
    // The server checks the values; a name given twice or not at all is only seen here.
    const env: Record<string, string> = {};
    for (const v of vars) {
      const key = v.name.trim();
      if (!key && !v.value) continue;
      if (!key || key in env) {
        setFormError(t('Each variable needs a name of its own.'));
        return;
      }
      env[key] = v.value;
    }
    const resources: EnvironmentResources = {
      ...(cpus.trim() ? { cpus: Number(cpus) } : {}),
      ...(memory.trim() ? { memory_mib: Number(memory) } : {}),
    };
    setSaving(true);
    setFormError('');
    try {
      const hosts = allowedHostsText
        .split(/[\n,]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const networking: EnvironmentNetworking =
        netType === 'unrestricted'
          ? { type: 'unrestricted', allow_mcp_servers: allowMcpServers, allow_package_managers: allowPkgManagers }
          : { type: 'limited', allowed_hosts: hosts, allow_mcp_servers: allowMcpServers, allow_package_managers: allowPkgManagers };
      const splitPkgs = (txt: string) => txt.split(/[\n,]/).map((s) => s.trim()).filter(Boolean);
      const apt = splitPkgs(aptText);
      const npm = splitPkgs(npmText);
      const pip = splitPkgs(pipText);
      const existingPkgs = editing?.config?.packages;
      const mergedPkgs: EnvironmentPackages = {
        ...(existingPkgs?.cargo?.length ? { cargo: existingPkgs.cargo } : {}),
        ...(existingPkgs?.gem?.length ? { gem: existingPkgs.gem } : {}),
        ...(existingPkgs?.go?.length ? { go: existingPkgs.go } : {}),
        ...(apt.length ? { apt } : {}),
        ...(npm.length ? { npm } : {}),
        ...(pip.length ? { pip } : {}),
      };
      const pkgs: EnvironmentPackages | undefined =
        Object.keys(mergedPkgs).length > 0 ? mergedPkgs : undefined;

      if (editing) {
        await api.updateEnvironment(editing.id, {
          name: name.trim(),
          description: description.trim(),
          envType,
          edge_pool: envType === 'self_hosted' ? edgePool.trim() : '',
          networking,
          from_image: baseImage.trim(),
          packages: pkgs ?? null,
          setup,
          resources,
          env,
          baseConfig: editing.config as unknown as Record<string, unknown>,
        });
      } else {
        await api.createEnvironment({
          name: name.trim(),
          description: description.trim(),
          envType,
          edge_pool: envType === 'self_hosted' ? edgePool.trim() : undefined,
          networking,
          from_image: baseImage.trim(),
          packages: pkgs,
          setup,
          resources,
          env,
        });
      }
      if (epochRef.current !== startEpoch) return;
      navigate(back);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save environment'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

  if (envId && !editing) {
    return loadError && !loading ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }

  return (
    <FormPage
      title={editing ? t('Edit {name}', { name: editing.name }) : t('New Environment')}
      under={editing && <IdChip id={editing.id} />}
      onCancel={() => navigate(back)}
      onSubmit={submit}
      submitLabel={saving ? t('Saving...') : t('Save')}
      submitTestId="env-submit"
      busy={saving}
      error={formError}
    >
      <FormCard n={1} title={t('Basic info')}>
        <FormRow label={t('Name')} htmlFor="env-name" required>
          <input id="env-name" data-testid="env-name" className="input" required value={name} onChange={(e) => setName(e.target.value)} />
        </FormRow>
        <FormRow label={t('Description')} htmlFor="env-desc">
          <textarea id="env-desc" data-testid="env-desc" className="textarea" style={{ minHeight: 56 }} value={description} onChange={(e) => setDescription(e.target.value)} />
        </FormRow>
        <FormRow label={t('Runtime')}>
          <Choice
            label={t('Runtime')}
            value={envType}
            onChange={setEnvType}
            options={[
              { value: 'cloud', title: t('cloud'), note: t('Sandboxes run by this installation.'), testId: 'env-type-cloud' },
              { value: 'self_hosted', title: t('self_hosted'), note: t('Sandboxes run by an edge dispatcher.'), testId: 'env-type-self_hosted' },
            ]}
          />
        </FormRow>
        {envType === 'self_hosted' && (
          <FormRow label={t('Edge Pool (optional)')} htmlFor="env-edge-pool">
            <input id="env-edge-pool" data-testid="env-edge-pool" className="input" maxLength={128} value={edgePool} onChange={(e) => setEdgePool(e.target.value)} />
          </FormRow>
        )}
      </FormCard>

      <FormCard n={2} title={t('Software')}>
        {/* An E2B sandbox starts from a template of the account, not from an image. */}
        {(sandbox?.provider !== 'e2b' || envType !== 'cloud' || baseImage) && (
          <FormRow label={t('Base image')} htmlFor="env-base-image">
            <input id="env-base-image" data-testid="env-base-image" className="input mono" placeholder="python:3.12" value={baseImage} onChange={(e) => setBaseImage(e.target.value)} />
            <p className="field-note">{t('Needs Node.js 22 or later. Empty: the image of this installation.')}</p>
          </FormRow>
        )}
        {(['apt', 'npm', 'pip'] as const).map((mgr) => (
          <FormRow key={mgr} label={<span className="mono">{mgr}</span>} htmlFor={`env-pkg-${mgr}`}>
            <input
              id={`env-pkg-${mgr}`}
              data-testid={`env-pkg-${mgr}`}
              className="input mono"
              placeholder={mgr === 'apt' ? 'jq, curl' : mgr === 'npm' ? 'tsx' : 'pandas'}
              value={mgr === 'apt' ? aptText : mgr === 'npm' ? npmText : pipText}
              onChange={(e) => (mgr === 'apt' ? setAptText : mgr === 'npm' ? setNpmText : setPipText)(e.target.value)}
            />
            {mgr === 'pip' && <p className="field-note">{t('Saving a change to the software starts a build.')}</p>}
          </FormRow>
        ))}
        <FormRow label={t('Run in each new sandbox')} htmlFor="env-setup">
          <textarea id="env-setup" data-testid="env-setup" className="textarea mono" spellCheck={false} value={setup} onChange={(e) => setSetup(e.target.value)} />
        </FormRow>
      </FormCard>

      <FormCard n={3} title={t('Resources##sandbox')}>
        <FormRow label={t('CPUs')} htmlFor="env-cpus">
          <input id="env-cpus" data-testid="env-cpus" className="input" type="number" min={1} max={sandbox?.maxResources?.cpus} step={1} placeholder={t('Default')} value={cpus} onChange={(e) => setCpus(e.target.value)} />
        </FormRow>
        <FormRow label={t('Memory (MiB)')} htmlFor="env-memory">
          <input id="env-memory" data-testid="env-memory" className="input" type="number" min={1} max={sandbox?.maxResources?.memory_mib} step={1} placeholder={t('Default')} value={memory} onChange={(e) => setMemory(e.target.value)} />
        </FormRow>
      </FormCard>

      <FormCard n={4} title={t('Environment variables')}>
        {vars.length > 0 && (
          <div className="form-list">
            {vars.map((v, idx) => (
              <div key={v.id} className="form-list-row">
                <input
                  type="text"
                  data-testid={`env-var-name-${idx}`}
                  className="input mono"
                  aria-label={t('Variable name')}
                  placeholder="REGION"
                  spellCheck={false}
                  value={v.name}
                  onChange={(e) => setVars((prev) => prev.map((r) => (r.id === v.id ? { ...r, name: e.target.value } : r)))}
                />
                <input
                  type="text"
                  data-testid={`env-var-value-${idx}`}
                  className="input mono"
                  style={{ flexGrow: 2 }}
                  aria-label={t('Value')}
                  spellCheck={false}
                  value={v.value}
                  onChange={(e) => setVars((prev) => prev.map((r) => (r.id === v.id ? { ...r, value: e.target.value } : r)))}
                />
                <button
                  type="button"
                  data-testid={`env-var-remove-${idx}`}
                  className="icon-btn is-danger"
                  aria-label={t('Remove')}
                  title={t('Remove')}
                  onClick={() => setVars((prev) => prev.filter((r) => r.id !== v.id))}
                >
                  <Icon name="trash" />
                </button>
              </div>
            ))}
          </div>
        )}
        <div>
          <AddButton testId="env-add-var" label={t('Add')} onClick={() => setVars((prev) => [...prev, { id: nextVarId.current++, name: '', value: '' }])} />
        </div>
      </FormCard>

      <FormCard n={5} title={t('Networking')}>
        {noLimited && (
          <FormAlert testId="env-net-note">
            {netType === 'limited'
              ? t('Sessions in this environment will not start: {sandbox} sandboxes cannot restrict network access. Choose unrestricted, or run MicroSandbox.', { sandbox: sandbox.label })
              : t('Limited is not available: {sandbox} sandboxes cannot restrict network access.', { sandbox: sandbox.label })}
          </FormAlert>
        )}
        <Choice
          label={t('Networking')}
          value={netType}
          onChange={(next) => {
            setNetType(next);
            setAllowMcpServers(next === 'unrestricted');
          }}
          options={[
            { value: 'unrestricted', title: t('unrestricted'), testId: 'env-net-unrestricted' },
            { value: 'limited', title: t('limited'), disabled: noLimited && netType !== 'limited', testId: 'env-net-limited' },
          ]}
        />
        {netType === 'limited' && (
          <FormRow label={t('Allowed Hosts (comma or newline separated)')} htmlFor="env-allowed-hosts">
            <textarea
              id="env-allowed-hosts"
              data-testid="env-allowed-hosts"
              className="textarea mono"
              placeholder="api.example.com&#10;*.github.com"
              value={allowedHostsText}
              onChange={(e) => setAllowedHostsText(e.target.value)}
            />
          </FormRow>
        )}
        <FormRow label={t('Allow remote MCP servers')} htmlFor="env-allow-mcp">
          <Switch id="env-allow-mcp" testId="env-allow-mcp" checked={allowMcpServers} onChange={setAllowMcpServers} />
        </FormRow>
        <FormRow label={t('Allow package managers at runtime')} htmlFor="env-allow-pkg">
          <Switch id="env-allow-pkg" testId="env-allow-pkg-managers" checked={allowPkgManagers} onChange={setAllowPkgManagers} />
        </FormRow>
      </FormCard>
    </FormPage>
  );
};
