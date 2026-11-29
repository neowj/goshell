import { Window } from '@wailsio/runtime';
import { Rpc, type ConnState } from './rpc';
import { TermView } from './term';
import { EditorPane, type Doc, type Preview, type VersionSession } from './editor';

/**
 * file.open / file.pick 的统一返回。
 *
 * 后端按扩展名决定"编辑"还是"预览"，前端不做二次判断——
 * 扩展名表放两处必然漂移，.docx 在一处能开、另一处报错这类问题最难查。
 */
type OpenResult = { kind: string; doc?: Doc; preview?: Preview };
import { FileTree, type Entry } from './tree';
import { LAYOUTS, layoutById, shapeFor, type LayoutId } from './layout';
import { CUSTOM_PREFIX, DEFAULT_WALLPAPER_ID, isCustomWallpaper, wallpaperById } from './config/wallpapers';
import { matchShortcut, type ShortcutAction } from './config/shortcuts';
import { initSnippets, openSnippets } from './snippets';
import { initCliCtx } from './clictx';
import {
  initMultiExec,
  toggleMultiExec,
  multiExecActive,
  decoratePane,
  capture as mxCapture,
  sessionExit as mxSessionExit,
} from './multiexec';

export type Settings = {
  background: string;
  opacity: number;
  blur: number;
  fontSize: number;
  fontFamily: string;
  cursorStyle: 'block' | 'bar' | 'underline';
  shell: string;
  accent: string;
  cursorBlink: boolean;
  autoUpdate: boolean;
};

export type Profile = {
  id: string;
  name: string;
  host: string;
  port: number;
  user: string;
  authType: string;
  keyPath?: string;
  /** 自定义分组名，空表示未分组。 */
  group?: string;
  lastUsed?: number;
  /** 后端标记：这份档案在加密密码库里存有密码。 */
  hasPassword?: boolean;
};

export type SshRequest = {
  host: string;
  port: number;
  user: string;
  authType: string;
  password?: string;
  keyPath?: string;
  keyPassphrase?: string;
  title?: string;
  profileId?: string;
  /** 勾了"记住密码"：认证成功后由后端加密保存，下次不用再输。 */
  savePassword?: boolean;
};

export type Tab = {
  key: string;
  sessionId: string;
  title: string;
  kind: 'local' | 'ssh';
  host?: string;
  /** SSH 会话记住连接参数，克隆时不必让用户重输密码（后端连接池复用认证）。 */
  conn?: SshRequest;
  /** 本地会话记住 shell 覆盖项。 */
  shell?: string;
  /** 本地会话的起始目录：跟随编辑器当前文件所在目录。 */
  dir?: string;
  /** SSH 会话首屏后要尝试 cd 到的目录（远端存在才切，不存在保持登录目录）。 */
  chdir?: string;
  view: TermView;
  booted: boolean;
  dead: boolean;
  /** 退出/断开的原因，重连横幅上显示它。 */
  exitMsg?: string;
  /** 重连横幅的 DOM，挂在格子里而不是终端内，避免被输出冲掉。 */
  bannerEl?: HTMLDivElement;
  bootEl?: HTMLDivElement;
  /** 启动遮罩的计时器（setInterval，用来走秒）。 */
  bootTimer?: number;

  /** 是否正处于"断线自动重连"的退避等待中。 */
  retrying?: boolean;
  /** 第几次自动重连（从 1 开始，成功或手动停止后归零）。 */
  retryAttempt?: number;
  /** 下次自动重连的定时器。 */
  retryTimer?: number;
  /** 倒计时刷新定时器。 */
  retryTicker?: number;
  /** 下次自动重连的绝对时间戳，用于显示倒计时。 */
  retryDeadline?: number;
  /**
   * 建立会话的代数。
   *
   * 通道断线重连、自动重连退避、用户手点"重新连接"可能同时发生，
   * 同一个标签会并发发起两次 term.open。后到的响应会覆盖 sessionId，
   * 先到的那个后端会话就再也没人认领了——一条 SSH 连接/PTY 永久挂着，
   * 还会占掉服务端 MaxSessions 的名额。每次发起自增，响应回来时代数
   * 对不上就把多出来的那个关掉。
   */
  gen?: number;
};

const DEFAULT_SETTINGS: Settings = {
  background: DEFAULT_WALLPAPER_ID,
  opacity: 0.18,
  blur: 0,
  fontSize: 14,
  fontFamily: "'JetBrains Mono', 'SF Mono', Menlo, Consolas, 'Liberation Mono', monospace",
  cursorStyle: 'block',
  shell: '',
  accent: '#4f7cff',
  cursorBlink: true,
  autoUpdate: true,
};

const $ = <T extends HTMLElement = HTMLElement>(sel: string): T =>
  document.querySelector(sel) as T;

/** term.open 的前端等待上限。后端对拨号/握手/认证各有硬超时，这里只留排队余量。 */
const OPEN_TIMEOUT_MS = 45000;

/**
 * 断线自动重连的退避序列（毫秒）。
 *
 * 前四次递增加快恢复，之后固定在 15 秒一档无限重试——链路长时间不通
 * （地铁、断网、对端重启）时用户不必盯着屏幕点，回来时已经连上了。
 */
const RETRY_DELAYS_MS = [1000, 2000, 4000, 8000, 15000];

function retryDelayMs(attempt: number): number {
  return RETRY_DELAYS_MS[Math.min(attempt, RETRY_DELAYS_MS.length - 1)];
}

/**
 * 重连抖动。
 *
 * 合盖一夜再唤醒时所有标签会同时发现掉线；没有抖动的话它们会在同一毫秒
 * 一拥而上，把连接池的槽位（16）和刚恢复的 Wi-Fi 一起打满，
 * 表现为"越等越连不上"。0~600ms 的随机偏移把它们摊开。
 */
function retryJitterMs(): number {
  return Math.floor(Math.random() * 600);
}

/** 会话是怎么结束的，用一句话说清楚，别只丢一个数字。 */
function describeExit(kind: 'local' | 'ssh', code: number): string {
  if (code < 0) return kind === 'ssh' ? '连接已断开' : 'shell 异常结束';
  if (code === 0) return kind === 'ssh' ? '远端已退出（exit 0）' : 'shell 已退出';
  return `进程已退出（代码 ${code}）`;
}

/**
 * 等一帧，但**不是无限等**。
 *
 * 后台窗口、被完全遮挡的窗口，WebKit 会停掉 requestAnimationFrame。
 * 新开终端前要靠一帧量出真实尺寸，如果这里干等，窗口一被遮住就会
 * "点了新建，什么都不发生"——会话永远停在开门之前。
 * 80 毫秒兜底：宁可拿一个稍旧的尺寸，也不能把整条链路挂死。
 */
const raf = () =>
  new Promise<void>((resolve) => {
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      resolve();
    };
    requestAnimationFrame(finish);
    window.setTimeout(finish, 80);
  });

export class App {
  readonly rpc = new Rpc();
  settings: Settings = { ...DEFAULT_SETTINGS };
  tabs: Tab[] = [];
  info: Record<string, any> = {};
  profiles: Profile[] = [];

  /** 当前布局。会话数少于容量时按实际数量瘦身，不留空轨道。 */
  layout: LayoutId = 'cols2';
  /** 每个网格里放哪个会话，有序且长度不超过容量。 */
  panes: string[] = [];
  focusIndex = 0;

  private paneEls: HTMLDivElement[] = [];
  private seq = 0;
  /** 内置编辑器实例（右侧面板）。 */
  private editor!: EditorPane;
  /** 当前编辑文件所在目录；新开终端从这里起步，空表示用默认目录。 */
  private fileDir = '';
  /** 文件树侧栏。 */
  private tree!: FileTree;
  private rootDir = '';
  private tabstripPinned = false;
  /** 布局代次：每次 setLayout 递增，用来作废在途的补格流程。 */
  private layoutEpoch = 0;
  /** 正在补格的代次，0 表示没有补格在跑。 */
  private fillEpoch = 0;
  /** 会话建立瞬间的输出会早于 term.open 的响应到达，先暂存再回放。 */
  private earlyData = new Map<string, Uint8Array[]>();

  /** 首屏是否已经完整初始化。通道在此期间断开要整页重载，而不是半死不活。 */
  private booted = false;
  /** 首屏连接失败过：之后通道一恢复就整页重载。 */
  private connectFailedOnce = false;
  /** 通道断开的提示是否已经显示（避免每次退避重试都写一行）。 */
  private channelDownShown = false;

  /** 焦点所在的会话 key。 */
  get activeKey(): string {
    return this.panes[this.focusIndex] ?? '';
  }

