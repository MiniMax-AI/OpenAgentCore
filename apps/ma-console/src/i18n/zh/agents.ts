// Filled in with the page's texts.
const agents: Record<string, string> = {
  'Run commands and edit files': '运行命令、编辑文件',
  'Read web pages': '读取网页',
  'Custom tools (JSON)': '自定义工具（JSON）',
  // list
  'New Agent': '新建智能体',
  Harness: 'Harness',
  'Fallback model': '备用模型',
  'Default ({name})': '默认（{name}）',
  '{id} (now {version})': '{id}（当前 {version}）',
  '{name} (not available)': '{name}（不可用）',
  Tools: '工具',
  'No agents yet.': '还没有智能体。',
  archived: '已归档',
  'Failed to load agents': '加载智能体失败',
  'Failed to save agent': '保存智能体失败',
  'Failed to archive agent': '归档智能体失败',
  // credentials
  'Failed to make the link': '生成链接失败',
  'Whoever opens this link can enter the missing values, once, within 30 minutes:': '打开这个链接就能填入缺少的值，只能用一次，30 分钟内有效：',
  'The link expired unused.': '链接过期了，没有被用过。',
  'set##credential': '已填',
  missing: '缺少',
  vault: '凭据库',
  // the page a connect link opens
  'This link has been used or has expired. Ask for a new one.': '这个链接已经用过或者过期了，请重新要一个。',
  'Too many attempts. Try again in a minute.': '尝试次数太多，请一分钟后再试。',
  'Saved. You can close this page.': '已保存，可以关掉这个页面了。',
  'Sent only to {hosts}': '只会发给 {hosts}',
  // form
  'Edit {name} (v{version})': '编辑 {name}（v{version}）',
  'Built-in tools': '内置工具',
  'Tool permission': '工具权限',
  always_allow: '始终允许',
  always_ask: '每次询问',
  'MCP servers': 'MCP 服务器',
  'pinned v{version}': '固定 v{version}',
  'latest v{version}': '最新 v{version}',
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
