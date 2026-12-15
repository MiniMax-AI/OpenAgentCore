const webhooks: Record<string, string> = {
  // endpoints
  'New Webhook Endpoint': '新建 Webhook 端点',
  Endpoint: '端点',
  'Event Types': '事件类型',
  'No webhook endpoints yet.': '还没有 Webhook 端点。',
  'all supported events': '所有支持的事件',
  'reason: {reason}': '原因：{reason}',
  Disable: '停用',
  'Re-enable': '重新启用',
  'Signing secret for {id}, shown once:': '{id} 的签名密钥，只显示这一次：',
  'Failed to load webhook endpoints': '加载 Webhook 端点失败',
  'Failed to update endpoint status': '更新端点状态失败',
  'Failed to delete endpoint': '删除端点失败',
  // deliveries
  'Pending Deliveries': '待投递事件',
  'Event ID': '事件 ID',
  Attempts: '尝试次数',
  dlq: '死信队列',
  // create
  'Event types (comma or newline separated; empty = all)': '事件类型（用逗号或换行分隔；留空表示全部）',
  'Failed to create webhook endpoint': '创建 Webhook 端点失败',
};

export default webhooks;