  async boot(): Promise<void> {
    // 启动计时：从 JS 开始执行到首屏终端可用，分段打点。
    // 冷启动（关机后第一次）慢和热启动慢是两回事，得能分开看。
    const t0 = performance.now();
    const marks: string[] = [];
    const mark = (name: string) => marks.push(`${name}=${Math.round(performance.now() - t0)}`);

    this.bindShell();
    this.initEditor();
    this.initTree();
    initSnippets(this);
    initCliCtx(this);
    initMultiExec(this);
    // 先用状态回调兜住"首屏连不上"：rpc 自己会退避重试，连上之后整页重载
    // 重新走一遍初始化。没有这一步，首屏失败就只能重启应用。
    this.rpc.onStatus((s) => this.onChannelState(s));
    try {
      await this.rpc.connect();
    } catch (err) {
      this.connectFailedOnce = true;
      throw err;
    }
    mark('stream');
    this.bindBackend();

    await this.loadInfo();
    mark('info');

    // 前后端版本必须一起发。不一致时不拦着用，但要留下痕迹：
    // 这类问题表现为"某个功能在别人的机器上好好的，在我这儿就是不行"。
    const backendVersion = String(this.info.version ?? '');
    if (backendVersion && typeof __APP_VERSION__ === 'string' && __APP_VERSION__ !== backendVersion) {
      console.warn(`[goshell] 前端版本 ${__APP_VERSION__} 与后端 ${backendVersion} 不一致`);
    }
    await this.loadSettings();
    mark('settings');
    await this.loadProfiles();
    mark('profiles');
    // 首屏直接给一个可用终端，而不是一个空白窗口。
    await this.newLocal();
    mark('term');

    // 进程启动 → 前端首屏：后端 uptimeMs 是"从 main 开始"，这里补上 WebView 冷启动。
    const procMs = Number(this.info.uptimeMs ?? 0);
    const total = procMs ? procMs + Math.round(performance.now() - t0) : Math.round(performance.now() - t0);
    const bootEl = document.getElementById('a-boot');
    if (bootEl) bootEl.textContent = `${total} ms`;
    void this.rpc
      .call('debug.log', { text: `[boot] 进程→首屏 ${total}ms（${marks.join(' ')}）` })
      .catch(() => {});

    this.booted = true;
    // 首屏已经完好，清掉"重载过一次"的标记，下次断线还能自愈。
    try {
      sessionStorage.removeItem('goshell:reloaded');
    } catch {
      /* 隐私模式下不可用 */
    }
  }

  // ------------------------------------------------------------ 连接

  /**
   * 通道状态变化的统一处置。
   *
   * 后端进程一直活着，通道断开几乎都是环境原因（长时间空闲后 WebView 被
   * 回收重建、机器睡眠唤醒）。用户最需要的是两件事：
   *   1. 界面如实说"通道断了"，而不是继续显示已连接；
   *   2. 通道回来之后，原来的终端能接着用。
   * 第 2 点由 onReopen → resumeAfterStreamReconnect 完成。
   */
  private onChannelState(state: ConnState): void {
    if (state === 'open') {
      this.channelDownShown = false;
      if (this.connectFailedOnce && !this.booted) {
        // 首屏初始化没跑完，靠"认领会话"补不回来，整页重载最干净。
        try {
          if (!sessionStorage.getItem('goshell:reloaded')) {
            sessionStorage.setItem('goshell:reloaded', '1');
            location.reload();
          }
        } catch {
          location.reload();
        }
      }
      return;
    }
    if (!this.booted || this.channelDownShown) return;
    this.channelDownShown = true;
    const text =
      state === 'reconnecting' ? '终端通道已断开，正在自动重连…' : '终端通道已断开';
    for (const tab of this.tabs) {
      if (tab.dead) continue;
      tab.view.writeText(`\r\n\x1b[38;5;180m[${text}]\x1b[0m\r\n`);
    }
  }

  /**
   * 通道恢复后，把每个标签接回后端。
   *
   * 先问后端还留着哪些会话：还活着就 term.resume 认领——远端的 shell 一直
   * 没断，正在跑的命令、滚动历史、当前目录全都还在；不在了才重建。
   * 这一步是"长时间不用之后终端还能继续用，而不是重启软件"的关键。
   */
  private async resumeAfterStreamReconnect(): Promise<void> {
    let alive = new Map<string, any>();
    try {
      const list = (await this.rpc.call('term.list')) as any[];
      for (const item of list) alive.set(String(item?.sessionId ?? ''), item);
    } catch {
      /* 拿不到列表就全部按重建处理 */
    }

    for (const tab of [...this.tabs]) {
      if (!this.tabs.includes(tab)) continue;
      this.clearRetryTimer(tab);
      tab.retrying = false;
      tab.retryAttempt = 0;
      tab.retryDeadline = undefined;

      const kept = tab.sessionId ? alive.get(tab.sessionId) : undefined;
      if (kept) {
        try {
          await this.rpc.call('term.resume', { sessionId: tab.sessionId }, 10000);
          if (!this.tabs.includes(tab)) continue;
          tab.dead = false;
          tab.booted = true;
          tab.view.writeText('\x1b[38;5;114m[终端通道已恢复]\x1b[0m\r\n');
          // 尺寸可能在这段时间里变了，让 fit 重新对齐一次。
          tab.view.scheduleFit();
          continue;
        } catch {
          /* 认领失败：会话可能刚好结束，走下面的重建 */
        }
      }

      if (!this.tabs.includes(tab)) continue;
      tab.dead = false;
      tab.booted = true;
      tab.view.writeText('\x1b[38;5;109m[终端通道已恢复，正在重建会话…]\x1b[0m\r\n');
      if (tab.kind === 'ssh') await this.openSshInto(tab, true);
      else await this.openLocalInto(tab, true);
    }
    this.renderTabs();
    this.renderPanes();
  }

  private bindBackend(): void {
    // 通道自愈：断开→重连成功后，先把后端的会话认领回来。
    this.rpc.onReopen(() => {
      void this.resumeAfterStreamReconnect();
    });

    // 窗口重新可见 / 重新获得焦点时主动探一次通道。
    // 机器合盖再打开，系统可能把 WebView 挂起过，通道"没关但已经不工作"，
    // 光等心跳（15 秒一轮）会让用户先对着一个假死的界面敲几下键盘。
    const probe = () => this.rpc.probeNow();
    document.addEventListener('visibilitychange', () => {
      if (!document.hidden) probe();
    });
    window.addEventListener('focus', probe);

    // 终端字节走二进制帧：不解码、不拼接，直接喂给 xterm。
    this.rpc.onData((sid, bytes) => {
      const tab = this.tabs.find((t) => t.sessionId === sid);
      if (!tab) {
        // 后端在两帧之间先推了数据，此时前端还没拿到 sessionId。
        // 丢掉会表现为“打开终端一片空白”，所以先入队等回放。
        const queue = this.earlyData.get(sid) ?? [];
        queue.push(bytes);
        if (queue.length > 400) queue.shift();
        this.earlyData.set(sid, queue);
        return;
      }
      tab.view.write(bytes);
      mxCapture(tab.key, bytes);
      if (!tab.booted) this.markBooted(tab);
    });

    this.rpc.on('term.exit', (d) => {
      const tab = this.tabs.find((t) => t.sessionId === d.sessionId);
      if (tab) this.handleSessionExit(tab, Number(d.code ?? 0));
    });

    this.rpc.on('term.notice', (d) => {
      const tab = this.tabs.find((t) => t.sessionId === d.sessionId);
      if (!tab) return;
      // warn 是链路层的事实（心跳超时），不该混在指纹提示的格式里——
      // 那串 "指纹 xxx …" 是首次连接专用的排版。
      if (d.level === 'warn') {
        tab.view.writeText(`\r\n\x1b[38;5;180m[${String(d.message)}]\x1b[0m\r\n`);
        return;
      }
      tab.view.writeText(
        `\x1b[38;5;109m[${String(d.message)}　指纹 ${String(d.keyType)} ${String(
          d.fingerprint,
        ).slice(0, 32)}…]\x1b[0m\r\n`,
      );
    });
  }

  private async loadInfo(): Promise<void> {
    this.info = await this.rpc.call('app.info');
    const set = (id: string, v: string) => {
      const el = document.getElementById(id);
      if (el) el.textContent = v;
    };
    set('a-version', String(this.info.version ?? '—'));
    set('a-platform', `${this.info.platform ?? '—'} · ${this.info.arch ?? ''}`);
    set('a-datadir', String(this.info.dataDir ?? '—'));
  }

  private async loadSettings(): Promise<void> {
    const s = (await this.rpc.call('settings.get')) as Partial<Settings>;
    this.settings = { ...DEFAULT_SETTINGS, ...s };
    this.applySettings();
    document.dispatchEvent(new CustomEvent('goshell:settings', { detail: this.settings }));
  }

  private async loadProfiles(): Promise<void> {
    this.profiles = (await this.rpc.call('profile.list')) as Profile[];
    document.dispatchEvent(new CustomEvent('goshell:profiles', { detail: this.profiles }));
  }

  /** 供面板在保存/删除后刷新列表。 */
  async loadProfilesPublic(): Promise<void> {
    await this.loadProfiles();
  }

  // ------------------------------------------------------------ 编辑器

