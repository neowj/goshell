/**
 * SFTP 文件传输面板。
 *
 * 远端浏览 + 上传/下载 + 任务队列（进度条/速度/ETA/并发数/操作按钮）。
 * 本地路径不经过前端：上传/下载的本地路径由后端原生对话框选择并签发
 * 一次性 token，前端只拿 token 与展示路径。
 * 进度由后端 sftp.progress 事件推送（200ms 节流），打开面板时先拉一次全量。
 */

import { app } from './app';
import type { SshRequest } from './app';

type DirEntry = { name: string; path: string; isDir: boolean; size: number };

type Task = {
  id: string;
  kind: string; // upload | download
  name: string;
  state: string; // queued|running|verifying|paused|done|error|canceled
  error?: string;
  host: string;
  local: string;
  remote: string;
  total: number;
  done: number;
  speed: number;
  filesDone: number;
  filesTotal: number;
  current?: string;
  workers: number;
  chunkSize: number;
  conflict: string;
  verify: boolean;
  degraded: boolean;
  stage: string; // transfer | verify
};

const STATE_LABEL: Record<string, string> = {
  queued: '排队中',
  running: '传输中',
  verifying: '校验中',
  paused: '已暂停',
  done: '已完成',
  error: '失败',
  canceled: '已取消',
};

let selected: DirEntry | null = null;
let remotePath = '';
// remotePath 属于哪台主机（user@host:port）。多台机器并存时，
// 沿用上一台机器的目录会让"浏览"直接报错或列出错误的目录。
let remoteOwner = '';
// 独立登录凭据：直接在面板里登录 SFTP（不经过 SSH 终端会话）。
// 密码是否落盘由"记住密码"勾选决定：勾了进加密密码库，不勾只在内存里。
let directConn: SshRequest | null = null;

export function initSftpPanel(): void {
  const drawer = document.getElementById('drawer-sftp');
  if (!drawer) return;

  // 左栏 ⇅ 入口（唯一入口）。
  document.getElementById('rail-sftp')?.addEventListener('click', () => openSftp());

  // 独立登录表单
  document.getElementById('sftp-login-btn')?.addEventListener('click', () => void directLogin());
  (document.getElementById('sftp-login') as HTMLElement)?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') void directLogin();
  });
  document.getElementById('sftp-disconnect')?.addEventListener('click', () => directLogout());
  // 标题栏"单独登录"：展开独立登录表单（页面主体保持可见）
  document.getElementById('sftp-login-toggle')?.addEventListener('click', () => setLoginVisible(true));
  // 认证方式切换：密码 / 私钥字段显隐
  const authSel = document.getElementById('sftp-auth') as HTMLSelectElement;
  authSel?.addEventListener('change', () => {
    const isKey = authSel.value === 'key';
    (document.getElementById('sftp-pass-row') as HTMLElement).hidden = isKey;
    (document.getElementById('sftp-key-rows') as HTMLElement).hidden = !isKey;
    // 私钥认证下没有"保存密码"这回事，勾选项一起收起来。
    const rememberRow = document.getElementById('sftp-remember-row') as HTMLElement | null;
    if (rememberRow) rememberRow.hidden = isKey;
  });

  // 当前会话变了（切标签、新建连接）：面板开着就跟着换到那台机器的主目录。
  document.addEventListener('goshell:active-tab', () => switchToActiveHost());

  const go = () => void browse(pathInput().value.trim());
  pathInput().addEventListener('keydown', (e) => {
    if (e.key === 'Enter') go();
  });
  document.getElementById('sftp-go')?.addEventListener('click', go);
  document.getElementById('sftp-up')?.addEventListener('click', () => {
    const parent = remotePath.replace(/\/+$/, '').replace(/\/[^/]+$/, '') || '/';
    void browse(parent);
  });
  document.getElementById('sftp-home')?.addEventListener('click', () => {
    const cfg = currentConn();
    if (!cfg) return;
    void app.rpc
      .call('sftp.home', cfg)
      .then((res) => browse(String((res as any).home ?? '/')))
      .catch((err) => app.notify(`获取主目录失败：${(err as Error).message}`));
  });

  document.getElementById('sftp-clear')?.addEventListener('click', () => void clearFinished());
  // 终端通道断开再恢复后，任务列表可能停在了"拉取失败"的那一刻，
  // 这里补一次，别让用户对着空白列表重启软件。
  app.rpc.onReopen(() => {
    const drawer = document.getElementById('drawer-sftp');
    if (drawer && !drawer.hidden) void refreshTasks();
  });

  document.getElementById('sftp-dl')?.addEventListener('click', () => void downloadSelected());
  document.getElementById('sftp-up-file')?.addEventListener('click', () => void uploadPick('file'));
  document.getElementById('sftp-up-dir')?.addEventListener('click', () => void uploadPick('dir'));

  // 任务操作按钮（事件委托：列表会整个重渲染）
  taskList().addEventListener('click', (e) => {
    const btn = (e.target as HTMLElement).closest<HTMLElement>('[data-task-act]');
    if (!btn) return;
    void taskAction(btn.dataset.taskId ?? '', btn.dataset.taskAct ?? '');
  });
}

