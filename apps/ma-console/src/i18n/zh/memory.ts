// Memory page.
const memory: Record<string, string> = {
  // store list
  'New Memory Store': '新建记忆库',
  'No memory stores yet.': '还没有记忆库。',
  // one store
  '· archived (read-only except delete)': '· 已归档（只读，仅可删除）',
  'Memories ({n})': '记忆（{n}）',
  'Versions ({n})': '版本（{n}）',
  'New Memory': '新建记忆',
  'No memories yet.': '还没有记忆。',
  Path: '路径',
  Content: '内容',
  'No versions yet.': '还没有版本记录。',
  'Version ID': '版本 ID',
  Operation: '操作类型',
  Actor: '操作者',
  created: '创建',
  modified: '修改',
  deleted: '删除',
  '[redacted]': '[已抹除]',
  redacted: '已抹除',
  Redact: '抹除',
  // store and memory forms
  'Edit Memory Store': '编辑记忆库',
  'Edit Memory': '编辑记忆',
  'Content (UTF-8, max 100 KiB)': '内容（UTF-8，最大 100 KiB）',
  'Store name is required.': '请填写记忆库名称。',
  'Metadata must be a JSON object': '元数据必须是 JSON 对象',
  'Metadata value for "{k}" must be a string': '元数据中“{k}”的值必须是字符串',
  'Invalid metadata JSON': '元数据不是合法的 JSON',
  'Memory path must start with "/".': '记忆路径必须以“/”开头。',
  // errors
  'Failed to load memory stores': '加载记忆库失败',
  'Failed to load store contents': '加载记忆库内容失败',
  'Failed to save store': '保存记忆库失败',
  'Failed to archive memory store': '归档记忆库失败',
  'Failed to delete memory store': '删除记忆库失败',
  'Failed to save memory': '保存记忆失败',
  'Failed to delete memory': '删除记忆失败',
  'Failed to redact memory version': '抹除记忆版本失败',
};

export default memory;
