/**
 * 侧挂模块（片段库 / 上下文指示 / 批量执行）需要的最小应用接口。
 *
 * 为什么不直接 import { app }：app.ts 要反向 import 这些模块做初始化，
 * 两个方向互相 import 会形成循环依赖。把需要的几个成员抽成一个类型传进来，
 * 依赖就只有 app → 模块一个方向，测试时也更容易造假对象。
 */

export type HostTab = {
  key: string;
  title: string;
  sessionId: string;
  kind: 'local' | 'ssh';
  host?: string;
  dead: boolean;
};

export type Host = {
  rpc: {
    call<T = any>(method: string, params?: unknown, timeoutMs?: number): Promise<T>;
    sendInput(sessionId: string, bytes: Uint8Array): void;
  };
  tabs: HostTab[];
  activeKey: string;
  panes: string[];
  notify(message: string): void;
  /** 把文本插到当前终端光标处（不按回车）。没有可用会话时返回 false。 */
  insertToActiveTerminal(text: string): boolean;
  focusActiveTerminal(): void;
};