// ---------------------------------------------------------------- 数据

/** 连接来源优先级：独立登录 > 当前 SSH 会话 > 任一存活 SSH 会话。 */
function activeConn(): SshRequest | null {
  if (directConn) return directConn;
  const tab = app.tabs.find((t) => t.key === app.activeKey && t.kind === 'ssh');
  if (tab?.conn && !tab.dead) return tab.conn;
  const anySsh = app.tabs.find((t) => t.kind === 'ssh' && !t.dead && t.conn);
  return anySsh?.conn ?? null;
}

// 兼容旧调用名。
const currentConn = activeConn;

/** 独立登录：校验表单 → 用 sftp.home 探活 → 记住凭据并浏览主目录。 */
async function directLogin(): Promise<void> {
  const host = (document.getElementById('sftp-host') as HTMLInputElement).value.trim();
  const port = Number((document.getElementById('sftp-port') as HTMLInputElement).value || 22);
  const user = (document.getElementById('sftp-user') as HTMLInputElement).value.trim();
  const authType = (document.getElementById('sftp-auth') as HTMLSelectElement).value;
  const password = (document.getElementById('sftp-pass') as HTMLInputElement).value;
  const keyPath = (document.getElementById('sftp-keypath') as HTMLInputElement).value.trim();
  const keyPassphrase = (document.getElementById('sftp-keypass') as HTMLInputElement).value;
  const errEl = document.getElementById('sftp-login-err') as HTMLElement;

  const fail = (msg: string) => {
    errEl.textContent = msg;
    errEl.hidden = false;
  };
  if (!host || !user) return fail('主机和用户名不能为空');
  // 密码留空是允许的：后端会用加密密码库里存的那一份。真的没有时，
  // 连接失败会给出明确的认证错误，不需要在这里猜。
  if (authType === 'key' && !keyPath) return fail('请填写私钥路径');

  const remember = (document.getElementById('sftp-remember') as HTMLInputElement | null)?.checked !== false;
  errEl.hidden = true;
  const conn: SshRequest = { host, port, user, authType, password, keyPath, keyPassphrase, savePassword: remember };
  try {
    const res = (await app.rpc.call('sftp.home', conn)) as { home: string };
    directConn = conn;
    remotePath = '';
    errEl.hidden = true;
    syncTarget();
    setLoginVisible(false);
    (document.getElementById('sftp-disconnect') as HTMLElement).hidden = false;
    void rememberDirectHost(conn);
    void browse(res.home ?? '/');
  } catch (err) {
    fail(`连接失败：${(err as Error).message}`);
  }
}

/**
 * 记住上次独立登录的主机信息（不含密码）。
 *
 * 密码由后端加密保存，前端只留"连哪台机器"：下次打开面板就能预填，
 * 用户点一下"连接"即可，不用重复敲主机和用户名。
 */
