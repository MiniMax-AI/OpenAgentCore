// The Get Started page: connect a model, create an agent, send the first message.
const start: Record<string, string> = {
  'Get started': '快速开始',
  // step 1
  'Connect a model': '连接模型',
  '{model} at {address}': '{model}（{address}）',
  'Model provider': '模型提供商',
  'OpenAI-compatible': 'OpenAI 兼容',
  'Ollama on this machine': '本机 Ollama',
  'API key': 'API 密钥',
  'API address': '接口地址',
  'Connecting...': '连接中…',
  Connect: '连接',
  'Could not save the model. Check the address and key, then try again.': '模型保存失败。请检查接口地址和密钥后重试。',
  // step 2
  'Create an agent': '创建 Agent',
  Instructions: '提示词',
  Assistant: '助手',
  'You are a helpful assistant. Be concise and say when you are unsure.': '你是一个乐于助人的助手。回答要简洁，不确定时请直接说明。',
  'Let it run commands and edit files': '允许它运行命令、编辑文件',
  'This needs a sandbox, and none is attached yet. {link}': '这需要沙箱，目前还没有接入。{link}',
  'How to attach a sandbox': '如何接入沙箱',
  'Could not create the agent.': 'Agent 创建失败。',
  // step 3
  'Send the first message': '发送第一条消息',
  Message: '消息',
  'Introduce yourself and list what you can do here.': '介绍一下你自己，说说你在这里能做什么。',
  'Write a haiku about a server that never sleeps.': '以“永不休眠的服务器”为题写一首俳句。',
  'Explain what a managed agent is in three sentences.': '用三句话解释什么是托管 Agent。',
  'Could not start the session.': '会话启动失败。',
  // all three done
  'Attach a sandbox': '接入沙箱',
  '{link} so agents can run commands and edit files.': '{link}，让 Agent 能运行命令、编辑文件。',
};

export default start;
