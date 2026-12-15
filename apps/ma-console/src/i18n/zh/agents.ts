// Filled in with the page's texts.
const agents: Record<string, string> = {
  // list
  'New Agent': '新建 Agent',
  Harness: 'Harness',
  Tools: '工具',
  'No agents yet.': '还没有 Agent。',
  default: '默认',
  archived: '已归档',
  'Failed to load agents': '加载 Agent 失败',
  'Failed to save agent': '保存 Agent 失败',
  'Failed to archive agent': '归档 Agent 失败',
  // form
  'Edit Agent': '编辑 Agent',
  'Edit {name} (v{version})': '编辑 {name}（v{version}）',
  'System Prompt': '系统提示词',
  'Built-in tools': '内置工具',
  'Tool permission': '工具权限',
  always_allow: '始终允许',
  always_ask: '每次询问',
  'MCP servers': 'MCP 服务器',
  'Skills (optional)': '技能（可选）',
  'pinned v{version}': '固定 v{version}',
  'latest v{version}': '最新 v{version}',
  'Custom Tools JSON (optional array)': '自定义工具 JSON（数组，可选）',
  'Save New Version': '保存为新版本',
  // form checks
  'MCP server #{n}: name is required.': '第 {n} 个 MCP 服务器没有填名称。',
  'MCP server #{n}: name must be at most 255 characters.': '第 {n} 个 MCP 服务器的名称不能超过 255 个字符。',
  'Duplicate MCP server name "{name}".': 'MCP 服务器名称“{name}”重复了。',
  'MCP server "{name}": invalid URL.': 'MCP 服务器“{name}”的 URL 无效。',
  'MCP server "{name}": URL must use http:// or https://.': 'MCP 服务器“{name}”的 URL 必须以 http:// 或 https:// 开头。',
  'Custom tools JSON must be a valid JSON array.': '自定义工具必须是合法的 JSON 数组。',
  'Custom tools JSON must be an array.': '自定义工具 JSON 必须是数组。',
  'Custom tool #{n} must be an object with "type": "custom".': '第 {n} 个自定义工具必须是带 "type": "custom" 的对象。',
};

export default agents;