async function rememberDirectHost(c: SshRequest): Promise<void> {
  try {
    // 写进后端数据目录（sftp-last.json），不用 localStorage：
    // 这是「软件保存的目录」里的东西，刷新界面或清 WebView 缓存都不该丢。
    await app.rpc.call('sftp.rememberHost', {
      host: c.host,
      port: c.port,
      user: c.user,
      authType: c.authType,
      keyPath: c.keyPath ?? '',
    });
  } catch {
    // 记不住不影响本次连接，下次重新填一次即可。
  }
}

type DirectHostMemory = { host?: string; port?: number; user?: string; authType?: string; keyPath?: string };

/** 从数据目录取回上次的主机信息，填进登录表单（密码由后端加密库补）。 */
async function prefillDirectHost(): Promise<void> {
  let saved: DirectHostMemory | null = null;
  try {
    saved = (await app.rpc.call('sftp.lastHost')) as DirectHostMemory;
  } catch {
    return;
  }
  if (!saved?.host) return;

  const set = (id: string, v: string) => {
    const el = document.getElementById(id) as HTMLInputElement | null;
    if (el) el.value = v;
  };
  set('sftp-host', String(saved.host));
  set('sftp-port', saved.port && saved.port !== 22 ? String(saved.port) : '');
  set('sftp-user', String(saved.user ?? ''));
  const auth = document.getElementById('sftp-auth') as HTMLSelectElement | null;
  if (auth && saved.authType) {
    auth.value = saved.authType;
    auth.dispatchEvent(new Event('change'));
  }
  if (saved.keyPath) set('sftp-keypath', saved.keyPath);
}

/** 断开独立登录：清掉内存凭据，回到登录表单。 */
function directLogout(): void {
  directConn = null;
  selected = null;
  remotePath = '';
  remoteOwner = '';
  pathInput().value = '';
  syncTarget();
  (document.getElementById('sftp-disconnect') as HTMLElement).hidden = true;
  renderRemote([]);
  showRemoteHint();
}

/** 登录表单显隐。浏览区（路径栏/列表/按钮/选项）是页面主体，永不隐藏。 */
function setLoginVisible(v: boolean): void {
  (document.getElementById('sftp-login') as HTMLElement).hidden = !v;
  if (v) (document.getElementById('sftp-login-err') as HTMLElement).hidden = true;
}

/** 头部目标标签：标明凭据来源。 */
function syncTarget(): void {
  const el = document.getElementById('sftp-target') as HTMLElement;
  const c = activeConn();
  if (!c) {
    el.textContent = '（未连接）';
    return;
  }
  const via = directConn ? '独立登录' : 'SSH 会话';
  el.textContent = `${c.user}@${c.host}${c.port && c.port !== 22 ? ':' + c.port : ''} · ${via}`;
}

/** 继续任务要求凭据来自同一台主机：避免把 A 机器的密码发给 B。 */
function connForTask(task: Task): SshRequest | null {
  // task.host 是展示标签 "user@host[:port]"
  const at = task.host.indexOf('@');
  const labelUser = at >= 0 ? task.host.slice(0, at) : '';
  const labelRest = at >= 0 ? task.host.slice(at + 1) : task.host;
  const colon = labelRest.lastIndexOf(':');
  const labelHost = colon >= 0 ? labelRest.slice(0, colon) : labelRest;
  const labelPort = colon >= 0 ? Number(labelRest.slice(colon + 1)) : 22;
  if (directConn) {
    const dc = directConn;
    if (dc.host === labelHost && dc.user === labelUser && (dc.port || 22) === labelPort) return dc;
  }
  const candidates = app.tabs.filter((t) => t.kind === 'ssh' && !t.dead && t.conn);
  const match = candidates.find((t) => {
    const c = t.conn!;
    return c.host === labelHost && c.user === labelUser && (c.port || 22) === labelPort;
  });
  if (!match?.conn) {
    app.notify(`请先连接 ${task.host} 的 SSH 会话，或在面板里独立登录该主机（若未勾选"记住密码"，继续任务需要重新输入）`);
    return null;
  }
  return match.conn;
}