  /**
   * 编辑器挂在 .stage 里，和 .panes 并排：打开时 `.stage` 加 `is-split`
   * 把终端区压窄，关掉就还原。终端会因宽度变化自己 fit，不需要重建。
   */
  private initEditor(): void {
    this.editor = new EditorPane({
      onSave: async (path, content, docId, modTime, force) => {
        const res = (await this.rpc.call(
          'file.save',
          { path, content, docId, modTime, force },
          30000,
        )) as { modTime: number; size: number };
        return { modTime: Number(res.modTime), size: Number(res.size) };
      },
      onDirChange: (dir) => {
        // 关键联动：新开/重开的终端从这里起步。
        this.fileDir = dir;
      },
      onReveal: (path) => {
        void this.rpc.call('file.reveal', { path }).catch(() => {});
      },
      onOpenExternal: (path) => {
        void this.rpc.call('file.external', { path }).catch((err) => {
          this.notify(`打开失败：${(err as Error).message}`);
        });
      },
      onHistory: async (path) => {
        const res = (await this.rpc.call('file.history', { path })) as {
          sessions: VersionSession[];
          binary: boolean;
        };
        return { sessions: res.sessions ?? [], binary: !!res.binary };
      },
      onHistoryMark: async (path, content) => {
        await this.rpc.call('file.history.mark', { path, content });
      },
      onHistoryRead: async (path, id) => {
        return (await this.rpc.call('file.history.read', { path, id })) as {
          binary: boolean;
          content?: string;
          size: number;
        };
      },
      onRestore: async (path, id, modTime) => {
        return (await this.rpc.call(
          'file.restore',
          { path, id, modTime, force: false },
          30000,
        )) as { kind: string; doc?: Doc; preview?: Preview };
      },
      onXlsxSave: async (path, edits, modTime) => {
        const res = (await this.rpc.call(
          'file.xlsx.save',
          { path, edits, modTime, force: false },
          30000,
        )) as { modTime: number; size: number };
        return { modTime: Number(res.modTime), size: Number(res.size) };
      },
      onPdfEdit: async (path, action, page, modTime) => {
        await this.rpc.call('file.pdf.edit', { path, action, page, modTime }, 120000);
        return (await this.rpc.call('file.open', { path }, 60000)) as {
          kind: string;
          doc?: Doc;
          preview?: Preview;
        };
      },
      onClose: () => {
        document.getElementById('stage')?.classList.remove('is-split');
        this.refitPanes();
      },
    });
    document.getElementById('stage')!.appendChild(this.editor.el);
  }

  /** 文件树：懒加载 + 点文件即开。 */
  private initTree(): void {
    this.tree = new FileTree(document.getElementById('sb-tree')!, {
      list: async (path) => (await this.rpc.call('dir.list', { path })) as Entry[],
      open: (entry) => void this.openPath(entry.path),
    });

    document.getElementById('btn-open-dir')?.addEventListener('click', () => void this.openDir());
    document.getElementById('sb-close')?.addEventListener('click', () => this.hideSidebar());
    document.getElementById('sb-new-file')?.addEventListener('click', () => void this.createEntry(false));
    document.getElementById('sb-new-dir')?.addEventListener('click', () => void this.createEntry(true));
    document.getElementById('sb-refresh')?.addEventListener('click', () => {
      if (this.rootDir) void this.loadDir(this.rootDir);
    });

    // 上次打开的目录：重启后接着用，不必每次重新选。
    const last = localStorage.getItem('goshell:dir');
    if (last) {
      void this.rpc
        .call('dir.open', { path: last })
        .then((res) => this.applyDir(res as any))
        .catch(() => localStorage.removeItem('goshell:dir'));
    }
  }

  /** 弹原生面板选目录。 */
  async openDir(): Promise<void> {
    try {
      const res = (await this.rpc.call('dir.pick', {}, 0)) as any;
      if (!res || res.cancelled) return;
      this.applyDir(res);
    } catch (err) {
      this.notify(`打开目录失败：${(err as Error).message}`);
    }
  }

  private async loadDir(dir: string): Promise<void> {
    const res = (await this.rpc.call('dir.open', { path: dir })) as any;
    this.applyDir(res);
  }

  private applyDir(res: any): void {
    if (!res?.root) return;
    this.rootDir = String(res.root);
    localStorage.setItem('goshell:dir', this.rootDir);
    document.getElementById('sidebar')!.hidden = false;
    document.getElementById('sb-name')!.textContent = String(res.name || this.rootDir);
    void this.tree.show((res.entries ?? []) as Entry[]);
    this.refitPanes();
  }

  /** 收起侧栏（目录记忆保留，下次点按钮直接回来）。 */
  hideSidebar(): void {
    document.getElementById('sidebar')!.hidden = true;
    this.refitPanes();
  }

  /**
   * 在文件树里新建文件或目录。
   *
   * 落在哪里：选中的是目录就放它里面，选中的是文件就放同级，没选就放根。
   * 名字用侧栏顶部的内联输入框，不弹系统对话框——那会打断"边看目录边建"的节奏。
   */
  private async createEntry(isDir: boolean): Promise<void> {
    if (!this.rootDir) return;
    const dir = this.tree.targetDir(this.rootDir);
    const name = await this.askName(isDir ? '目录名' : '文件名，如 note.md');
    if (!name) return;

    try {
      const entry = (await this.rpc.call('fs.create', { dir, name, isDir })) as Entry;
      if (dir === this.rootDir) await this.loadDir(dir);
      else await this.tree.reload(dir);
      if (!isDir) void this.openPath(entry.path);
    } catch (err) {
      this.notify(`新建失败：${(err as Error).message}`);
    }
  }

  /** 侧栏内联输入：回车确认，Esc 取消。 */
  private askName(placeholder: string): Promise<string | null> {
    const box = document.getElementById('sb-new');
    const input = document.getElementById('sb-new-input') as HTMLInputElement | null;
    if (!box || !input) return Promise.resolve(null);

    box.hidden = false;
    input.value = '';
    input.placeholder = placeholder;
    input.focus();

    return new Promise((resolve) => {
      const onKey = (e: KeyboardEvent) => {
        if (e.key === 'Enter') {
          e.preventDefault();
          finish(input.value.trim() || null);
        } else if (e.key === 'Escape') {
          e.preventDefault();
          finish(null);
        }
      };
      const finish = (val: string | null) => {
        input.removeEventListener('keydown', onKey);
        input.removeEventListener('blur', onBlur);
        box.hidden = true;
        resolve(val);
      };
      const onBlur = () => finish(null);
      input.addEventListener('keydown', onKey);
      // 点到别处就当取消，避免输入框一直挂在那里。
      input.addEventListener('blur', onBlur);
    });
  }

  /** 按路径直接打开（文件树点击 / 自检用）。 */
  async openPath(path: string): Promise<void> {
    try {
      // 一次调用由后端决定"编辑"还是"预览"：扩展名表只存一份，不会漂移。
      const res = (await this.rpc.call('file.open', { path })) as OpenResult;
      if (res.kind === 'text') this.showDoc(res.doc as Doc);
      else this.showPreview(res.preview as Preview);
      this.tree.setActive(path);
    } catch (err) {
      this.notify(`打开失败：${(err as Error).message}`);
    }
  }

  /** 打开文件面板并载入编辑器。 */
  async openFile(): Promise<void> {
    try {
      // 超时传 0：面板可能被用户晾在那里很久，不能算超时。
      const res = (await this.rpc.call('file.pick', {}, 0)) as OpenResult | { cancelled?: boolean };
      if (!res || (res as any).cancelled) return;
      const out = res as OpenResult;
      if (out.kind === 'text') this.showDoc(out.doc as Doc);
      else this.showPreview(out.preview as Preview);
    } catch (err) {
      this.notify(`打开文件失败：${(err as Error).message}`);
    }
  }

  /** 把已读好的文档交给编辑器（自检也走这条路径）。 */
  showDoc(doc: Doc): void {
    this.editor.open(doc);
    document.getElementById('stage')!.classList.add('is-split');
    this.refitPanes();
  }

  /** 把二进制/Office 文件的预览交给面板。 */
  showPreview(pv: Preview): void {
    this.editor.openPreview(pv);
    document.getElementById('stage')!.classList.add('is-split');
    this.refitPanes();
  }

  get currentFileDir(): string {
    return this.fileDir;
  }

  /** 面板宽度变了，终端要重新量一次尺寸。 */
  private refitPanes(): void {
    requestAnimationFrame(() => {
      for (const key of this.panes) {
        this.tabs.find((t) => t.key === key)?.view.scheduleFit();
      }
    });
  }

  /** 轻量提示：写在当前终端里，不打断操作。 */
  notify(msg: string): void {
    const tab = this.tabs.find((t) => t.key === this.activeKey) ?? this.tabs[0];
    tab?.view.writeText(`\r\n\x1b[38;5;180m[${msg}]\x1b[0m\r\n`);
  }

  /**
   * 把文本插到当前终端光标处。
   *
   * 故意不追加回车：片段库/批量执行的语义是"帮你把命令摆好"，
   * 按不按回车由人决定——一条 rm -rf 被自动执行就晚了。
   */
  insertToActiveTerminal(text: string): boolean {
    const tab =
      this.tabs.find((t) => t.key === this.activeKey && !t.dead) ??
      this.tabs.filter((t) => !t.dead).pop();
    if (!tab?.sessionId) return false;
    this.rpc.sendInput(tab.sessionId, new TextEncoder().encode(text));
    tab.view.focus();
    return true;
  }

  /** 关掉浮层后把焦点还给终端，否则键盘输入会落到空处。 */
  focusActiveTerminal(): void {
    const tab = this.tabs.find((t) => t.key === this.activeKey);
    tab?.view.focus();
  }

  // ------------------------------------------------------------ 会话

