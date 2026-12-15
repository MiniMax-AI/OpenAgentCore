// Texts outside any one page: the loading screen and the errors the client itself writes.
const app: Record<string, string> = {
  'Loading OpenAgentCore Console...': '正在加载 OpenAgentCore 控制台…',
  'This page is for the administrators of this installation.': '这个页面只有管理员能看。',
  'Failed to switch workspace due to a network error.': '网络错误，切换工作区失败。',
  'Request failed ({status})': '请求失败（{status}）',
  'Expected JSON response from API server.': 'API 服务器返回的不是 JSON。',
  'SSE stream failed ({status})': 'SSE 连接失败（{status}）',
};

export default app;