/**
 * 当前会话切到另一台机器时，把面板切过去。
 *
 * 不做这件事的后果不是"看不到目录"，而是**传错地方**：面板里还留着
 * A 机器的路径，用户切到 B 机器的标签后点上传，文件就进了 A。
 */
function switchToActiveHost(): void {
  const drawer = document.getElementById('drawer-sftp');
  if (!drawer || drawer.hidden) return; // 面板没开，不需要跟着变
  const cfg = activeConn();
  if (!cfg) {
    if (!directConn) {
      remotePath = '';
      remoteOwner = '';
      pathInput().value = '';
    }
    return;
  }
  if (remotePath && remoteOwner === connKey(cfg)) return; // 同一台机器，留在原目录
  remotePath = '';
  void enterHome();
}

/** 最近一次渲染的任务列表，供"清理列表"算条数、供完成刷新去重。 */
let lastTasks: Task[] = [];
/** 下一次渲染是否把任务区滚回顶部（打开面板时置位）。 */
let resetTaskScroll = false;

/**
 * 重新拉一次任务列表。
 *
 * 取数收敛到这一处，并且**失败要说出来**：以前打开面板时 `.catch(() => {})`
 * 把错误吞掉，通道抖过一次、或后端一时没响应，面板就一直是空白，
 * 用户只能重启软件才看得到历史。
 */
async function refreshTasks(): Promise<void> {
  try {
    const res = (await app.rpc.call('sftp.list')) as { tasks?: Task[] };
    const list = res?.tasks ?? [];
    for (const t of list) if (t.state === 'done') finishedTasks.add(t.id);
    renderTasks(list);
  } catch (err) {
    showTaskNote(`读取传输记录失败：${(err as Error).message}`);
  }
}

/** 任务区的一行说明（读取失败等）。 */
function showTaskNote(text: string): void {
  const box = taskList();
  if (!box) return;
  box.replaceChildren();
  const note = document.createElement('div');
  note.className = 'sftp-empty';
  note.textContent = text;
  box.append(note);
}

let clearTimer = 0;

/**
 * 清理已完成 / 已取消 / 失败的记录。
 *
 * 用"二次确认"而不是 confirm()：WebView 里的原生弹窗并不可靠，
 * 而且这颗按钮本身就是破坏性动作，同一个位置变红再点一次最不容易误触。
 */
async function clearFinished(): Promise<void> {
  const btn = document.getElementById('sftp-clear') as HTMLButtonElement | null;
  if (!btn) return;

  const finished = lastTasks.filter(
    (t) => t.state === 'done' || t.state === 'canceled' || t.state === 'error',
  ).length;
  if (!finished) {
    app.notify('没有可清理的记录（已完成 / 已取消 / 失败）');
    return;
  }

  if (!btn.classList.contains('is-confirm')) {
    btn.classList.add('is-confirm');
    btn.textContent = `确认清理 ${finished} 条？`;
    clearTimeout(clearTimer);
    clearTimer = window.setTimeout(() => {
      btn.classList.remove('is-confirm');
      btn.textContent = '清理列表';
    }, 3000);
    return;
  }

  clearTimeout(clearTimer);
  btn.classList.remove('is-confirm');
  btn.textContent = '清理列表';
  try {
    const res = (await app.rpc.call('sftp.clear')) as { removed?: number };
    finishedTasks.clear();
    await refreshTasks();
    app.notify(`已清理 ${res?.removed ?? 0} 条传输记录`);
  } catch (err) {
    app.notify(`清理失败：${(err as Error).message}`);
  }
}

/** 连接的稳定标识，用于判断"上次浏览的目录是不是同一台机器"。 */
function connKey(c: SshRequest): string {
  return `${c.user}@${c.host}:${c.port || 22}`;
}

/** 远端主目录。取不到就退到根目录——比让用户自己猜路径强。 */
async function homeDir(cfg: SshRequest): Promise<string> {
  try {
    const res = (await app.rpc.call('sftp.home', cfg)) as { home?: string };
    return String(res?.home || '/') || '/';
  } catch {
    return '/';
  }
}

