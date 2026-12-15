const webhooks: Record<string, string> = {
  // endpoints
  'New Webhook Endpoint': '新建 Webhook 端点',
  Endpoint: '端点',
  'Event Types': '事件类型',
  'Loading webhook endpoints...': '正在加载 Webhook 端点…',
  'No webhook endpoints yet. Add one with New Webhook Endpoint to receive events at your URL.': '还没有 Webhook 端点。点“新建 Webhook 端点”添加一个，事件就会推送到你的 URL。',
  'all supported events': '所有支持的事件',
  'reason: {reason}': '原因：{reason}',
  Disable: '停用',
  'Re-enable': '重新启用',
  'Signing Secret Created for {id} (shown once — save now)': '已为 {id} 创建签名密钥（只显示这一次，请立即保存）',
  'Failed to load webhooks': '加载 Webhook 失败',
  'Failed to update endpoint status': '更新端点状态失败',
  'Failed to delete endpoint': '删除端点失败',
  // deliveries
  'Pending Deliveries': '待投递事件',
  'Event ID': '事件 ID',
  Attempts: '尝试次数',
  dlq: '死信队列',
  // create
  'Target URL': '目标 URL',
  'Production event consumer': '生产环境事件接收服务',
  'Subscribed Event Types (comma/newline separated, empty = all)': '订阅的事件类型（用逗号或换行分隔，留空表示全部）',
  'Create Endpoint': '创建端点',
  'Failed to create webhook endpoint': '创建 Webhook 端点失败',
};

export default webhooks;
