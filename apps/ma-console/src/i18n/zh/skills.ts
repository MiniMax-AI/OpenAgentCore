// Skills page. Also holds what it shares with the Files page.
const skills: Record<string, string> = {
  // skill list
  'Upload Skill': '上传技能',
  'Slug / ID': '标识名 / ID',
  'Latest Version': '最新版本',
  Source: '来源',
  'Loading skills...': '正在加载技能…',
  'No skills yet. Upload one with Upload Skill, then attach it to an agent.': '还没有技能。点“上传技能”上传一个，再添加到 Agent。',
  custom: '自定义',
  Versions: '版本',
  // upload
  'Slug (top-level dir name)': '标识名（顶层目录名）',
  'Derived from SKILL.md if blank': '留空则取自 SKILL.md',
  'Files (optional; used instead of the SKILL.md below)': '文件（可选；选了文件就不用下面的 SKILL.md）',
  'SKILL.md Content': 'SKILL.md 内容',
  'Uploading...': '上传中…',
  'Skill slug is required.': '请填写技能标识名。',
  // versions
  'Skill Versions': '技能版本',
  'Versions: {name}': '{name} 的版本',
  'Download ZIP': '下载 ZIP',
  'Publish New Version (SKILL.md)': '发布新版本（SKILL.md）',
  'Publish Version': '发布版本',
  // errors
  'Failed to load skills': '加载技能失败',
  'Failed to load versions': '加载版本失败',
  'Failed to create skill': '上传技能失败',
  'Failed to upload skill version': '发布技能版本失败',
  'Failed to download skill zip': '下载技能 ZIP 失败',
  'Failed to delete skill': '删除技能失败',
  'Failed to delete skill version': '删除技能版本失败',
};

export default skills;