/**
 * 直接落到远端主目录。
 *
 * 这是"登录后目录能自己列出来"的入口：以前打开面板时 remotePath 是空的，
 * 于是既不浏览也不提示，用户面对一个空列表和一个空输入框，只能自己
 * 猜一个绝对路径（比如 /opt）填进去。而 sshd 登录后的落脚点本来就该是
 * 主目录——把它当成默认值，用户不用知道它是什么。
 */
async function enterHome(): Promise<void> {
  const cfg = currentConn();
  if (!cfg) {
    showRemoteHint();
    return;
  }
  showListNote('正在读取远端目录…');
  const home = await homeDir(cfg);
  await browse(home, { quiet: true });
}

async function browse(path: string, opts?: { quiet?: boolean }): Promise<void> {
  const cfg = currentConn();
  if (!cfg) {
    app.notify('请先连接一个 SSH 会话');
    return;
  }
  let target = path.trim();
  if (!target) target = await homeDir(cfg);
  try {
    const res = (await app.rpc.call('sftp.browse', { ...cfg, path: target })) as { entries: DirEntry[] };
    remotePath = target;
    remoteOwner = connKey(cfg);
    pathInput().value = target;
    selected = null;
    renderRemote(res.entries ?? []);
  } catch (err) {
    const msg = (err as Error).message;
    // 失败时不能留着上一层的列表：那会让人以为"这个目录是空的"，
    // 从而在一个根本不是目标的目录里上传。
    showListNote(`无法列出 ${target}：${msg}`);
    if (!opts?.quiet) app.notify(`浏览失败：${msg}`);
  }
}

async function uploadPick(kind: 'file' | 'dir'): Promise<void> {
  const cfg = currentConn();
  if (!cfg) {
    app.notify('请先连接一个 SSH 会话');
    return;
  }
  if (!remotePath) {
    app.notify('请先选择远端目标目录');
    return;
  }
  try {
    const res = (await app.rpc.call('sftp.pick', { kind })) as { token?: string; path?: string };
    if (!res.token) return;
    await app.rpc.call('sftp.start', {
      ...cfg,
      kind: 'upload',
      token: res.token,
      remote: remotePath,
      chunkSize: chunkSize(),
      workers: workers(),
      conflict: conflict(),
      verify: verify(),
    });
    app.notify(`已加入传输队列：${res.path}`);
  } catch (err) {
    app.notify(`发起上传失败：${(err as Error).message}`);
  }
}

async function downloadSelected(): Promise<void> {
  const cfg = currentConn();
  if (!cfg) {
    app.notify('请先连接一个 SSH 会话');
    return;
  }
  if (!selected) {
    app.notify('先在远端列表里选中要下载的文件或目录');
    return;
  }
  try {
    const res = (await app.rpc.call('sftp.pick', { kind: 'dir' })) as { token?: string; path?: string };
    if (!res.token) return;
    await app.rpc.call('sftp.start', {
      ...cfg,
      kind: 'download',
      token: res.token,
      remote: selected.path,
      chunkSize: chunkSize(),
      workers: workers(),
      conflict: conflict(),
      verify: verify(),
    });
    app.notify(`已加入下载队列：${selected.name}`);
  } catch (err) {
    app.notify(`发起下载失败：${(err as Error).message}`);
  }
}

async function taskAction(id: string, act: string): Promise<void> {
  try {
    if (act === 'pause') {
      await app.rpc.call('sftp.pause', { id });
      return;
    }
    if (act === 'cancel') {
      await app.rpc.call('sftp.cancel', { id });
      return;
    }
    if (act === 'remove') {
      await app.rpc.call('sftp.remove', { id });
      renderTasks((await app.rpc.call('sftp.list') as any).tasks ?? []);
      return;
    }
    if (act === 'continue' || act === 'retry') {
      const tasks = ((await app.rpc.call('sftp.list')) as any).tasks ?? [];
      const task = tasks.find((t: Task) => t.id === id) as Task | undefined;
      if (!task) return;
      const cfg = connForTask(task);
      if (!cfg) return;
      await app.rpc.call('sftp.continue', { id, ...cfg });
    }
  } catch (err) {
    app.notify(`操作失败：${(err as Error).message}`);
  }
}

