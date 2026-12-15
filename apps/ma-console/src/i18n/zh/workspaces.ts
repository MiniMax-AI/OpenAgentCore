// The administrator's Workspaces page, and the page a user has about their own workspace.
const workspaces: Record<string, string> = {
  // the administrator's overview
  'One workspace per person or team. Its API key is their way in to the Console, the CLI and the API.': '每个人或每个团队用一个工作区。拿着工作区的 API 密钥，就能登录控制台、使用命令行和 API。',
  'Failed to load workspaces': '加载工作区列表失败',
  'Failed to create workspace': '创建工作区失败',
  'New workspace name': '新工作区名称',
  'Name, e.g. the person or the team': '名称，比如人名或团队名',
  'New workspace': '新建工作区',
  'Sign in with an administrator account to create a workspace or switch into one. An API key cannot.': '新建或切换工作区需要用管理员账号登录，API 密钥做不了。',
  '{name} is ready. Send its user this API key now — it will not be shown again:': '{name} 已创建。请现在就把这个 API 密钥发给使用者，之后不会再显示：',
  'They sign in at {address} under "API Key". The same key works for the CLI and the API.': '对方打开 {address}，选“API 密钥”登录。命令行和 API 也用这个密钥。',
  'Workspace ID': '工作区 ID',
  'Last activity': '最近活动',
  'Active time': '活跃时长',
  administrators: '管理员',
  'Its members and its API keys administer this installation.': '这个工作区的成员和 API 密钥可以管理整套部署。',
  current: '当前',
  Switch: '切换',
  // a user's own workspace
  'What you make in the Console belongs to this workspace. For another key or a workspace for someone else, ask the administrator of this installation.': '你在控制台里创建的东西都属于这个工作区。需要新的密钥，或者要给别人单独开一个工作区，请联系管理员。',
  'The administrator connects models for the whole installation. An agent uses one by its name.': '模型由管理员统一连接，Agent 按名称选用。',
  Protocol: '协议',
  'The same key outside the Console': '在控制台之外使用同一个密钥',
  'The API key you signed in with also works for the oac command and the API. In the commands below, $KEY is that key.': '你登录用的 API 密钥也能用于 oac 命令和 API。下面命令里的 $KEY 就是这个密钥。',
  'An API key of this workspace works for the oac command and the API; the administrator has it. In the commands below, $KEY is that key.': '这个工作区的 API 密钥也能用于 oac 命令和 API，密钥找管理员要。下面命令里的 $KEY 就是这个密钥。',
  'Command line': '命令行',
  'How to get oac, and its other commands': 'oac 的安装方法和其他命令',
};

export default workspaces;
