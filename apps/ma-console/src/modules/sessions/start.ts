import type { ConsoleAPI } from '../../core/api';
import type { Agent, Environment } from '../../core/types';

/** The environment a first session runs in; a space without one gets one named after the agent. */
export async function environmentFor(api: ConsoleAPI, environments: Environment[], agent: Agent): Promise<string> {
  const environment = environments[0] || (await api.createEnvironment({ name: agent.name, networking: { type: 'unrestricted' } }));
  return environment.id;
}

/** A session's title, from its first message. */
export const titleOf = (text: string): string => (text.length > 60 ? `${text.slice(0, 57)}...` : text);