// ---------------------------------------------------------------- 选项

function chunkSize(): number {
  return Number((document.getElementById('sftp-chunk') as HTMLSelectElement)?.value ?? 8388608);
}
function workers(): number {
  return Number((document.getElementById('sftp-workers') as HTMLSelectElement)?.value ?? 4);
}
function conflict(): string {
  return (document.getElementById('sftp-conflict') as HTMLSelectElement)?.value ?? 'overwrite';
}
function verify(): boolean {
  return (document.getElementById('sftp-verify') as HTMLInputElement)?.checked ?? true;
}

// ---------------------------------------------------------------- 渲染

const pathInput = () => document.getElementById('sftp-path') as HTMLInputElement;
const remoteList = () => document.getElementById('sftp-remote') as HTMLElement;
const taskList = () => document.getElementById('sftp-tasks') as HTMLElement;
const overallEl = () => document.getElementById('sftp-overall') as HTMLElement;

function renderRemote(entries: DirEntry[]): void {
  const box = remoteList();
  box.replaceChildren();
  if (!entries.length) {
    const empty = document.createElement('div');
    empty.className = 'sftp-empty';
    empty.textContent = '（空目录）';
    box.append(empty);
    return;
  }
  for (const en of entries) {
    const row = document.createElement('div');
    row.className = 'sftp-row' + (en.isDir ? ' is-dir' : '');
    const icon = document.createElement('span');
    icon.className = 'sftp-icon';
    icon.textContent = en.isDir ? '📁' : '📄';
    const name = document.createElement('span');
    name.className = 'sftp-name';
    name.textContent = en.name;
    const size = document.createElement('span');
    size.className = 'sftp-size mono';
    size.textContent = en.isDir ? '目录' : formatBytes(en.size);
    row.append(icon, name, size);
    row.addEventListener('click', () => {
      if (en.isDir) {
        void browse(en.path);
        return;
      }
      selected = selected?.path === en.path ? null : en;
      box.querySelectorAll('.sftp-row').forEach((r) => r.classList.remove('is-selected'));
      if (selected) row.classList.add('is-selected');
    });
    box.append(row);
  }
}

function renderTasks(tasks: Task[]): void {
  const box = taskList();
  lastTasks = tasks;
  // 进度事件 5 次/秒，每次都 replaceChildren：不记住滚动位置的话，
  // 用户永远没法滚到下面去看某一条任务的详情。
  // 但"重新打开面板"要回顶部——抽屉只是隐藏、DOM 还在，上次滚到下面的
  // scrollTop 会一直留着，条目变少时看起来就是一片空白。
  const keepScroll = resetTaskScroll ? 0 : box.scrollTop;
  resetTaskScroll = false;
  box.replaceChildren();

  // 总体进度：所有任务的 done/total 之和
  let sumDone = 0;
  let sumTotal = 0;
  let active = 0;
  for (const t of tasks) {
    if (t.state === 'done') sumDone += t.total;
    else {
      sumDone += t.done;
    }
    sumTotal += t.total;
    if (t.state === 'running' || t.state === 'verifying') active++;
  }
  const pct = sumTotal > 0 ? Math.min(100, (sumDone / sumTotal) * 100) : 0;
  const overall = overallEl();
  const text = overall.querySelector('.ov-text') as HTMLElement;
  if (text) {
    text.textContent = `总体进度 ${pct.toFixed(1)}% · ${formatBytes(sumDone)} / ${formatBytes(sumTotal)} · 运行 ${active} 个任务`;
  }
  const fill = overall.querySelector('.bar > i') as HTMLElement;
  if (fill) fill.style.width = `${pct.toFixed(1)}%`;

  if (!tasks.length) {
    const empty = document.createElement('div');
    empty.className = 'sftp-empty';
    empty.textContent = '还没有传输任务。上传：选本地文件传到当前远端目录；下载：在远端列表选中后点下载。';
    box.append(empty);
    return;
  }

  for (const t of tasks) box.append(taskRow(t));
  box.scrollTop = keepScroll;
}