  private makeView(): TermView {
    const view = new TermView({
      fontSize: this.settings.fontSize,
      fontFamily: this.settings.fontFamily,
      cursorStyle: this.settings.cursorStyle,
      cursorBlink: this.settings.cursorBlink,
      onInput: (bytes) => {
        const tab = this.tabs.find((t) => t.view === view);
        if (!tab?.sessionId || tab.dead) return;
        this.rpc.sendInput(tab.sessionId, bytes);
      },
      onResize: (cols, rows) => {
        const tab = this.tabs.find((t) => t.view === view);
        if (!tab?.sessionId) return;
        this.rpc.call('term.resize', { sessionId: tab.sessionId, cols, rows }).catch(() => {});
      },
    });
    return view;
  }

  async newLocal(shellOverride?: string): Promise<void> {
    const key = `t${++this.seq}`;
    const shell = shellOverride ?? (this.settings.shell || undefined);
    const view = this.makeView();
    const tab: Tab = {
      key,
      sessionId: '',
      title: '本地终端',
      kind: 'local',
      shell,
      dir: this.fileDir || undefined,
      view,
      booted: false,
      dead: false,
    };
    this.tabs.push(tab);
    this.placeTab(key);
    this.renderPanes();

    await this.openLocalInto(tab, false);
  }

  /** 在已有标签里拉起本地 shell。retry 为真时表示这是重连，出错不丢标签。 */
  private async openLocalInto(tab: Tab, retry: boolean): Promise<void> {
    const gen = (tab.gen = (tab.gen ?? 0) + 1);
    // 等一帧让容器量出真实尺寸，再把准确的 cols/rows 送给后端。
    await raf();
    tab.view.scheduleFit();
    await raf();

    try {
      const res = await this.rpc.call('term.open', {
        kind: 'local',
        shell: tab.shell,
        // 跟随编辑器：打开文件后新开的终端直接落在该文件所在目录。
        dir: tab.dir,
        cols: tab.view.cols,
        rows: tab.view.rows,
      });
      // 连接在途时用户可能已经关掉标签，或者这个标签已经被另一次
      // 打开/重连抢先接管：后端会话必须立刻收掉，否则它会挂在后端
      // 一直占着一个 PTY，前端这边已经没有任何入口能关它。
      if (!this.tabs.includes(tab) || tab.gen !== gen) {
        this.rpc.call('term.close', { sessionId: res.sessionId }).catch(() => {});
        return;
      }
      this.attachSession(tab, res);
      tab.view.focus();
      // 已经有输出说明 shell 起来了，不必再显示"正在启动"。
      if (!retry && !this.flushEarly(tab)) this.showBooting(tab);
    } catch (err) {
      if (!this.tabs.includes(tab)) return; // 标签已关，错误无处显示
      const msg = (err as Error).message;
      tab.dead = true;
      tab.exitMsg = msg;
      tab.title = '启动失败';
      tab.view.writeText(`\x1b[31m${msg}\x1b[0m\r\n`);
      this.renderTabs();
      this.renderPanes();
      if (!retry) return; // 新标签也保留，用户可以直接点"重新连接"
    }
  }

  async connectSsh(req: SshRequest): Promise<void> {
    const key = `t${++this.seq}`;
    const view = this.makeView();
    const title = req.title || `${req.user}@${req.host}`;
    const tab: Tab = {
      key,
      sessionId: '',
      title,
      kind: 'ssh',
      host: req.host,
      conn: req,
      view,
      booted: false,
      dead: false,
    };
    this.tabs.push(tab);
    this.placeTab(key);
    this.renderPanes();

    await this.openSshInto(tab, false);
  }

  /**
   * 在已有标签里建立 SSH 会话；retry 为真时是重连，失败要留在原地给重试入口。
   * 返回是否连上，供自动重连决定"清账"还是"继续退避"。
   */
  private async openSshInto(tab: Tab, retry: boolean): Promise<boolean> {
    const req = tab.conn;
    if (!req) return false;

    const gen = (tab.gen = (tab.gen ?? 0) + 1);
    await raf();
    tab.view.scheduleFit();
    await raf();

    tab.view.writeText(
      `\x1b[38;5;109m正在${retry ? '重新' : ''}连接 ${req.user}@${req.host}:${req.port}…\x1b[0m\r\n`,
    );

    try {
      const res = await this.rpc.call(
        'term.open',
        {
          kind: 'ssh',
          profileId: req.profileId,
          ssh: {
            host: req.host,
            port: req.port,
            user: req.user,
            authType: req.authType,
            password: req.password,
            keyPath: req.keyPath,
            keyPassphrase: req.keyPassphrase,
            title: tab.title,
            savePassword: req.savePassword,
          },
          cols: tab.view.cols,
          rows: tab.view.rows,
        },
        OPEN_TIMEOUT_MS,
      );
      // 连接是异步的：等待期间用户可能已经按 Ctrl+W 关掉这个标签，
      // 也可能已经被另一次重连/认领抢先接管（通道恢复与退避定时器
      // 同时发生时就是这样）。那种情况下后端会话已经建好却没人认领——
      // 必须立刻关掉，否则一条 SSH 会话会永久挂在后端，还会占掉
      // 服务端 MaxSessions 的名额，让下一次连接被拒。
      if (!this.tabs.includes(tab) || tab.gen !== gen) {
        this.rpc.call('term.close', { sessionId: res.sessionId }).catch(() => {});
        return false;
      }
      this.attachSession(tab, res);
      tab.view.focus();
      this.flushEarly(tab);
      return true;
    } catch (err) {
      const msg = (err as Error).message;

      // 标签已经关掉了：错误无处可显示，也不必复活它。
      if (!this.tabs.includes(tab)) return false;

      tab.view.writeText(`\x1b[31m${msg}\x1b[0m\r\n`);
      tab.dead = true;
      tab.exitMsg = msg;

      if (!retry) {
        // 新建的连接：错误详情已经在连接面板里展示，留一个死标签只会堆积垃圾。
        this.closeTab(tab.key);
        throw err;
      }
      // 重连失败：标签留着，横幅上还能再点一次。
      this.renderTabs();
      this.renderPanes();
      return false;
    }
  }

  /**
   * 会话结束后在原标签里重连。
   *
   * 不新开标签是有原因的：用户是在这个格子里干活，退出/掉线只是中断，
   * 重连应该回到原位。连接参数（含密码，仅进程内存）还在 tab.conn 里，
   * 所以点一下就能接上，不必回连接面板重填。
   */
  async reconnectTab(key: string): Promise<void> {
    const tab = this.tabs.find((t) => t.key === key);
    if (!tab || !tab.dead) return;

    if (tab.kind === 'ssh' && !tab.conn) {
      // 没有连接参数就退回连接面板，让用户重新选。
      document.dispatchEvent(new CustomEvent('goshell:open-connect'));
      return;
    }

    this.clearExitBanner(tab);
    // 手动重连会接管节奏，把自动重试的账清掉，否则两套定时器会互相打架。
    this.clearRetryTimer(tab);
    tab.retrying = false;
    tab.retryAttempt = 0;
    tab.retryDeadline = undefined;
    tab.dead = false;
    tab.exitMsg = undefined;
    // 新会话不会重放旧输出，先把屏幕清干净；保留实例是因为重开 xterm 更慢。
    tab.view.reset();
    // 已经自己写了"正在重新连接…"，就不用启动遮罩再盖一层。
    tab.booted = true;
    this.renderTabs();
    this.renderPanes();

    if (tab.kind === 'ssh') await this.openSshInto(tab, true);
    else await this.openLocalInto(tab, true);
  }

  /**
   * 会话结束的统一入口。
   *
   * code < 0 表示链路断了（不是用户想退出），SSH 会话按退避自动重连；
   * code >= 0 是用户主动 exit，只给手动入口——否则用户越退它越连，
   * 永远关不掉。
   */
  handleSessionExit(tab: Tab, code: number): void {
    tab.dead = true;
    mxSessionExit(tab.key);
    tab.exitMsg = describeExit(tab.kind, code);
    this.markBooted(tab);
    tab.view.writeText('\r\n\x1b[38;5;109m[' + tab.exitMsg + ']\x1b[0m\r\n');
    this.renderTabs();

    if (tab.kind === 'ssh' && code < 0 && tab.conn) {
      this.scheduleReconnect(tab);
      return;
    }
    // 横幅挂在格子上，所以要把格子重画一遍；已死的会话不会再显示启动遮罩。
    this.renderPanes();
  }

  /** 安排下一次自动重连：1s → 2s → 4s → 8s → 15s，之后固定 15s。 */
  private scheduleReconnect(tab: Tab): void {
    if (!this.tabs.includes(tab)) return;

    this.clearRetryTimer(tab);
    const attempt = (tab.retryAttempt ?? 0) + 1;
    tab.retryAttempt = attempt;
    tab.retrying = true;

    const delay = retryDelayMs(attempt - 1) + retryJitterMs();
    tab.retryDeadline = Date.now() + delay;
    tab.retryTimer = window.setTimeout(() => {
      tab.retryTimer = undefined;
      void this.runAutoReconnect(tab);
    }, delay);

    // 倒计时每半秒刷一次：静止的横幅会让人以为程序卡住了。
    if (!tab.retryTicker) {
      tab.retryTicker = window.setInterval(() => this.tickRetry(tab), 500);
    }

    this.renderPanes();
  }

