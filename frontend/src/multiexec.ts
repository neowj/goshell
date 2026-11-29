import type { Host, HostTab } from './host';

/**
 * 批量执行（MultiExec）。
 *
 * 复用现有会话：不新建连接、不重新认证——选中几个**已在线**的终端，
 * 直接把同一条命令写进各自的输入队列。SSH 连接池、心跳、重连都还是原来那套。
 *
 * 结果收集靠一个哨兵：命令后面追加 `; echo __GX<随机>__$?`，
 * 读到哨兵就知道这台跑完了，顺带拿到退出码。
 *
 * 哨兵必然出现两次：第一次在输入回显里（PTY 会把用户敲的整行原样弹回来，
 * 那一行末尾是字面 `$?` 两个字符），第二次才是 echo 真正打出来的结束行。
 * 所以匹配必须取**最后一次**出现，并要求哨兵后面紧跟数字——
 * 回显里的哨兵后面是 `$?`，天然过不了这道校验，只能继续等真哨兵。
 * 之前用首次匹配 + "找不到数字也照常收尾"，结果块装的是命令回显、
 * 真实输出被丢弃，退出码永远显示假的 exit 0。
 */

type Target = {
  key: string;
  label: string;
  sid: string;
  buf: string;
  decoder: TextDecoder;
  marker: string;
  done: boolean;
  /** 结束原因：超时 / 会话退出 / 正常结束（空）。 */
  note: string;
  code: number | null;
};

const RUN_TIMEOUT_MS = 20000;

let host: Host | null = null;
let active = false;
let selected = new Set<string>();
let targets = new Map<string, Target>();
let bar: HTMLDivElement | null = null;
let inputEl: HTMLInputElement | null = null;
let countEl: HTMLElement | null = null;
let runBtn: HTMLButtonElement | null = null;
let results: HTMLDivElement | null = null;
let deadline: number | null = null;
let startedAt = 0;

export function initMultiExec(app: Host): void {
  host = app;
  if (bar) return;

  bar = document.createElement('div');
  bar.className = 'mx-bar';
  bar.hidden = true;
  bar.innerHTML = `
    <span class="mx-count">已选 0 台</span>
    <input class="mx-input" type="text" spellcheck="false" autocomplete="off"
           placeholder="输入一条命令，并发发送到选中终端（Enter 执行）" />
    <button class="mx-run" disabled>执行</button>
    <button class="mx-exit" title="退出批量模式 (Esc)">退出</button>
  `;
  document.getElementById('stage')?.append(bar);

  inputEl = bar.querySelector<HTMLInputElement>('.mx-input')!;
  countEl = bar.querySelector<HTMLElement>('.mx-count')!;
  runBtn = bar.querySelector<HTMLButtonElement>('.mx-run')!;

  bar.querySelector<HTMLButtonElement>('.mx-exit')!.addEventListener('click', () => setActive(false));
  runBtn.addEventListener('click', () => void run());
  inputEl.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      void run();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      setActive(false);
    }
  });

  // 选中会话：批量模式下点格子或标签是"选/取消"，不是聚焦、不是切换。
  const pick = (e: MouseEvent) => {
    if (!active) return;
    const el = (e.target as HTMLElement).closest<HTMLElement>('[data-key]');
    const key = el?.dataset.key;
    if (!key) return;
    if (!host?.tabs.some((t) => t.key === key && t.sessionId && !t.dead)) {
      host?.notify('这台会话不在线，无法批量执行');
      return;
    }
    e.preventDefault();
    e.stopPropagation();
    toggle(key);
  };
  document.getElementById('stage')?.addEventListener('click', pick, true);
  document.getElementById('tabstrip')?.addEventListener('click', pick, true);
}

/** 标题栏按钮：进入 / 退出批量模式。 */
export function toggleMultiExec(): void {
  setActive(!active);
}

export function multiExecActive(): boolean {
  return active;
}

function setActive(on: boolean): void {
  if (!host || !bar) return;
  active = on;
  document.body.classList.toggle('mx-mode', on);
  bar.hidden = !on;

  if (on) {
    // 默认选中当前可见且在线的一切：这是最常见的意图（"这几台都执行一下"），
    // 点一下就能取消——比"全不选、逐个点"少一半操作。
    selected = new Set(
      host.panes.filter((k) => {
        const t = host!.tabs.find((x) => x.key === k);
        return !!t && !!t.sessionId && !t.dead;
      }),
    );
    syncPanes();
    syncTabs();
    updateBar();
    // 刻意不在终端里打印提示：那会污染输出，也会被用户当成命令结果。
    // 模式状态由底部条和格子角标表达。
    window.setTimeout(() => inputEl?.focus(), 30);
  } else {
    selected.clear();
    targets.clear();
    closeResults();
    syncPanes();
    syncTabs();
    updateBar();
    host.focusActiveTerminal();
  }
}

function toggle(key: string): void {
  if (!host) return;
  if (selected.has(key)) selected.delete(key);
  else selected.add(key);
  syncPanes();
  syncTabs();
  updateBar();
}

