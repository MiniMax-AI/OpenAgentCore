// The Account & Keys page: the signed-in account, and the members and API keys of the workspace it is in.
const account: Record<string, string> = {
  'Failed to load workspace details': '加载工作区信息失败',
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
  // members
  'Workspace Members ({name})': '工作区成员（{name}）',
  'Members of this workspace are administrators of the installation.': '这个工作区的成员都是这套部署的管理员。',
  Role: '角色',
  'Member email': '成员邮箱',
  'Member role': '成员角色',
  'Add Member': '添加成员',
  'User ID': '用户 ID',
  // API keys
  'API Keys ({name})': 'API 密钥（{name}）',
  'A key of this workspace is an administrator key: it can change models and see the cluster. To give someone else access, create a workspace for them under Workspaces.': '这个工作区的密钥是管理员密钥，可以改模型、看集群。要给别人开通使用，请到“工作区”页为对方新建一个工作区。',
  'A key of this workspace signs its user in to the Console, the CLI and the API, and reaches this workspace only.': '拿着这个工作区的密钥，可以登录控制台、使用命令行和 API，但只能访问这一个工作区。',
  'API key name': 'API 密钥名称',
  'Key label (e.g. sdk-dev)': '密钥名称（如 sdk-dev）',
  'Create API Key': '创建密钥',
  'Save this API key now — it will not be shown again:': '请立即保存这个 API 密钥，之后不会再显示：',
  'Copy Key': '复制密钥',
  'Key ID': '密钥 ID',
  Prefix: '前缀',
  'No API keys created for this workspace yet.': '这个工作区还没有 API 密钥。',
  Revoke: '吊销',
};

export default account;