  private tickRetry(tab: Tab): void {
    const label = tab.bannerEl?.querySelector('.exit-text');
    if (!label) {
      // 横幅还没挂上（例如标签在格子外），补一次渲染。
      this.renderPanes();
      return;
    }
    label.textContent = this.retryText(tab);
  }

  private retryText(tab: Tab): string {
    const left = Math.max(0, Math.ceil(((tab.retryDeadline ?? Date.now()) - Date.now()) / 1000));
    return `连接已断开，${left}s 后第 ${tab.retryAttempt ?? 1} 次自动重连…`;
  }

  private async runAutoReconnect(tab: Tab): Promise<void> {
    if (!this.tabs.includes(tab) || !tab.retrying) return;

    tab.dead = false;
    tab.booted = true;
    this.renderTabs();
    this.renderPanes();

    const ok = await this.openSshInto(tab, true);
    // 重连途中标签被关掉了：不要再排下一轮，否则定时器会一直空转。
    if (!this.tabs.includes(tab)) return;

    if (ok) {
      this.clearRetryTimer(tab);
      tab.retrying = false;
      tab.retryAttempt = 0;
      tab.retryDeadline = undefined;
      tab.view.writeText('\x1b[38;5;114m[已自动重连]\x1b[0m\r\n');
      this.renderPanes();
      return;
    }
    // 仍连不上：openSshInto 已把标签标回 dead，继续退避。
    this.scheduleReconnect(tab);
  }

  /** 用户主动停止自动重连，退回"手动重连"的横幅。 */
  private stopRetry(tab: Tab): void {
    this.clearRetryTimer(tab);
    tab.retrying = false;
    tab.retryAttempt = 0;
    tab.retryDeadline = undefined;
    this.renderPanes();
  }

  private clearRetryTimer(tab: Tab): void {
    if (tab.retryTimer) window.clearTimeout(tab.retryTimer);
    if (tab.retryTicker) window.clearInterval(tab.retryTicker);
    tab.retryTimer = undefined;
    tab.retryTicker = undefined;
  }

  /**
   * 仅供 GOSHELL_SELFTEST：不建真实连接，直接构造一条 SSH 标签并模拟掉线，
   * 用来验证自动重连的状态机（进入退避、横幅文案、停止与清理）。
   * 真实链路的重连无法在自检里造出来——那需要一台真的服务器。
   */
  debugSpawnDroppedSsh(): string {
    const key = `t${++this.seq}`;
    const tab: Tab = {
      key,
      sessionId: '',
      title: '掉线探针',
      kind: 'ssh',
      host: '127.0.0.1',
      conn: { host: '127.0.0.1', port: 1, user: 'probe', authType: 'password', password: '' },
      view: this.makeView(),
      booted: true,
      dead: false,
    };
    this.tabs.push(tab);
    this.placeTab(key);
    this.renderPanes();
    this.handleSessionExit(tab, -1);
    return key;
  }

  /** 把后端返回的会话挂到标签上，重连时覆盖旧的 sessionId。 */
  private attachSession(tab: Tab, res: any): void {
    // SSH 会话没法在建立时指定工作目录（ssh 协议里没有这个字段），
    // 只能在拿到提示符后补一条 cd。记下来，等首屏输出再发。
    if (tab.kind === 'ssh' && this.fileDir) tab.chdir = this.fileDir;
    const sid = String(res?.sessionId ?? '');
    if (tab.sessionId && tab.sessionId !== sid) this.earlyData.delete(tab.sessionId);
    tab.sessionId = sid;
    tab.title = String(res?.title || tab.title);
    tab.dead = false;
    tab.exitMsg = undefined;
    this.clearExitBanner(tab);
    this.renderTabs();
    this.updateTitle();
    // 新连接建立后，若 SFTP 面板正开着，让它把这一台机器的主目录列出来。
    this.notifyActiveTab();
  }

  closeTab(key: string): void {
    const idx = this.tabs.findIndex((t) => t.key === key);
    if (idx < 0) return;
    const tab = this.tabs[idx];
    if (tab.sessionId) this.rpc.call('term.close', { sessionId: tab.sessionId }).catch(() => {});
    // 批量执行在跑时关掉目标：后端 term.exit 事件发布时标签已经摘除，
    // 事件路径找不到它——必须在这里主动收账，否则该目标要干等 20 秒超时。
    mxSessionExit(tab.key);
    // 会话没了，退避重连也必须停，否则定时器还会去连一台已经关掉的标签。
    this.clearRetryTimer(tab);
    tab.retrying = false;
    this.clearBoot(tab);
    this.clearExitBanner(tab);
    // 先摘出数组再销毁视图：万一 dispose 抛错，列表也不会残留幽灵会话。
    this.tabs.splice(idx, 1);
    tab.view.dispose();

    const p = this.panes.indexOf(key);
    if (p >= 0) {
      this.panes.splice(p, 1);
      if (this.focusIndex >= this.panes.length) {
        this.focusIndex = Math.max(0, this.panes.length - 1);
      }
    }
    this.renderTabs();
    this.renderPanes();
  }

  /** 把会话放进格子：有空位就占新格，装不下就先把布局升一档。 */
  private placeTab(key: string): void {
    // 先尝试扩容布局，让新终端真的"多出来一格"，
    // 而不是默默把焦点格里的会话顶回标签栏。
    if (this.panes.length >= layoutById(this.layout).capacity) {
      this.growLayout(this.panes.length + 1);
    }

    const cap = layoutById(this.layout).capacity;
    if (this.panes.length < cap) {
      this.panes.push(key);
      this.focusIndex = this.panes.length - 1;
    } else if (this.panes.length === 0) {
      this.panes.push(key);
      this.focusIndex = 0;
    } else {
      this.panes[this.focusIndex] = key;
    }
    this.renderTabs();
  }

  /**
   * 按当前布局的方向升一档，直到能装下 needed 个格子。
   * 列布局走 cols2 → cols3 → 四宫格，行布局走 rows2 → rows3 → 四宫格。
   */
  private growLayout(needed: number): boolean {
    const colChain: LayoutId[] = ['cols2', 'cols3', 'grid2x2'];
    const rowChain: LayoutId[] = ['rows2', 'rows3', 'grid2x2'];
    const chain = layoutById(this.layout).group === 'row' ? rowChain : colChain;
    const from = Math.max(chain.indexOf(this.layout), 0);

    for (let i = from + 1; i < chain.length; i++) {
      if (layoutById(chain[i]).capacity >= needed) {
        this.layout = chain[i];
        return true;
      }
    }
    return false;
  }

  activateTab(key: string): void {
    const inPane = this.panes.indexOf(key);
    if (inPane >= 0) {
      this.focusIndex = inPane;
    } else {
      // 不在任何格子里的会话：放进焦点格，原格内容退回标签栏。
      this.panes[this.focusIndex] = key;
    }
    this.renderTabs();
    this.renderPanes();
    this.tabs.find((t) => t.key === key)?.view.focus();
    this.notifyActiveTab();
  }

  focusPane(index: number): void {
    if (index === this.focusIndex || index < 0 || index >= this.panes.length) return;
    this.focusIndex = index;
    this.renderTabs();
    this.renderPanes();
    this.tabs.find((t) => t.key === this.panes[index])?.view.focus();
    this.notifyActiveTab();
  }

  /**
   * 通知订阅者"当前会话变了"。
   *
   * SFTP 面板靠它决定要不要重新列目录：用户切到另一台机器的标签时，
   * 面板里还挂着上一台的路径，点上传就会传到错误的机器上。
   * 用 DOM 事件而不是直接 import：app 与侧栏面板之间不应再长一条
   * 互相引用的边（sftp.ts 已经 import 了 app）。
   */
  private notifyActiveTab(): void {
    document.dispatchEvent(new CustomEvent('goshell:active-tab', { detail: { key: this.activeKey } }));
  }

  /**
   * 给格子打编号：本地终端用「本地终端 N」，SSH 用「序号 · 主机」。
   * 编号取的是它在标签栏里的位置，关掉中间的会话后会跟着重排。
   */
  private stampPaneNo(pane: HTMLElement, tab: Tab): void {
    const index = this.tabs.indexOf(tab) + 1;
    let el = pane.querySelector<HTMLElement>('.pane-no');
    if (!el) {
      el = document.createElement('span');
      el.className = 'pane-no';
      pane.appendChild(el);
    }
    const label = tab.kind === 'local' ? `本地终端 ${index}` : `${index} · ${tab.host ?? 'ssh'}`;
    el.textContent = label;
    el.title = tab.title;
  }

  /**
   * Ctrl+数字 的续输窗口（毫秒）。
   *
   * 连按可以组成任意位数（Ctrl+1 Ctrl+2 → 第 12 个），所以不能按一下就跳：
   * 必须等一个极短的窗口，确认用户没有继续按数字。260ms 比正常连按间隔
   * 宽裕，单次跳转的体感延迟又几乎察觉不到。
   */
  private static readonly GOTO_WINDOW_MS = 260;
  private gotoDigits = '';
  private gotoTimer = 0;