function updateBar(): void {
  if (!countEl || !runBtn) return;
  const n = selected.size;
  countEl.textContent = `已选 ${n} 台`;
  runBtn.disabled = n === 0;
  runBtn.textContent = n > 1 ? `执行到 ${n} 台` : '执行';
}

/** 给格子画选中态。由 renderPanes 每轮调用，布局变化后编号也能跟对。 */
export function decoratePane(pane: HTMLElement, tab: HostTab | undefined): void {
  let badge = pane.querySelector<HTMLElement>('.mx-badge');
  const on = !!active && !!tab && selected.has(tab.key);

  if (!active) {
    badge?.remove();
    pane.classList.remove('is-mx-sel');
    return;
  }
  if (!badge) {
    badge = document.createElement('span');
    badge.className = 'mx-badge';
    pane.append(badge);
  }
  pane.classList.toggle('is-mx-sel', on);
  badge.textContent = on ? '✓ 已选' : '＋ 选择';
  badge.classList.toggle('is-on', on);
}

function syncPanes(): void {
  if (!host) return;
  document.querySelectorAll<HTMLElement>('.pane').forEach((pane) => {
    const key = pane.dataset.key || '';
    decoratePane(pane, host!.tabs.find((t) => t.key === key));
  });
}

function syncTabs(): void {
  document.querySelectorAll<HTMLElement>('.tab').forEach((el) => {
    el.classList.toggle('is-mx-sel', active && selected.has(el.dataset.key || ''));
  });
}

async function run(): Promise<void> {
  if (!host || !inputEl) return;
  const cmd = inputEl.value.trim();
  if (!cmd) {
    inputEl.focus();
    return;
  }

  const picks = [...selected]
    .map((k) => host!.tabs.find((t) => t.key === k))
    .filter((t): t is HostTab => !!t && !!t.sessionId && !t.dead);

  if (!picks.length) {
    host.notify('选中的会话都不在线');
    return;
  }

  targets.clear();
  const stamp = Date.now().toString(36);
  picks.forEach((tab, i) => {
    const marker = `__GX${stamp}${i}__`;
    targets.set(tab.key, {
      key: tab.key,
      label: labelOf(tab),
      sid: tab.sessionId,
      buf: '',
      decoder: new TextDecoder('utf-8'),
      marker,
      done: false,
      note: '',
      code: null,
    });
    // \x15 = Ctrl-U：先清掉可能已输入一半的内容，避免拼出怪命令。
    host!.rpc.sendInput(tab.sessionId, new TextEncoder().encode(`\x15${cmd} ; echo ${marker}$?\r`));
  });

  inputEl.value = '';
  startedAt = performance.now();
  openResults(cmd, [...targets.values()]);
  // 上一轮的截止定时器必须清掉：连续跑两轮时，旧定时器会把第二轮
  // 才跑了一半的目标整体标成"超时"——假结果比没有结果更糟。
  if (deadline) window.clearTimeout(deadline);
  deadline = window.setTimeout(() => finishRemaining('超时 20 秒，未收到结束标记'), RUN_TIMEOUT_MS);
}

/** 终端输出分片。app 在写进 xterm 之后调用它。 */
export function capture(key: string, chunk: Uint8Array): void {
  const t = targets.get(key);
  if (!t || t.done) return;

  t.buf += t.decoder.decode(chunk, { stream: true });
  // 输出可能有几十 MB，哨兵一定在末尾附近；只保留尾部窗口做匹配。
  if (t.buf.length > 1 << 20) t.buf = t.buf.slice(-(1 << 20));

  // 哨兵至少出现两次：回显里一次（后面跟字面 $?），echo 真正打出来一次。
  // 取最后一次出现，且后面必须紧跟数字才算结束——否则继续等。
  const at = t.buf.lastIndexOf(t.marker);
  if (at < 0) return;
  const rest = stripAnsi(t.buf.slice(at + t.marker.length)).replace(/\r/g, '');
  const m = rest.match(/^\s*(-?\d+)/);
  if (!m) return;

  t.code = Number(m[1]);
  // 展示用的输出 = 真哨兵之前、回显行之后的内容。哨兵在回显行的**末尾**，
  // 所以必须把含哨兵的整行连头带尾剔掉（行头还有用户敲的命令本体）；
  // 回显行之前只剩提示符和 ^U 残影，也一并丢掉，结果块只装命令输出。
  let out = t.buf.slice(0, at);
  const first = out.indexOf(t.marker);
  if (first >= 0) {
    const lineEnd = out.indexOf('\n', first);
    out = lineEnd >= 0 ? out.slice(lineEnd + 1) : '';
  }
  t.buf = out;
  finish(t);
}

/** 会话结束时收尾：这台不会再有输出了。 */
export function sessionExit(key: string): void {
  const t = targets.get(key);
  if (!t || t.done) return;
  t.note = '会话已结束';
  finish(t);
}

function finish(t: Target): void {
  t.done = true;
  updateBlock(t);
  maybeFinishAll();
}

