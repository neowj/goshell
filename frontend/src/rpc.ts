import { Stream } from '@wailsio/runtime';

type Handler = (data: any) => void;
type DataSink = (sid: string, bytes: Uint8Array) => void;

const KIND_DATA = 1;
const KIND_JSON = 2;

/** 通道状态。'reconnecting' 时前端应该把"暂时不可用"明确告诉用户。 */
export type ConnState = 'connecting' | 'open' | 'closed' | 'reconnecting';

/**
 * 重连退避（毫秒）。
 *
 * 通道断开几乎都是"机器睡眠唤醒 / WebView 被系统回收重建"这类环境事件，
 * 后端进程一直活着，重连通常在几百毫秒内就能成功。所以起步很短，
 * 上限也不拉长——长时间连不上多半是整个进程没了，那界面再怎么等也没用。
 */
const RECONNECT_DELAYS_MS = [200, 400, 800, 1500, 3000];

/** 心跳间隔与单次预算。终端通道是同进程内存通道，正常往返在毫秒级。 */
const HEARTBEAT_MS = 15000;
const HEARTBEAT_TIMEOUT_MS = 8000;

/**
 * 终端流客户端。
 *
 * 后端通过 Wails Stream 下发两种帧：终端字节（kind 1）和 JSON 报文（kind 2）。
 * 这条通道与 WebSocket 同构 —— 同一个 send/onmessage 模型、二进制帧、有背压 ——
 * 但由框架直接在窗口内传输，不占端口，也就不需要 token 与握手。
 *
 * **这条通道会断，而且必须能自己接回来。**
 *
 * 以前 connect() 只在启动时调一次：通道一旦断开（长时间空闲后系统把
 * WebView 回收重建、应用被挂起唤醒），后续所有 call() 都直接抛
 * "终端通道已断开"，sendInput 静默丢弃，界面却还在显示"已连接"。
 * 症状就是——敲键盘没反应、点开新标签全部"启动失败"、批量执行提示
 * "这台会话不在线"，唯一的出路是重启软件。
 *
 * 现在这里自己负责重连：断开后按退避重试，恢复后通知上层（App 会去
 * 认领后端还留着的会话，或者重建）。心跳负责发现"没关但已经死了"的通道。
 */
export class Rpc {
  private sock: WebSocket | null = null;
  private seq = 0;
  private pending = new Map<number, { resolve: (v: any) => void; reject: (e: Error) => void }>();
  private handlers = new Map<string, Set<Handler>>();
  private dataSink: DataSink | null = null;

  private state: ConnState = 'closed';
  private stateHandlers = new Set<(s: ConnState, detail?: string) => void>();
  private reopenHandlers = new Set<() => void>();

  /** 是否成功打开过至少一次。用来区分"首次连接"和"断线重连"。 */
  private everOpen = false;
  private attempt = 0;
  private retryTimer = 0;
  private heartTimer = 0;
  /** 正在建立连接的 Promise，避免并发 Stream() 把通道建出好几条。 */
  private dialing: Promise<void> | null = null;

  async connect(): Promise<void> {
    if (this.state === 'open') return;
    await this.dial(true);
  }

  /** 订阅通道状态变化，用于在界面上如实显示"正在重连"。 */
  onStatus(fn: (s: ConnState, detail?: string) => void): () => void {
    this.stateHandlers.add(fn);
    fn(this.state);
    return () => this.stateHandlers.delete(fn);
  }

  /** 通道断开后重新连上时回调（首次连接不触发）。 */
  onReopen(fn: () => void): void {
    this.reopenHandlers.add(fn);
  }

  /** 订阅终端输出。同一会话的字节按到达顺序回调。 */
  onData(sink: DataSink): void {
    this.dataSink = sink;
  }

  /** 订阅后端推送的事件（term.exit / term.notice）。 */
  on(event: string, fn: Handler): () => void {
    let set = this.handlers.get(event);
    if (!set) {
      set = new Set();
      this.handlers.set(event, set);
    }
    set.add(fn);
    return () => set!.delete(fn);
  }