function taskRow(t: Task): HTMLElement {
  const row = document.createElement('div');
  row.className = `sftp-task is-${t.state}`;

  const head = document.createElement('div');
  head.className = 'st-head';
  const dir = document.createElement('span');
  dir.className = 'st-dir';
  dir.textContent = t.kind === 'upload' ? '↑ 上传' : '↓ 下载';
  const name = document.createElement('span');
  name.className = 'st-name';
  name.textContent = t.name;
  const state = document.createElement('span');
  state.className = 'st-state';
  state.textContent = STATE_LABEL[t.state] ?? t.state;
  head.append(dir, name, state);

  const meta = document.createElement('div');
  meta.className = 'st-meta mono';
  const speedPart = t.state === 'running' && t.speed > 0 ? ` · ${formatBytes(t.speed)}/s` : '';
  const etaPart =
    t.state === 'running' && t.speed > 0 && t.total > t.done
      ? ` · 剩余 ${formatEta((t.total - t.done) / t.speed)}`
      : '';
  const concPart = t.state === 'running' ? ` · 并发 ${t.degraded ? '1（服务器已降级）' : t.workers}` : '';
  const filesPart = t.filesTotal > 1 || t.current ? ` · 文件 ${t.filesDone}/${t.filesTotal}` : '';
  meta.textContent =
    `${formatBytes(t.done)} / ${formatBytes(t.total)}${speedPart}${etaPart}${concPart}${filesPart}` +
    (t.current ? ` · ${t.current}` : '') +
    (t.degraded ? ' · 已降级单通道' : '');

  const bar = document.createElement('div');
  bar.className = 'st-bar bar';
  const fill = document.createElement('i');
  const pct = t.total > 0 ? Math.min(100, (t.done / t.total) * 100) : 0;
  fill.style.width = `${pct.toFixed(1)}%`;
  bar.append(fill);

  const tail = document.createElement('div');
  tail.className = 'st-tail';
  const chunk = document.createElement('span');
  chunk.className = 'mono';
  chunk.textContent = `分块 ${formatBytes(t.chunkSize)} · ${t.conflict === 'overwrite' ? '覆盖' : t.conflict === 'skip' ? '跳过' : '重命名'} · ${t.verify ? 'SHA-256 校验' : '不校验'}`;
  tail.append(chunk);

  const acts = document.createElement('div');
  acts.className = 'st-acts';
  const mk = (act: string, label: string, show: boolean) => {
    if (!show) return;
    const b = document.createElement('button');
    b.className = 'st-btn';
    b.textContent = label;
    b.dataset.taskAct = act;
    b.dataset.taskId = t.id;
    acts.append(b);
  };
  mk('pause', '暂停', t.state === 'running' || t.state === 'verifying');
  mk('continue', '继续', t.state === 'paused' || t.state === 'canceled');
  mk('retry', '重试', t.state === 'error');
  mk('cancel', '取消', ['running', 'verifying', 'queued', 'paused', 'error'].includes(t.state));
  mk('remove', '删除', t.state === 'done' || t.state === 'canceled' || t.state === 'error');
  tail.append(acts);

  const err = t.error ? document.createElement('div') : null;
  if (err) {
    err.className = 'st-err';
    err.textContent = t.error ?? '';
  }

  row.append(head, bar, meta, tail);
  if (err) row.append(err);
  return row;
}