  /**
   * 累积一位编号。窗口内的按键拼成多位数，窗口结束就跳转。
   * 标签栏本身带编号徽标，这里只做"按数字直达"，不设 1–9 的上限。
   */
  private pushGotoDigit(digit: string): void {
    if (this.gotoTimer) window.clearTimeout(this.gotoTimer);
    this.gotoDigits += digit;
    // 位数超过终端总数就不会有合法编号了：只保留最后几位，避免输错时越等越长。
    const maxDigits = String(this.tabs.length).length;
    if (this.gotoDigits.length > maxDigits) this.gotoDigits = digit;

    this.showGotoHint(this.gotoDigits);
    this.gotoTimer = window.setTimeout(() => {
      const n = Number.parseInt(this.gotoDigits, 10);
      this.gotoDigits = '';
      this.gotoTimer = 0;
      this.hideGotoHint();
      if (Number.isFinite(n) && n >= 1 && n <= this.tabs.length) this.gotoTab(n - 1);
    }, App.GOTO_WINDOW_MS);
  }

  /** 输入期间的轻量提示，复用编号条的样式；只显示数字，不抢焦点。 */
  private showGotoHint(digits: string): void {
    let box = document.querySelector<HTMLElement>('.goto-no');
    if (!box) {
      box = document.createElement('div');
      box.className = 'goto-no';
      document.getElementById('stage')?.append(box);
    }
    box.textContent = `跳到终端 ${digits}`;
  }

  private hideGotoHint(): void {
    document.querySelector('.goto-no')?.remove();
  }

  /** 切到标签栏里第 index 个终端（从 0 起）。不存在则忽略。 */
  gotoTab(index: number): void {
    const tab = this.tabs[index];
    if (tab) this.activateTab(tab.key);
  }

  // ------------------------------------------------------------ 布局

  setLayout(id: LayoutId): void {
    this.layout = id;
    // 作废所有在途的补格流程：用户这一下是新的意图，
    // 上一轮还没跑完的 fillPanes 不该再往里塞会话。
    const epoch = ++this.layoutEpoch;
    const cap = layoutById(id).capacity;

    // 容量变小：多余的格子退回标签栏，会话本身不关。
    if (this.panes.length > cap) this.panes.length = cap;
    if (this.focusIndex >= this.panes.length) this.focusIndex = Math.max(0, this.panes.length - 1);

    this.renderPanes();
    this.renderTabs();

    // 容量变大：把空格补满，克隆当前会话以保证还是同一台机器。
    if (this.panes.length < cap) void this.fillPanes(cap, epoch);
  }

  /**
   * 补充空格。epoch 是发起时的布局代次，每轮都要重新核对。
   *
   * 补格是"异步长流程"（每次克隆都要建一条会话）。用户完全可能在一轮
   * 跑完之前再切一次布局；旧循环如果继续跑，它克隆出来的会话会通过
   * placeTab → growLayout 把用户刚选的布局顶掉。
   */
  private async fillPanes(cap: number, epoch: number): Promise<void> {
    this.fillEpoch = epoch;
    try {
      while (epoch === this.layoutEpoch && this.panes.length < cap) {
        const before = new Set(this.tabs.map((t) => t.key));
        const src = this.tabs.find((t) => t.key === this.activeKey) ?? this.tabs[0];
        try {
          if (src) await this.cloneTab(src.key);
          else await this.newLocal();
        } catch {
          // 克隆失败（例如 SSH 已断开）就停止补格，别把错误刷满屏幕。
          break;
        }

        if (epoch === this.layoutEpoch) continue;

        // 这一轮补格已经过期（用户在克隆途中又切了布局）：
        // 把刚建出来的会话退回标签栏，别让它通过 growLayout 顶掉新布局。
        for (const t of this.tabs) {
          if (before.has(t.key)) continue;
          const at = this.panes.indexOf(t.key);
          if (at >= 0) this.panes.splice(at, 1);
        }
        if (this.focusIndex >= this.panes.length) {
          this.focusIndex = Math.max(0, this.panes.length - 1);
        }
        this.renderPanes();
        this.renderTabs();
        break;
      }
    } finally {
      if (this.fillEpoch === epoch) this.fillEpoch = 0;
    }
  }

  // ------------------------------------------------------------ 克隆 / 关闭其他

  async cloneTab(key: string): Promise<void> {
    const src = this.tabs.find((t) => t.key === key);
    if (!src) return;

    if (src.kind === 'ssh' && src.conn) {
      // 连接池复用同一条 SSH 连接，所以克隆不需要密码。
      await this.connectSsh({ ...src.conn, title: src.title });
      return;
    }
    await this.newLocal(src.shell);
  }

  closeOthers(keepKey: string): void {
    for (const t of [...this.tabs]) {
      if (t.key === keepKey) continue;
      try {
        this.closeTab(t.key);
      } catch {
        // 单个会话关闭失败不应该让其余会话留在原地。
      }
    }
  }

  // ------------------------------------------------------------ 菜单

  private ctxTarget = '';

  private openCtxMenu(x: number, y: number, key: string): void {
    const menu = document.getElementById('ctx-menu');
    if (!menu) return;
    this.ctxTarget = key;
    menu.hidden = false;

    // "重新连接"只对已结束的会话有意义，活着的时候藏起来免得误点。
    const tab = this.tabs.find((t) => t.key === key);
    menu.querySelectorAll<HTMLElement>('[data-ctx="reconnect"]').forEach((el) => {
      el.hidden = !tab?.dead;
    });

    const rect = menu.getBoundingClientRect();
    const left = Math.max(8, Math.min(x, window.innerWidth - rect.width - 8));
    const top = Math.max(8, Math.min(y, window.innerHeight - rect.height - 8));
    menu.style.left = `${left}px`;
    menu.style.top = `${top}px`;
  }

  private toggleLayoutMenu(force?: boolean): void {
    const menu = document.getElementById('layout-menu');
    const btn = document.getElementById('btn-layout');
    if (!menu || !btn) return;
    const next = force ?? menu.hidden;

    if (next) {
      this.buildLayoutMenu();
      menu.hidden = false;
      btn.classList.add('is-on');
      const r = btn.getBoundingClientRect();
      const rect = menu.getBoundingClientRect();
      const left = Math.max(12, Math.min(r.right - rect.width, window.innerWidth - rect.width - 12));
      menu.style.left = `${left}px`;
      menu.style.top = `${Math.round(r.bottom + 8)}px`;
    } else {
      menu.hidden = true;
      btn.classList.remove('is-on');
    }
  }

  private buildLayoutMenu(): void {
    const colHost = document.getElementById('layout-col');
    const rowHost = document.getElementById('layout-row');
    if (!colHost || !rowHost) return;

    const make = (def: (typeof LAYOUTS)[number]) => {
      const btn = document.createElement('button');
      btn.className = 'layout-item';
      btn.classList.toggle('is-active', def.id === this.layout);
      btn.title = `${def.label} · 最多 ${def.capacity} 格`;
      btn.innerHTML =
        `<svg class="layout-preview" viewBox="0 0 20 16" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round">${def.preview}</svg>` +
        `<span>${def.label}</span>`;
      btn.addEventListener('click', () => {
        this.setLayout(def.id);
        this.toggleLayoutMenu(false);
      });
      return btn;
    };

    colHost.replaceChildren(...LAYOUTS.filter((l) => l.group === 'col').map(make));
    rowHost.replaceChildren(...LAYOUTS.filter((l) => l.group === 'row').map(make));
  }

  // ------------------------------------------------------------ 渲染

  private ensurePanes(count: number): void {
    const host = $('.panes');
    while (this.paneEls.length < count) {
      const index = this.paneEls.length;
      const pane = document.createElement('div');
      pane.className = 'pane';
      pane.hidden = true;
      pane.addEventListener('mousedown', () => this.focusPane(index));
      host.appendChild(pane);
      this.paneEls.push(pane);
    }
  }

  renderPanes(): void {
    const def = layoutById(this.layout);
    const n = this.panes.length;
    const hint = document.getElementById('stage-hint')!;
    hint.hidden = n > 0;

    this.ensurePanes(def.capacity);

    const host = $('.panes');
    const shape = shapeFor(def, n);
    host.classList.toggle('is-single', n <= 1);
    host.style.gridTemplateAreas = n > 0 ? shape.areas : '"a"';
    host.style.gridTemplateColumns = n > 0 ? shape.cols : '1fr';
    host.style.gridTemplateRows = n > 0 ? shape.rows : '1fr';

    this.paneEls.forEach((pane, i) => {
      const key = this.panes[i];
      const tab = key ? this.tabs.find((t) => t.key === key) : undefined;
      if (!tab || i >= n) {
        pane.hidden = true;
        pane.dataset.key = '';
        return;
      }
      pane.hidden = false;
      pane.dataset.key = key;
      // grid-template-areas 里的名字依次是 a / b / c / d。
      pane.style.gridArea = String.fromCharCode(97 + i);
      pane.classList.toggle('is-focused', i === this.focusIndex);
      // 编号角标：会话一多，"这是第几个终端"比标题更有用。
      this.stampPaneNo(pane, tab);
      // 批量模式下的选中角标（非批量模式时这里只负责清掉残留）。
      decoratePane(pane, tab);
      // mount 内部判断是否已 open：布局变化只是移动 DOM，不重建终端。
      tab.view.mount(pane);
      // 会话结束时给一条可点的出路，而不是让用户对着"卡住的终端"猜。
      if (tab.dead) this.showExitBanner(tab, pane);
      else this.clearExitBanner(tab);
      if (!tab.booted && !tab.dead) this.showBooting(tab, pane);
    });

    requestAnimationFrame(() => {
      for (const key of this.panes) {
        this.tabs.find((t) => t.key === key)?.view.scheduleFit();
      }
    });
  }

