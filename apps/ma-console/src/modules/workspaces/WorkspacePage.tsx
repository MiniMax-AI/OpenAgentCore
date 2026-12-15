import React, { useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import type { ModelName } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

const CLI_DOCS = 'https://github.com/MiniMax-AI/OpenAgentCore/blob/main/docs/cli.md';

// What a user needs to know about where they are: the workspace their key belongs to,
// the models it can use, and how the same key works outside the Console.
export const WorkspacePage: React.FC = () => {
  const { api, user, groups, currentGroupId, workspaceEpoch } = useAuth();
  const [models, setModels] = useState<ModelName[] | null>(null);

  useEffect(() => {
    let live = true;
    api.listModels().then(
      (res) => live && setModels(res.data || []),
      () => live && setModels([]),
    );
    return () => {
      live = false;
    };
  }, [api, workspaceEpoch]);

  const origin = window.location.origin;

  return (
    <div data-testid="workspace-page">
      <div className="page-header">
        <div>
          <h1 className="page-title">{t('Workspace##mine')}</h1>
          <p className="page-subtitle">
            {t('What you make in the Console belongs to this workspace. For another key or a workspace for someone else, ask the administrator of this installation.')}
          </p>
        </div>
      </div>

      <div className="card">
        <h2 className="card-title" data-testid="workspace-name">{groups.find((g) => g.group_id === currentGroupId)?.group_name || currentGroupId}</h2>
        <div><strong>{t('Workspace ID')}</strong> <span className="mono" data-testid="workspace-id">{currentGroupId}</span></div>
      </div>

      <div className="card">
        <h2 className="card-title">{t('Models')}</h2>
        {models !== null && models.length === 0 ? (
          <p data-testid="workspace-no-models">{t('No model is connected yet. Ask the administrator of this installation to connect one.')}</p>
        ) : (
          <>
            <p style={{ marginTop: 0 }}>{t('The administrator connects models for the whole installation. An agent uses one by its name.')}</p>
            <div className="table-wrap">
              <table data-testid="workspace-models-table">
                <thead>
                  <tr>
                    <th>{t('Name')}</th>
                    <th>{t('Model')}</th>
                    <th>{t('Protocol')}</th>
                  </tr>
                </thead>
                <tbody>
                  {(models || []).map((m) => (
                    <tr key={m.model_alias}>
                      <td className="mono">{m.model_alias}</td>
                      <td className="mono">{m.upstream_model}</td>
                      <td>{m.provider_type}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </div>

      <div className="card">
        <h2 className="card-title">{t('The same key outside the Console')}</h2>
        <p style={{ marginTop: 0 }}>
          {user
            ? t('An API key of this workspace works for the oac command and the API; the administrator has it. In the commands below, $KEY is that key.')
            : t('The API key you signed in with also works for the oac command and the API. In the commands below, $KEY is that key.')}
        </p>
        <div className="field">
          <label>{t('Command line')}</label>
          <pre className="pre-box" data-testid="workspace-cli">{`echo "$KEY" | oac login --key-stdin ${origin}\noac run 'Introduce yourself.'`}</pre>
          <p className="field-note">
            <a className="text-link" href={CLI_DOCS} target="_blank" rel="noreferrer">{t('How to get oac, and its other commands')}</a>
          </p>
        </div>
        <div className="field" style={{ marginBottom: 0 }}>
          <label>API</label>
          <pre className="pre-box" data-testid="workspace-api">{`curl ${origin}/v1/agents -H "x-api-key: $KEY"`}</pre>
        </div>
      </div>
    </div>
  );
};
