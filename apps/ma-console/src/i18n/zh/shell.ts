// Glossary, so every part of the Console says the same thing:
//   Agent 保持 Agent · Session 会话 · Environment 环境 · Sandbox 沙箱 · Vault 凭据库 ·
//   Credential 凭据 · Skill 技能 · Memory store 记忆库 · Automation 自动化 · Trace 追踪 ·
//   Usage 用量 · Model config 模型配置 · Webhook 保持 Webhook · Workspace 工作区 ·
//   API key API 密钥 · Cluster 集群 · Control plane 控制面 · Runner 保持 Runner ·
//   Dispatcher 调度器 · Edge dispatcher 边缘调度器 · Tool 工具 · Event 事件 · Thread 线程
const shell: Record<string, string> = {
  // navigation
  Monitor: '监控',
  Sessions: '会话',
  'Traces & Map': '追踪与拓扑',
  Cluster: '集群',
  Usage: '用量',
  Resources: '资源',
  Agents: 'Agent',
  Automations: '自动化',
  Skills: '技能',
  Files: '文件',
  Vaults: '凭据库',
  Memory: '记忆',
  Environments: '环境',
  Infrastructure: '基础设施',
  'Edge Dispatchers': '边缘调度器',
  Webhooks: 'Webhook',
  'Model Configs': '模型配置',
  System: '系统',
  Workspaces: '工作区',
  'Account & Keys': '账号与密钥',
  'Workspace##mine': '我的工作区',
  // shell
  'Close navigation': '收起导航',
  'Open navigation': '打开导航',
  Workspace: '工作区',
  'Workspace selector': '切换工作区',
  'You are in this workspace as an administrator.': '你正以管理员身份查看这个工作区。',
  'Back to your own': '回到自己的工作区',
  'Main navigation': '主导航',
  Appearance: '外观',
  Light: '浅色',
  Dark: '深色',
  Auto: '跟随系统',
  Language: '语言',
  'Sign Out': '退出登录',
  'Signed in with a key': '密钥登录',
  Dismiss: '关闭',
  // sign in
  'Sign In': '登录',
  'Create Account': '创建账号',
  Email: '邮箱',
  Password: '密码',
  'At least 6 characters': '至少 6 位',
  'Working...': '处理中…',
  'Authentication failed.': '登录失败。',
  'The key of your workspace. The administrator of this installation gives it to you.': '填你所在工作区的密钥，由管理员发给你。',
  'This API key is not valid. Check that you copied all of it, or ask your administrator for a new one.': '这个 API 密钥无效。请检查是否复制完整，或者找管理员要一个新的。',
};

export default shell;
