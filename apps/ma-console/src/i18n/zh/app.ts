// Texts outside any one page: the loading screen and the errors the client itself writes.
const app: Record<string, string> = {
  'Administrators only.': '仅管理员可用。',
  'Failed to switch workspace due to a network error.': '网络错误，切换工作区失败。',
  'Request failed ({status})': '请求失败（{status}）',
  'Expected JSON response from API server.': 'API 服务器返回的不是 JSON。',
  'SSE stream failed ({status})': 'SSE 连接失败（{status}）',
};

export default app;