  renderTabs(): void {
    const strip = document.getElementById('tabstrip')!;
    const show = this.tabs.length > 1 || this.tabstripPinned;
    strip.hidden = !show;
    if (!show) return;

    strip.replaceChildren(
      ...this.tabs.map((tab) => {
        const el = document.createElement('div');
        el.className = 'tab';
        el.classList.toggle('is-active', tab.key === this.activeKey);
        el.classList.toggle('dead', tab.dead);
        el.classList.toggle('is-offscreen', !this.panes.includes(tab.key));
        el.dataset.key = tab.key;

        const dot = document.createElement('span');
        dot.className = 'tab-dot';

        // 编号：三个"本地终端"并排时，靠它分辨是第几个。
        const no = document.createElement('span');
        no.className = 'tab-no';
        no.textContent = String(this.tabs.indexOf(tab) + 1);

        const label = document.createElement('span');
        label.className = 'tab-label';
        label.textContent = tab.title;

        const x = document.createElement('button');
        x.className = 'tab-x';
        x.title = '关闭';
        x.innerHTML =
          '<svg viewBox="0 0 10 10" stroke="currentColor" stroke-width="1.2" fill="none"><path d="M2 2l6 6M8 2l-6 6"/></svg>';
        x.addEventListener('click', (e) => {
          e.stopPropagation();
          this.closeTab(tab.key);
        });

        el.append(dot, no, label, x);
        el.addEventListener('click', () => this.activateTab(tab.key));
        el.addEventListener('auxclick', (e) => {
          if (e.button === 1) this.closeTab(tab.key);
        });
        el.addEventListener('contextmenu', (e) => {
          e.preventDefault();
          this.openCtxMenu(e.clientX, e.clientY, tab.key);
        });
        return el;
      }),
    );
  }

  toggleTabstrip(): void {
    this.tabstripPinned = !this.tabstripPinned;
    this.renderTabs();
  }

  updateTitle(): void {
    // 标题栏刻意留白：会话身份靠每个格子的编号角标来认，
    // 顶部再重复一遍产品名只是占地方。
  }

  /** 回放早于 sessionId 到达的输出；返回是否真的有数据被回放。 */
  private flushEarly(tab: Tab): boolean {
    const queue = this.earlyData.get(tab.sessionId);
    if (!queue || queue.length === 0) return false;
    for (const chunk of queue) tab.view.write(chunk);
    this.earlyData.delete(tab.sessionId);
    this.markBooted(tab);
    return true;
  }

  private showBooting(tab: Tab, pane?: HTMLElement): void {
    if (tab.bootEl) return;
    const target = pane ?? tab.view.host.parentElement;
    if (!target) return;

    // 本地 shell 与远程会话卡在不同的地方，提示也要分开：
    // 对着 SSH 会话说"登录 profile 慢"只会误导排查方向。
    const local = tab.kind === 'local';
    const base = local ? '正在启动 shell…' : '正在建立 SSH 连接…';
    const el = document.createElement('div');
    el.className = 'booting';
    el.innerHTML = `<span class="spin"></span><span>${base}</span>`;
    target.appendChild(el);
    tab.bootEl = el;

    const label = () => el.querySelector('span:last-child');
    const startedAt = performance.now();

    // 秒数要一直走，否则用户看到静止的"正在启动"只会以为卡死了。
    // 3 秒后把可能的原因直接写出来：本地是 profile 里的阻塞命令，
    // 远程是网络 / sshd 反解 / 主机密钥。
    const tick = () => {
      const l = label();
      if (!l) return;
      const s = (performance.now() - startedAt) / 1000;
      if (s < 3) {
        l.textContent = base;
      } else if (s < 8) {
        l.textContent = local
          ? `${base} ${s.toFixed(1)}s（登录 profile 在跑初始化脚本）`
          : `${base} ${s.toFixed(1)}s（网络较慢，或远端 sshd 在反解客户端地址）`;
      } else {
        l.textContent = local
          ? `启动已 ${s.toFixed(0)}s：登录 profile 里可能有阻塞命令（如 pyenv rehash）。可在「设置 → 终端 → 本地 shell」改用 /bin/bash 或 /bin/sh。`
          : `握手已 ${s.toFixed(0)}s：确认端口是否为 SSH、安全组是否放通，以及主机密钥是否被改动。`;
      }
    };

    tick();
    tab.bootTimer = window.setInterval(tick, 500);
  }

  private markBooted(tab: Tab): void {
    tab.booted = true;
    this.clearBoot(tab);
    // 首屏输出到了，说明登录 shell 的 rc 基本跑完，这时再发 cd 才不会被吞。
    if (tab.chdir) {
      const dir = tab.chdir;
      tab.chdir = undefined;
      window.setTimeout(() => this.applyRemoteDir(tab, dir), 350);
    }
  }

