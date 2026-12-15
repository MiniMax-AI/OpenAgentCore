const edge: Record<string, string> = {
  // list
  'Register Edge Dispatcher': '注册边缘调度器',
  Labels: '标签',
  'Last Seen': '最近在线',
  never: '从未',
  'Loading edge dispatchers...': '正在加载边缘调度器…',
  'No edge dispatchers yet. Register one to run sandboxes inside your own network.': '还没有边缘调度器。注册一个，就能在自己的网络里运行沙箱。',
  revoked: '已吊销',
  Revoke: '吊销',
  'Confirm Revoke': '确认吊销',
  Revoked: '已吊销',
  'Failed to load edge dispatchers': '加载边缘调度器失败',
  'Failed to revoke edge dispatcher': '吊销边缘调度器失败',
  // token shown once
  'Edge token created for {name} ({id}). Save it now — it cannot be retrieved again:': '已为 {name}（{id}）创建边缘令牌。请立即保存，之后无法再获取：',
  'Copy Token': '复制令牌',
  'Clipboard unavailable — please select and copy the token manually.': '无法使用剪贴板，请手动选中并复制令牌。',
  'Example launch command (point {rpcUrl} at the Control Plane internal RPC endpoint on port 8081 and {workerUrl} at the Control Plane Worker RPC endpoint on port 8082 reachable from your sandboxes; bind Sessions to a {selfHosted} Environment):': '启动命令示例（{rpcUrl} 指向控制面的内部 RPC 端点，端口 8081；{workerUrl} 指向沙箱能访问到的控制面 Worker RPC 端点，端口 8082；会话要绑定 {selfHosted} 环境）：',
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
