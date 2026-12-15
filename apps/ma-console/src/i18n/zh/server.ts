// Texts the server writes into a session, word for word as in internal/store/work_queue.go.
// The model reads the English; a Chinese reader of the session page sees these.
const server: Record<string, string> = {
  'This session continues in a new sandbox, and the files from before did not come with it: /workspace is empty, and installed packages and running processes are gone too. Recreate what the task still needs.':
    '会话换到了一个新沙箱，之前的文件没有带过来：/workspace 是空的，装过的软件包和运行中的进程也都没了。任务还需要的东西要重新准备。',
  'The sandbox was restarted since the last command. Files under /workspace are unchanged; running processes, installed packages and files outside /workspace are gone. Carry on with the task; there is nothing to verify unless it depends on those.':
    '沙箱在上一条命令之后重启过。/workspace 下的文件没有变；运行中的进程、装过的软件包和 /workspace 以外的文件都没了。任务可以接着做，不依赖这些的话不用额外检查。',
};

export default server;
