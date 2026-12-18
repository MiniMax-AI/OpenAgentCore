export async function getSkillRecords(drive, agent) {
  if (drive.skillRecords) return drive.skillRecords;
  const refs = (Array.isArray(agent?.skills) ? agent.skills : [])
    .map((s) => ({ name: s.name || s.skill_id, ...(s.version !== undefined ? { version: String(s.version) } : {}) }))
    .filter((r) => r.name);
  const recs = refs.length > 0 ? await drive.ports.skills.getSkills(refs).catch(() => []) : [];
  drive.skillRecords = Array.isArray(recs) ? recs : [];
  return drive.skillRecords;
}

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