  /**
   * 发起一次 JSON-RPC 请求。
   *
   * timeoutMs 默认 20 秒；建 SSH 连接会放宽（后端拨号/握手各留了余量），
   * 传 0 表示不限时——原生文件面板会一直挂着等用户选，
   * 给它设上限只会把"用户还在挑文件"变成一次假超时。
   */
  call<T = any>(method: string, params?: unknown, timeoutMs = 20000): Promise<T> {
    if (!this.sock) return Promise.reject(new Error('终端通道尚未连接'));
    // 通道断开后 send 会同步抛 InvalidStateError——调用方大量
    // `.catch(() => {})` 风格的 fire-and-forget（关标签、resize）根本
    // 接不到它，未捕获异常直接把 closeTab 打断，标签关不掉。
    // 这里统一转成拒绝的 Promise，走正常错误路径。
    if (this.sock.readyState !== WebSocket.OPEN) {
      return Promise.reject(new Error('终端通道已断开'));
    }
    const id = ++this.seq;
    try {
      this.sock.send(
        this.frame(KIND_JSON, '', new TextEncoder().encode(JSON.stringify({ id, method, params }))),
      );
    } catch (err) {
      return Promise.reject(err instanceof Error ? err : new Error(String(err)));
    }
    return new Promise<T>((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      if (timeoutMs > 0) {
        setTimeout(() => {
          if (this.pending.delete(id)) reject(new Error(`${method} 超时`));
        }, timeoutMs);
      }
    });
  }

  /** 把键盘输入写进指定会话。二进制直传，不做 base64。 */
  sendInput(sid: string, bytes: Uint8Array): void {
    // 断开的通道上 send 会同步抛异常；xterm 的 onData 路径接不住它，
    // 一次掉线就能把输入处理线程砸出未捕获异常。静默丢弃即可——
    // 通道会自己重连，重连后前端会重建/认领会话。
    if (!this.sock || !sid || this.sock.readyState !== WebSocket.OPEN) return;
    try {
      this.sock.send(this.frame(KIND_DATA, sid, bytes));
    } catch {
      /* 通道刚断：丢掉这一帧，收到 close 事件后走重连 */
    }
  }

  // ------------------------------------------------------------ 连接生命周期

  private setState(next: ConnState, detail?: string): void {
    if (this.state === next) return;
    this.state = next;
    for (const fn of this.stateHandlers) fn(next, detail);
  }

  /** 建立一条新通道。required=true 时失败会抛出（供 boot 区分首屏失败）。 */
  private dial(required: boolean): Promise<void> {
    if (this.dialing) return this.dialing;

    this.setState(this.everOpen ? 'reconnecting' : 'connecting');
    const p = this.openOnce(required).finally(() => {
      this.dialing = null;
    });
    this.dialing = p;
    return p;
  }