  /**
   * 让远端 shell 切到编辑器当前目录。
   *
   * ssh 协议里没有"启动时指定工作目录"这回事，只能等提示符出来后补一条 cd。
   * 目录在远端不存在时保持登录目录——本机路径在服务器上通常并不存在，
   * 这种情况下静默不动比报一个错更合适。
   */
  private applyRemoteDir(tab: Tab, dir: string): void {
    if (!tab.sessionId || tab.dead) return;
    // 单引号转义：路径里可能有空格或引号。
    const q = dir.replace(/'/g, `'\\''`);
    // 不用 `builtin cd`：POSIX sh/dash 没有 builtin 这个命令，远端是这类
    // shell 时目录联动会静默失效。cd 本身就是内建命令，直接调用即可。
    const cmd = `[ -d '${q}' ] && cd '${q}' || true\r`;
    this.rpc.sendInput(tab.sessionId, new TextEncoder().encode(cmd));
  }

  // ------------------------------------------------------------ 退出横幅

  /**
   * 会话结束后在格子底部给一条横幅。
   *
   * 两种状态共用一条横幅：
   *   退避中  → 「连接已断开，4s 后第 2 次自动重连…」+「立即重连」「停止重试」
   *   已停止  → 「连接已断开」+「重新连接」「关闭」
   *
   * 挂在格子上而不是写进终端缓冲区，是因为终端里写什么都会被后续输出
   * 顶走，而且没法点。会话死了以后这块区域本来也不会再有输出。
   */
  private showExitBanner(tab: Tab, pane: HTMLElement): void {
    const retrying = !!tab.retrying;
    const text = retrying ? this.retryText(tab) : (tab.exitMsg ?? '会话已结束');

    if (tab.bannerEl && tab.bannerEl.parentElement === pane) {
      const label = tab.bannerEl.querySelector('.exit-text');
      if (label) label.textContent = text;
      // 按钮文案随状态切换；点击行为在创建时的闭包里按 tab.retrying 动态判断。
      const main = tab.bannerEl.querySelector<HTMLButtonElement>('.exit-retry');
      if (main) main.textContent = retrying ? '立即重连' : '重新连接';
      const stop = tab.bannerEl.querySelector<HTMLButtonElement>('.exit-close');
      if (stop) stop.textContent = retrying ? '停止重试' : '关闭';
      return;
    }
    this.clearExitBanner(tab);

    const el = document.createElement('div');
    el.className = 'exit-banner';
    el.classList.toggle('is-retrying', retrying);

    const label = document.createElement('span');
    label.className = 'exit-text';
    label.textContent = text;

    const retry = document.createElement('button');
    retry.className = 'exit-retry';
    retry.textContent = retrying ? '立即重连' : '重新连接';
    retry.addEventListener('click', (e) => {
      e.stopPropagation();
      if (tab.retrying) {
        // 用户不想等：清掉定时器，立刻试这一次。
        this.clearRetryTimer(tab);
        void this.runAutoReconnect(tab);
      } else {
        void this.reconnectTab(tab.key);
      }
    });

    const close = document.createElement('button');
    close.className = 'exit-close';
    close.textContent = retrying ? '停止重试' : '关闭';
    close.addEventListener('click', (e) => {
      e.stopPropagation();
      if (tab.retrying) this.stopRetry(tab);
      else this.closeTab(tab.key);
    });

    el.append(label, retry, close);
    pane.appendChild(el);
    tab.bannerEl = el;
  }

  private clearExitBanner(tab: Tab): void {
    tab.bannerEl?.remove();
    tab.bannerEl = undefined;
  }

  private clearBoot(tab: Tab): void {
    if (tab.bootTimer) window.clearInterval(tab.bootTimer);
    tab.bootTimer = undefined;
    tab.bootEl?.remove();
    tab.bootEl = undefined;
  }

  // ------------------------------------------------------------ 设置

  /** 自定义壁纸的访问地址：走后端 HTTP，dev 与打包后行为一致。 */
  wallpaperUrl(name: string): string {
    // 由 Wails 的资源服务提供，与页面同源，不需要 token。
    return `/wallpaper/${encodeURIComponent(name)}`;
  }

  /**
   * 把 settings.background 落成四个 CSS 变量。
   *
   * 分成 image / size / position / filter 四路，是因为「同一张图裁出不同构图」
   * 和「同一张图调不同色调」都只是参数差异，不需要真的准备十个文件。
   */
  private applyBackground(value: string): void {
    const root = document.documentElement;
    const set = (name: string, v: string) => root.style.setProperty(name, v);

    if (isCustomWallpaper(value)) {
      set('--bg-image', `url("${this.wallpaperUrl(value.slice(CUSTOM_PREFIX.length))}")`);
      set('--bg-size', 'cover');
      set('--bg-position', 'center');
      set('--bg-filter', 'none');
      return;
    }

    const wp = wallpaperById(value);
    if (!wp.src) {
      // 纯色壁纸：直接把 CSS 值当背景图，和其它壁纸走同一条路径。
      set('--bg-image', wp.color ?? 'none');
      set('--bg-size', 'cover');
      set('--bg-position', 'center');
      set('--bg-filter', 'none');
      return;
    }

    set('--bg-image', `url("${wp.src}")`);
    set('--bg-size', wp.scale ? `${Math.round(wp.scale * 100)}%` : 'cover');
    set('--bg-position', wp.position ?? 'center');
    set('--bg-filter', wp.filter ?? 'none');
  }

  applySettings(): void {
    const root = document.documentElement;
    root.style.setProperty('--veil', String(this.settings.opacity));
    root.style.setProperty('--bg-blur', `${this.settings.blur}px`);
    root.style.setProperty('--accent', this.settings.accent);
    this.applyBackground(this.settings.background);

    for (const tab of this.tabs) {
      tab.view.applyOptions({
        fontSize: this.settings.fontSize,
        fontFamily: this.settings.fontFamily,
        cursorStyle: this.settings.cursorStyle,
        cursorBlink: this.settings.cursorBlink,
      });
    }
  }

  async saveSettings(patch: Partial<Settings>): Promise<void> {
    this.settings = { ...this.settings, ...patch };
    this.applySettings();
    // 广播给面板，让滑块、壁纸选中态等控件跟着最新值走。
    document.dispatchEvent(new CustomEvent('goshell:settings', { detail: this.settings }));
    try {
      await this.rpc.call('settings.update', this.settings);
    } catch {
      /* 保存失败不应打断用户操作 */
    }
  }

  /** 恢复出厂设置：壁纸、字号、快捷键行为全部回到初始值。 */
  async resetSettings(): Promise<void> {
    await this.saveSettings({ ...DEFAULT_SETTINGS });
  }

  // ------------------------------------------------------------ 外壳交互

  /**
   * 最小化 / 最大化 / 关闭。
   *
   * 曾经的写法是 `Window.Get('main')` 拿到句柄后 `void win.Minimise()`，
   * 三个按钮全哑：后端窗口没设 Name 时它叫 window-1，Get('main') 拿到的是
   * 一个绑定错名字的句柄，调用直接 reject，而 void 把拒绝吞掉了。
   *
   * 现在后端已固定命名为 main；这里再加一层自愈——主句柄失败就退回
   * 当前窗口句柄（name 为空，后端按发起请求的窗口解析），并把错误写进
   * 控制台，不再静默。
   */
  private windowAction(action: 'minimize' | 'maximize' | 'close'): void {
    const invoke = (win: any): Promise<unknown> => {
      if (action === 'minimize') return Promise.resolve(win.Minimise());
      if (action === 'maximize') {
        return Promise.resolve(win.IsMaximised()).then((max: boolean) =>
          max ? win.Restore() : win.Maximise(),
        );
      }
      return Promise.resolve(win.Close());
    };

    const primary = (Window as any).Get?.('main') ?? Window;
    invoke(primary).catch((err: unknown) => {
      if (primary === Window) {
        console.error(`[goshell] 窗口操作 ${action} 失败`, err);
        return;
      }
      invoke(Window).catch((e2) => console.error(`[goshell] 窗口操作 ${action} 失败`, e2));
    });
  }

  private bindShell(): void {
    document.getElementById('btn-new')?.addEventListener('click', () => this.newLocal());
    document.getElementById('btn-snippets')?.addEventListener('click', () => openSnippets());
    document.getElementById('btn-multi')?.addEventListener('click', () => toggleMultiExec());

    // 批量模式下 Esc 直接退出。这里的监听只在模式内生效，
    // 不会抢走终端里 Esc 原本的用途（vim 之类）。
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && multiExecActive()) {
        e.preventDefault();
        toggleMultiExec();
      }
    });
    document.getElementById('btn-layout')?.addEventListener('click', (e) => {
      e.stopPropagation();
      this.toggleLayoutMenu();
    });

    document.addEventListener('click', (e) => {
      const target = e.target as Node;
      const layoutMenu = document.getElementById('layout-menu');
      if (
        layoutMenu &&
        !layoutMenu.hidden &&
        !layoutMenu.contains(target) &&
        !document.getElementById('btn-layout')?.contains(target)
      ) {
        this.toggleLayoutMenu(false);
      }

      const ctxMenu = document.getElementById('ctx-menu');
      if (ctxMenu && !ctxMenu.hidden && !ctxMenu.contains(target)) ctxMenu.hidden = true;
    });

    document.getElementById('ctx-menu')?.addEventListener('click', (e) => {
      const item = (e.target as HTMLElement).closest('[data-ctx]') as HTMLElement | null;
      const ctxMenu = document.getElementById('ctx-menu')!;
      ctxMenu.hidden = true;
      if (!item) return;
      const key = this.ctxTarget;
      switch (item.dataset.ctx) {
        case 'reconnect':
          void this.reconnectTab(key);
          break;
        case 'clone':
          // 克隆死掉的 SSH 标签时 connectSsh 会抛错（认证/网络）——
          // 这里必须接住，否则是未捕获 rejection。
          void this.cloneTab(key).catch(() => {});
          break;
        case 'close':
          this.closeTab(key);
          break;
        case 'close-others':
          this.closeOthers(key);
          break;
      }
    });

    window.addEventListener('resize', () => {
      this.toggleLayoutMenu(false);
      const ctxMenu = document.getElementById('ctx-menu');
      if (ctxMenu) ctxMenu.hidden = true;
    });

    document.querySelectorAll<HTMLElement>('[data-win]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const action = btn.dataset.win;
        if (action === 'minimize' || action === 'maximize' || action === 'close') {
          this.windowAction(action);
        }
      });
    });

    // 行为表：快捷键配置里只写 action 名字，具体做什么在这里登记。
    // 加一个快捷键 = config/shortcuts.ts 加一条 + 这里加一行。
    const actions: Record<ShortcutAction, () => void> = {
      'new-terminal': () => void this.newLocal(),
      'goto-tab': () => {}, // 编号来自按键本身，在下面的 keydown 里累积处理
      split: () => this.setLayout('cols2'),
      'close-terminal': () => {
        if (this.activeKey) this.closeTab(this.activeKey);
      },
      'open-file': () => void this.openFile(),
      'open-dir': () => void this.openDir(),
      'open-connect': () => document.dispatchEvent(new CustomEvent('goshell:open-connect')),
      'open-settings': () =>
        document.dispatchEvent(new CustomEvent('goshell:open-settings', { detail: 'personal' })),
      'layout-menu': () => this.toggleLayoutMenu(),
      'open-snippets': () => openSnippets(),
      'multi-exec': () => {
        // 已在批量模式里按 Ctrl+Shift+M 直接退出，和标题栏按钮同一个语义。
        toggleMultiExec();
      },
    };

    // 用捕获阶段拦截：xterm 的输入走隐藏 textarea，只有先在 window 上截住，
    // 才能保证这些组合键不会被当成终端输入送进 shell。
    document.addEventListener(
      'keydown',
      (e) => {
        const target = e.target as HTMLElement | null;
        // 终端获得焦点时，键盘事件的目标是 xterm 的隐藏 textarea。
        // 它必须在拦截范围内，否则 Ctrl+T 这类快捷键会被当成普通输入放过，
        // 表现为"快捷键完全没反应"——之前的合成事件测试正好绕开了这一点。
        const inTerminal = !!target?.classList?.contains('xterm-helper-textarea');
        const isFormField =
          target &&
          (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.isContentEditable);
        if (!inTerminal && isFormField) {
          return; // 真正的表单里交给浏览器
        }

        const mod = e.ctrlKey || e.metaKey;
        if (!mod) return;

        const hit = matchShortcut(e, mod);
        if (!hit) return;

        e.preventDefault();
        e.stopPropagation();

        // Ctrl+数字：编号在按键里，连按可组成任意位数（Ctrl+1 Ctrl+2 = 12）。
        if (hit.action === 'goto-tab') {
          this.pushGotoDigit(e.key);
          return;
        }
        // 按了其他快捷键，说明编号输入被打断，撤掉未完成的缓冲与提示。
        if (this.gotoTimer) {
          window.clearTimeout(this.gotoTimer);
          this.gotoTimer = 0;
          this.gotoDigits = '';
          this.hideGotoHint();
        }
        actions[hit.action]();
      },
      true,
    );
  }
}

export const app = new App();