// ---------------------------------------------------------------- 格式化

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v >= 100 ? v.toFixed(0) : v >= 10 ? v.toFixed(1) : v.toFixed(2)}${units[i]}`;
}

function formatEta(sec: number): string {
  if (!Number.isFinite(sec) || sec <= 0) return '--';
  if (sec < 60) return `${Math.ceil(sec)}s`;
  if (sec < 3600) return `${Math.floor(sec / 60)}m${Math.ceil(sec % 60)}s`;
  return `${Math.floor(sec / 3600)}h${Math.floor((sec % 3600) / 60)}m`;
}

// ---------------------------------------------------------------- 抽屉开关与订阅

function openSftp(): void {
  closeAllPublic();
  const drawer = document.getElementById('drawer-sftp');
  const scrim = document.getElementById('scrim');
  if (!drawer || !scrim) return;
  drawer.hidden = false;
  scrim.hidden = false;
  syncTarget();
  const hasConn = !!activeConn();
  // 已有可用连接（SSH 会话或此前的独立登录）：页面主体直接可用，表单保持折叠。
  // 没有任何连接：只展开表单，页面其余部分照常显示。
  setLoginVisible(!hasConn);
  // 没有可用连接时把上次独立登录的主机填回去，省得每次重敲；
  // 密码不在这里填，由后端从加密库补。
  if (!hasConn) void prefillDirectHost();
  (document.getElementById('sftp-disconnect') as HTMLElement).hidden = !directConn;
  // 全量拉一次任务列表；已连接则继续浏览原目录
  // 全量拉一次任务列表（失败会写在列表区，而不是留一片空白），
  // 并把任务区滚回顶部——上次可能停在列表中间。
  resetTaskScroll = true;
  void refreshTasks();
  if (hasConn) {
    // 同一台机器且已有目录：回到原位置（来回开关面板不该丢位置）。
    // 换了一台机器、或者第一次打开：直接落在主目录——不要留一个
    // 需要用户自己填绝对路径的空白。
    const cfg = activeConn();
    if (remotePath && cfg && remoteOwner === connKey(cfg)) {
      void browse(remotePath, { quiet: true });
    } else {
      remotePath = '';
      void enterHome();
    }
  } else {
    showRemoteHint();
  }
}

/** 在列表区显示一行说明（加载中 / 错误 / 未连接）。 */
function showListNote(text: string): void {
  const box = remoteList();
  box.replaceChildren();
  const note = document.createElement('div');
  note.className = 'sftp-empty';
  note.textContent = text;
  box.append(note);
}

/** 未连接时列表区的引导文案。 */
function showRemoteHint(): void {
  const box = remoteList();
  box.replaceChildren();
  const hint = document.createElement('div');
  hint.className = 'sftp-empty';
  hint.textContent = '未连接——点右上角「单独登录」，或先连接一个 SSH 会话';
  box.append(hint);
}

// panels.ts 的 closeAll 会隐藏所有抽屉；通过事件复用，避免两份状态。
function closeAllPublic(): void {
  document.dispatchEvent(new CustomEvent('goshell:close-drawers'));
}

export function onSftpProgress(tasks: Task[]): void {
  const drawer = document.getElementById('drawer-sftp');
  if (drawer && !drawer.hidden) renderTasks(tasks ?? []);
  refreshOnCompletion(tasks ?? []);
}

/**
 * 任务刚完成时刷新当前远端目录。
 *
 * 少了这一步，用户上传完看到的还是上传前的列表：截图里那个「（空目录）」
 * 就是这么来的——文件已经传上去了，列表却一直停在旧内容，看起来像没传。
 * 只对"刚刚进入 done"的任务触发，一次完成只刷一次（progress 事件 5 次/秒，
 * 不设防会把目录列表刷爆）。
 */
const finishedTasks = new Set<string>();
let refreshTimer = 0;

function refreshOnCompletion(tasks: Task[]): void {
  if (!remotePath) return;
  // 面板没打开就没有"看得见的列表"需要刷新，省掉一次远端往返。
  const drawer = document.getElementById('drawer-sftp');
  if (!drawer || drawer.hidden) return;
  let need = false;
  for (const t of tasks) {
    if (t.state === 'done' && !finishedTasks.has(t.id)) {
      finishedTasks.add(t.id);
      need = true;
    }
  }
  if (!need || refreshTimer) return;
  // 等一拍再刷：完成事件往往和最后一次提交紧邻，稍等可以带上最终文件。
  refreshTimer = window.setTimeout(() => {
    refreshTimer = 0;
    void browse(remotePath, { quiet: true });
  }, 400);
}
