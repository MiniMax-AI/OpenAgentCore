import shell from './shell';
import common from './common';
import sessions from './sessions';
import agents from './agents';
import environments from './environments';
import models from './models';
import vaults from './vaults';
import memory from './memory';
import skills from './skills';
import templates from './templates';
import files from './files';
import automations from './automations';
import webhooks from './webhooks';
import edge from './edge';
import traces from './traces';
import cluster from './cluster';
import usage from './usage';
import start from './start';
import account from './account';
import workspaces from './workspaces';
import app from './app';
import server from './server';

// One file per part of the Console; common.ts holds what many pages share and shell.ts
// starts with the glossary. scripts/check-i18n.mjs fails when two files translate one
// text differently, or when a text passed to t() has no translation.
export const parts: Record<string, Record<string, string>> = {
  shell,
  common,
  sessions,
  agents,
  environments,
  models,
  vaults,
  memory,
  skills,
  templates,
  files,
  automations,
  webhooks,
  edge,
  traces,
  cluster,
  usage,
  start,
  account,
  workspaces,
  app,
  server,
};

const zh: Record<string, string> = Object.assign({}, ...Object.values(parts));

export default zh;
