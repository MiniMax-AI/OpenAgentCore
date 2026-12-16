const edge: Record<string, string> = {
  // list
  'Register Edge Dispatcher': '注册边缘调度器',
  Labels: '标签',
  'Last Seen': '最近在线',
  never: '从未',
  'No edge dispatchers yet.': '还没有边缘调度器。',
  revoked: '已吊销',
  Revoke: '吊销',
  'Confirm Revoke': '确认吊销',
  'Failed to load edge dispatchers': '加载边缘调度器失败',
  'Failed to revoke edge dispatcher': '吊销边缘调度器失败',
  // token shown once
  'Edge token for {name} ({id}), shown once:': '{name}（{id}）的边缘令牌，只显示这一次：',
  'Copy Token': '复制令牌',
  'Clipboard unavailable. Select the token and copy it.': '剪贴板用不了，请选中令牌手动复制。',
  'Launch command:': '启动命令：',
  '<server host>': '<服务器地址>',
  'The internal RPC listens on {addr} only.': '内部 RPC 只监听 {addr}。',
  'The worker RPC listens on {addr} only.': 'Worker RPC 只监听 {addr}。',
  'Open them to dispatchers': '向调度器开放',
  // register
  'Labels (optional, one key=value per line)': '标签（可选，每行一个 key=value）',
  'Registering...': '注册中…',
  Register: '注册',
  'Dispatcher name is required and must be at most 128 characters.': '请填写调度器名称，最长 128 个字符。',
  'At most 32 labels are allowed per edge dispatcher.': '每个边缘调度器最多 32 个标签。',
  'Invalid label "{line}". Expected key=value format.': '标签“{line}”无效，格式应为 key=value。',
  'Invalid label "{line}". Both key and value must be non-empty.': '标签“{line}”无效，键和值都不能为空。',
  'Label key "{key}" is reserved.': '标签键“{key}”是保留字，不能使用。',
  'Duplicate label key "{key}".': '标签键“{key}”重复。',
  'Failed to register edge dispatcher': '注册边缘调度器失败',
};

export default edge;
