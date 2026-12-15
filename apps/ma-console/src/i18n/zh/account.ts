// The Account & Keys page: the signed-in account, workspaces, members and API keys.
const account: Record<string, string> = {
  'Failed to load workspace details': '加载工作区信息失败',
  'Failed to create workspace': '创建工作区失败',
  'Failed to add member': '添加成员失败',
  'Failed to create API key': '创建 API 密钥失败',
  'Failed to revoke API key': '吊销 API 密钥失败',
  // account
  'Current Account': '当前账号',
  'Email:': '邮箱：',
  'User ID:': '用户 ID：',
  'Active Workspace:': '当前工作区：',
  'Role:': '角色：',
  // roles and statuses the server sends
  owner: '所有者',
  admin: '管理员',
  member: '成员',
  active: '正常',
  revoked: '已吊销',
  // workspaces
  Workspaces: '工作区',
  'New workspace name': '新工作区名称',
  'Create Workspace': '创建工作区',
  'Workspace ID': '工作区 ID',
  Role: '角色',
  Switch: '切换',
  // members
  'Workspace Members ({name})': '工作区成员（{name}）',
  'Member email': '成员邮箱',
  'Member role': '成员角色',
  'Add Member': '添加成员',
  'User ID': '用户 ID',
  // API keys
  'API Keys ({name})': 'API 密钥（{name}）',
  'API key name': 'API 密钥名称',
  'Key label (e.g. sdk-dev)': '密钥名称（如 sdk-dev）',
  'Create API Key': '创建密钥',
  'Save this API key now — it will not be shown again:': '请立即保存这个 API 密钥，之后不会再显示：',
  'Copy Key': '复制密钥',
  'Key ID': '密钥 ID',
  Prefix: '前缀',
  'No API keys created for this workspace yet.': '这个工作区还没有 API 密钥。',
  Revoke: '吊销',
  'active##current': '当前',
};

export default account;
