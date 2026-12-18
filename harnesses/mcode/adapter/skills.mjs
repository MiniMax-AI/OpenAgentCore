// Skills (skills.v1). An agent's skills reach the model through the core's own skill mechanism: a
// <available_skills> catalog in the system prompt (planPromptSkillCatalog), and the core's `skill`
// tool (LocalSkillTool) that returns a skill's SKILL.md and its mount location on demand. OAC
// stores, mounts and lists the skills for every engine; the adapter only reads what it is given.

// The agent's skill records, fetched once per drive. Each record carries the SKILL.md body
// (skillMd) and where the dispatcher mounts the skill's files (mount_path).
export async function getSkillRecords(drive, agent) {
  if (drive.skillRecords) return drive.skillRecords;
  const refs = (Array.isArray(agent?.skills) ? agent.skills : [])
    .map((s) => ({ name: s.name || s.skill_id, ...(s.version !== undefined ? { version: String(s.version) } : {}) }))
    .filter((r) => r.name);
  const recs = refs.length > 0 ? await drive.ports.skills.getSkills(refs).catch(() => []) : [];
  drive.skillRecords = Array.isArray(recs) ? recs : [];
  return drive.skillRecords;
}

// A LocalSkillReader for the core's skill tool: one skill's body and its mount location by name.
export function createSkillReader(records) {
  const byName = new Map((records || []).map((r) => [r.name, r]));
  return {
    readSkill: async (name) => {
      const rec = byName.get(name);
      if (!rec) return undefined;
      return { content: rec.skillMd ?? '', location: rec.mount_path ?? '', sourceKind: 'oac' };
    },
  };
}

// The <available_skills> catalog and any availability notice for the system prompt, rendered by the
// core from the skill entries. With no skills it is empty.
export async function planSkillCatalog(H, { records, sessionId, turnId, systemPrompt, contextWindowTokens, firstTurn }) {
  if (!records || records.length === 0) return { catalog: '', notice: undefined };
  const plan = await H.planPromptSkillCatalog({
    sessionId,
    turnId,
    entries: records.map((r) => ({ name: r.name, description: r.description, builtin: false })),
    contextWindowTokens,
    commit: true,
    freeze: true,
    nowMs: Date.now(),
    firstTurn,
    historyHasNotice: () => false,
    promptFacts: {
      corePrompt: systemPrompt,
      basePrompt: '',
      sessionPrompt: '',
      globalInstructions: '',
      projectInstructions: '',
      interactiveSurface: true,
      runtimeRules: { harness: '', responseStyle: '', preamble: '' },
      environment: { entries: [], rules: [] },
      skillsCatalog: '',
    },
  });
  return { catalog: plan.catalog, notice: plan.notice };
}
