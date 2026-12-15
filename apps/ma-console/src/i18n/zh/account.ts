// The Account & Keys page: the signed-in account, and the members and API keys of the workspace it is in.
const account: Record<string, string> = {
  'Failed to load workspace details': '加载工作区信息失败',
  'Failed to add member': '添加成员失败',
  'Failed to create API key': '创建 API 密钥失败',
  'Failed to revoke API key': '吊销 API 密钥失败',
  // account
  Account: '账号',
  'Email:': '邮箱：',
  'User ID:': '用户 ID：',
  'Workspace:': '工作区：',
  'Role:': '角色：',
  // roles and statuses the server sends
  owner: '所有者',
  admin: '管理员',
  member: '成员',
  active: '正常',
  revoked: '已吊销',
  // members
  'Members ({name})': '成员（{name}）',
  'Members of this workspace administer the installation.': '这个工作区的成员都是管理员。',
  Role: '角色',
  'Member email': '成员邮箱',
  'Member role': '成员角色',
  'User ID': '用户 ID',
  // API keys
  'API Keys ({name})': 'API 密钥（{name}）',
  'Keys of this workspace are administrator keys. To give someone else access, create a workspace for them under Workspaces.': '这个工作区的密钥是管理员密钥。要给别人开通使用，请到“工作区”页为对方新建一个工作区。',
  'API key name': 'API 密钥名称',
  'API key, shown once:': 'API 密钥，只显示这一次：',
  'Copy Key': '复制密钥',
  'Key ID': '密钥 ID',
  Prefix: '前缀',
  'No API keys yet.': '还没有 API 密钥。',
  Revoke: '吊销',
};

export default account;