function finishRemaining(note: string): void {
  for (const t of targets.values()) {
    if (t.done) continue;
    t.note = note;
    t.done = true;
    updateBlock(t);
  }
  maybeFinishAll();
}

function maybeFinishAll(): void {
  const all = [...targets.values()];
  if (!all.length || all.some((t) => !t.done)) return;
  if (deadline) window.clearTimeout(deadline);
  deadline = null;
}

// ---------------------------------------------------------------- 结果面板

function openResults(cmd: string, list: Target[]): void {
  closeResults();
  const stage = document.getElementById('stage');
  if (!stage) return;

  results = document.createElement('div');
  results.className = 'mx-results';

  const head = document.createElement('div');
  head.className = 'mx-res-head';

  const title = document.createElement('div');
  title.className = 'mx-res-title';
  title.textContent = `批量执行 · ${list.length} 台`;

  const code = document.createElement('code');
  code.className = 'mx-res-cmd';
  code.textContent = cmd;

  const close = document.createElement('button');
  close.className = 'mx-res-close';
  close.textContent = '×';
  close.title = '关闭结果（终端仍保留完整输出）';
  close.addEventListener('click', closeResults);

  head.append(title, code, close);

  const grid = document.createElement('div');
  grid.className = 'mx-grid';
  for (const t of list) grid.append(block(t));

  results.append(head, grid);
  stage.append(results);
}

function block(t: Target): HTMLElement {
  const box = document.createElement('div');
  box.className = 'mx-block';
  box.dataset.key = t.key;
  const hue = hueOf(t.label);
  box.style.setProperty('--mx-hue', String(hue));

  const head = document.createElement('div');
  head.className = 'mx-block-head';

  const name = document.createElement('span');
  name.className = 'mx-block-name';
  name.textContent = t.label;
  name.title = t.label;

  const status = document.createElement('span');
  status.className = 'mx-block-status';
  status.textContent = '运行中…';

  head.append(name, status);

  const pre = document.createElement('pre');
  pre.className = 'mx-block-out';
  pre.textContent = '(等待输出…)';

  box.append(head, pre);
  return box;
}

function updateBlock(t: Target): void {
  const box = results?.querySelector<HTMLElement>(`.mx-block[data-key="${cssEscape(t.key)}"]`);
  if (!box) return;

  const status = box.querySelector<HTMLElement>('.mx-block-status');
  const pre = box.querySelector<HTMLElement>('.mx-block-out');
  if (!status || !pre) return;

  const ms = Math.round(performance.now() - startedAt);
  if (t.note) {
    status.textContent = t.note;
    status.className = 'mx-block-status is-warn';
  } else if (t.code === null) {
    // 没拿到真实退出码就不能显示 exit 0：假成功比失败更危险。
    status.textContent = `exit ? · ${ms}ms`;
    status.className = 'mx-block-status is-warn';
  } else if (t.code !== 0) {
    status.textContent = `exit ${t.code} · ${ms}ms`;
    status.className = 'mx-block-status is-fail';
  } else {
    status.textContent = `exit 0 · ${ms}ms`;
    status.className = 'mx-block-status is-ok';
  }

  const out = cleanOutput(t.buf);
  pre.textContent = out || '(无输出)';
}

function closeResults(): void {
  results?.remove();
  results = null;
}

// ---------------------------------------------------------------- 工具

function labelOf(tab: HostTab): string {
  if (tab.kind === 'ssh' && tab.host) return tab.host;
  return tab.title || '本地终端';
}

/** 主机名 → 色相。同一台永远同一个颜色，扫一眼就能对上号。 */
function hueOf(label: string): number {
  let h = 0;
  for (let i = 0; i < label.length; i++) h = (h * 31 + label.charCodeAt(i)) % 360;
  return h;
}

function stripAnsi(s: string): string {
  return s
    .replace(/\x1b\][^\x07\x1b]*(\x07|\x1b\\)/g, '')
    .replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, '')
    .replace(/\x1b[()][A-Za-z0-9]/g, '')
    .replace(/[\x00-\x08\x0b\x0c\x0e-\x1f]/g, '');
}

/**
 * 整理一段终端输出：去掉命令回显那一行、去掉首尾空行。
 * 保留中间的空行——那是命令自己的输出结构，压掉反而看不懂。
 */
function cleanOutput(raw: string): string {
  const lines = stripAnsi(raw).replace(/\r/g, '').split('\n');
  while (lines.length && lines[0].trim() === '') lines.shift();

  // 第一行通常是提示符 + 命令回显。只切掉命令本身，保留提示符之前的内容？
  // 不，提示符对阅读没价值，整行丢掉更干净。
  if (lines.length && /[$#%>❯]\s*\S/.test(lines[0])) lines.shift();

  while (lines.length && lines[lines.length - 1].trim() === '') lines.pop();
  return lines.join('\n');
}

function cssEscape(s: string): string {
  return s.replace(/["\\]/g, '\\$&');
}
