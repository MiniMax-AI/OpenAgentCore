// Glossary, so every part of the Console says the same thing:
//   Agent 智能体 · Session 会话 · Environment 环境 · Sandbox 沙箱 · Vault 凭据库 ·
//   Credential 凭据 · Skill 技能 · Template 模板 · Memory store 记忆库 · Memory 记忆 · Automation 触发器 ·
//   Trace 轨迹 · Usage 用量 · Model config 模型配置 · Webhook endpoint Webhook 端点 · Space 空间 ·
//   API key API 密钥 · Cluster 集群 · Control plane 控制面 · Runner 保持 Runner ·
//   Dispatcher 调度器 · Edge dispatcher 边缘调度器 · Tool 工具 · Event 事件 · Thread 线程
const shell: Record<string, string> = {
  // navigation
  Sessions: '会话',
  'Traces & Map': '轨迹与拓扑',
  Cluster: '集群',
  Usage: '用量',
  Resources: '智能体与资源',
  'Space Management': '空间管理',
  Templates: '模板',
  Agents: '智能体',
  Automations: '触发器',
  Skills: '技能',
  Files: '文件',
  Vaults: '凭据库',
  'Memory Stores': '记忆库',
  Environments: '环境',
  'Edge Dispatchers': '边缘调度器',
  'Webhook Endpoints': 'Webhook 端点',
  'Model Configs': '模型配置',
  System: '系统',
  Spaces: '空间',
  'Account & Keys': '账号与密钥',
  // shell
  'Close navigation': '收起导航',
  'Open navigation': '打开导航',
  Space: '空间',
  'Space selector': '切换空间',
  'Viewing as administrator.': '正以管理员身份查看。',
  'Back to mine': '回到我的空间',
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
  'This API key is not valid. Copy it again in full, or ask your administrator for a new one.': '这个 API 密钥无效。请重新完整复制，或者找管理员要一个新的。',
};

export default shell;