  private async openOnce(required: boolean): Promise<void> {
    const sock = Stream('terminal') as unknown as WebSocket;
    sock.binaryType = 'arraybuffer';
    this.sock = sock;

    // onmessage/onclose 必须在 await 之前挂上：如果连接超时先触发、
    // 连接晚一步才真正打开，这个 socket 会活着却没有消息处理——
    // 所有请求超时、没有任何报错，界面表现得像"全部假死"。
    sock.onmessage = (ev: MessageEvent) => this.receive(ev.data);
    sock.onclose = () => {
      if (this.sock !== sock) return; // 旧 socket 的迟到事件
      this.sock = null;
      this.failPending('终端通道已关闭');
      this.setState('closed');
      this.scheduleReconnect();
    };

    try {
      await new Promise<void>((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error('终端通道连接超时')), 10000);
        sock.onopen = () => {
          clearTimeout(timer);
          resolve();
        };
        sock.onerror = () => {
          clearTimeout(timer);
          reject(new Error('终端通道打开失败'));
        };
      });
    } catch (err) {
      if (this.sock === sock) this.sock = null;
      this.setState('closed');
      this.scheduleReconnect();
      if (required) throw err;
      return;
    }

    const reopened = this.everOpen;
    this.everOpen = true;
    this.attempt = 0;
    this.setState('open');
    this.startHeartbeat();

    if (reopened) {
      // 通道回来了，但后端的会话可能已经挂起或结束——交给上层决定
      // 认领还是重建。这里只负责通知，不猜业务状态。
      for (const fn of this.reopenHandlers) {
        try {
          fn();
        } catch {
          /* 上层异常不能把重连流程带崩 */
        }
      }
    }
  }

  private scheduleReconnect(): void {
    if (this.retryTimer) return;
    const delay = RECONNECT_DELAYS_MS[Math.min(this.attempt, RECONNECT_DELAYS_MS.length - 1)];
    this.attempt++;
    this.setState('reconnecting', `${Math.round(delay / 1000) || 1}s 后重试`);
    this.retryTimer = window.setTimeout(() => {
      this.retryTimer = 0;
      if (this.state === 'open') return;
      void this.dial(false).catch(() => {});
    }, delay);
  }

  private failPending(reason: string): void {
    for (const [, p] of this.pending) p.reject(new Error(reason));
    this.pending.clear();
  }

  // ------------------------------------------------------------ 心跳

  /**
   * 心跳：主动确认通道还活着。
   *
   * 只依赖 onclose 是不够的——通道可能"没关但已经死了"（后端 handler
   * 返回、消息泵被系统挂起），这时前端既收不到 close，也收不到数据。
   * 没有心跳，这种状态会一直持续到用户重启软件。
   */
  private startHeartbeat(): void {
    this.stopHeartbeat();
    this.heartTimer = window.setInterval(() => {
      if (this.state !== 'open') return;
      void this.call('app.info', undefined, HEARTBEAT_TIMEOUT_MS).catch(() => this.markDead());
    }, HEARTBEAT_MS);
  }

  private stopHeartbeat(): void {
    if (this.heartTimer) window.clearInterval(this.heartTimer);
    this.heartTimer = 0;
  }

  /** 主动判定通道已死：关掉它，让 onclose 走统一的重连逻辑。 */
  private markDead(): void {
    const sock = this.sock;
    this.sock = null;
    this.stopHeartbeat();
    if (sock) {
      try {
        sock.close();
      } catch {
        /* 已经关了 */
      }
    }
    this.failPending('终端通道已断开');
    this.setState('closed');
    this.scheduleReconnect();
  }

  /** 窗口重新可见时立刻验证一次，比等下一个心跳更早发现问题。 */
  probeNow(): void {
    if (this.state !== 'open') return;
    void this.call('app.info', undefined, 5000).catch(() => this.markDead());
  }

  // ------------------------------------------------------------ 内部

  private frame(kind: number, sid: string, payload: Uint8Array): Uint8Array {
    const sidBytes = new TextEncoder().encode(sid);
    const out = new Uint8Array(2 + sidBytes.length + payload.length);
    out[0] = kind;
    out[1] = sidBytes.length;
    out.set(sidBytes, 2);
    out.set(payload, 2 + sidBytes.length);
    return out;
  }

  private receive(data: unknown): void {
    if (!(data instanceof ArrayBuffer)) return;
    const buf = new Uint8Array(data);
    if (buf.length < 2) return;

    const kind = buf[0];
    const sidLen = buf[1];
    if (buf.length < 2 + sidLen) return;
    const sid = new TextDecoder().decode(buf.subarray(2, 2 + sidLen));
    const payload = buf.subarray(2 + sidLen);

    if (kind === KIND_DATA) {
      this.dataSink?.(sid, payload);
      return;
    }

    let msg: any;
    try {
      msg = JSON.parse(new TextDecoder().decode(payload));
    } catch {
      return;
    }

    if (msg.event) {
      for (const fn of this.handlers.get(msg.event) ?? []) fn(msg.data);
      return;
    }

    const waiter = this.pending.get(msg.id);
    if (!waiter) return;
    this.pending.delete(msg.id);
    if (msg.error) waiter.reject(new Error(msg.error.message || msg.error.code));
    else waiter.resolve(msg.result);
  }
}
