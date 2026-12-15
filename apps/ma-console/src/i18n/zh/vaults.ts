// Vaults page. Also holds what it shares with the Memory and Skills pages.
const vaults: Record<string, string> = {
  // vault list
  'New Vault': '新建凭据库',
  'No vaults yet.': '还没有凭据库。',
  archived: '已归档',
  Credentials: '凭据',
  // credentials of a vault
  'Connect OAuth': '连接 OAuth',
  'Add Credential': '添加凭据',
  Scope: '适用范围',
  'No credentials yet.': '还没有凭据。',
  'needs reauth': '需重新授权',
  'Refreshing...': '刷新中…',
  Reconnect: '重新连接',
  environment_variable: '环境变量',
  static_bearer: '静态 Bearer 令牌',
  mcp_oauth: 'MCP OAuth',
  // limited and unrestricted (networking scope) are in environments.ts
  // new vault
  'Metadata JSON': '元数据（JSON）',
  'Metadata must be a JSON object of string values.': '元数据必须是 JSON 对象，且值都是字符串。',
  'Metadata key "{k}" must have a string value.': '元数据中“{k}”的值必须是字符串。',
  // add credential
  'Sessions that use this credential will not start: it must stay outside the sandbox, which {sandbox} sandboxes cannot do. It needs MicroSandbox.': '用了这条凭据的会话启动不了：这类凭据要留在沙箱外面，{sandbox} 沙箱做不到。需要 MicroSandbox。',
  'Name (optional)': '名称（可选）',
  'Secret Name (env var)': '密钥名称（环境变量名）',
  'Secret Value (write-only)': '密钥值（保存后不可查看）',
  'Allowed Hosts (comma separated)': '允许访问的主机（用逗号分隔）',
  'Inject in header': '注入请求头',
  'Inject in body': '注入请求体',
  'MCP Server URL': 'MCP 服务器 URL',
  'Bearer Token (write-only)': 'Bearer 令牌（保存后不可查看）',
  'Access Token (write-only)': '访问令牌（保存后不可查看）',
  // connect OAuth
  'Connect MCP OAuth': '连接 MCP OAuth',
  'Authorization link (valid for 10 minutes):': '授权链接（10 分钟内有效）：',
  'Unsafe authorization URL scheme rejected: {url}': '授权链接的协议不安全，已拦截：{url}',
  'Open the link to authorize, then refresh the credentials of this vault.': '打开链接完成授权，然后刷新这个凭据库的凭据。',
  'Client ID (optional if statically registered)': 'Client ID（已预先注册的可不填）',
  'Redirect URI (optional)': '重定向 URI（可选）',
  'Scopes (optional space-separated)': '权限范围（可选，用空格分隔）',
  'Start OAuth': '开始授权',
  // errors
  'Failed to load vaults': '加载凭据库失败',
  'Failed to load credentials': '加载凭据失败',
  'Failed to create vault': '创建凭据库失败',
  'Failed to archive vault': '归档凭据库失败',
  'Failed to delete vault': '删除凭据库失败',
  'Failed to add credential': '添加凭据失败',
  'Failed to archive credential': '归档凭据失败',
  'Failed to delete credential': '删除凭据失败',
  'Failed to refresh OAuth token': '刷新 OAuth 令牌失败',
  'Failed to start OAuth flow': '发起 OAuth 授权失败',
  'Starting...##oauth': '正在发起…',
  'Client ID': 'Client ID',
  Scopes: '权限范围',
  Expires: '过期时间',
  Secret: '密钥',
  'MCP server': 'MCP 服务器',
  Metadata: '元数据',
};

export default vaults;
