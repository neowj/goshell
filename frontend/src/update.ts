import { app, type Settings } from './app';

/**
 * 软件更新面板。
 *
 * 这里只做"检查 + 提示 + 打开发布页"，不下载、不替换二进制：
 * 当前 ad-hoc 签名下静默替换 .app 会被 Gatekeeper 拦掉，做出来的
 * "自动更新"会变成"自动装一个打不开的应用"。签名公证落地后再接安装器。
 *
 * 自动检查的时机放在首屏之后（8 秒），并受设置里的 autoUpdate 开关控制；
 * 网络失败静默处理，只在面板里如实显示状态，绝不弹窗打扰终端操作。
 */

type UpdateRelease = {
  tag: string;
  version: string;
  name: string;
  url: string;
  notes: string;
  published: string;
  checkedAt: number;
  outdated: boolean;
  available: boolean;
  error?: string;
};

const $ = <T extends HTMLElement = HTMLElement>(sel: string): T =>
  document.querySelector(sel) as T;

/** 自动检查间隔：6 小时。应用通常是长开的终端工作台，定时刷新足够。 */
const AUTO_CHECK_MS = 6 * 60 * 60 * 1000;
/** 首次自动检查延迟：避开启动 500ms 的性能预算与首屏终端。 */
const FIRST_CHECK_DELAY_MS = 8000;

let autoTimer = 0;

function setText(id: string, value: string): void {
  const el = document.getElementById(id);
  if (el) el.textContent = value;
}

function formatChecked(ts: number): string {
  if (!ts) return '尚未检查';
  const d = new Date(ts * 1000);
  if (Number.isNaN(d.getTime())) return '尚未检查';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** 把更新说明渲染到details里。文本来自 GitHub，一律走 textContent。 */
function renderNotes(notes: string): void {
  const el = document.getElementById('u-notes');
  if (!el) return;
  el.textContent = notes || '该版本未提供更新说明。';
}

function render(r: UpdateRelease): void {
  const badge = $('#u-badge');
  const download = $<HTMLButtonElement>('#btn-update-open');

  if (r.outdated) {
    badge.textContent = `发现新版本 ${r.tag || r.version}`;
    badge.className = 'u-badge is-new';
    download.hidden = false;
  } else if (r.error) {
    badge.textContent = r.error;
    badge.className = 'u-badge is-warn';
    download.hidden = true;
  } else if (r.checkedAt) {
    badge.textContent = r.available ? '已是最新版本' : '暂无发布版本';
    badge.className = 'u-badge';
    download.hidden = true;
  } else {
    badge.textContent = '尚未检查';
    badge.className = 'u-badge';
    download.hidden = true;
  }

  setText('u-version', r.version || '—');
  setText('u-current', String(app.info.version ?? '—'));
  setText('u-checked', formatChecked(r.checkedAt));
  renderNotes(r.notes);
}

async function checkNow(manual: boolean): Promise<void> {
  const btn = $<HTMLButtonElement>('#btn-update-check');
  if (btn.disabled) return;
  btn.disabled = true;
  btn.textContent = '检查中…';
  try {
    const r = await app.rpc.call<UpdateRelease>('update.check', undefined, 12000);
    render(r);
  } catch (err) {
    if (manual) {
      const badge = $('#u-badge');
      badge.textContent = `检查失败：${(err as Error).message}`;
      badge.className = 'u-badge is-warn';
    }
    // 自动检查失败保持静默：上次结果还留在面板里，不清空也不报错。
  } finally {
    btn.disabled = false;
    btn.textContent = '检查更新';
  }
}

async function loadStatus(): Promise<void> {
  try {
    render(await app.rpc.call<UpdateRelease>('update.status'));
  } catch {
    /* 后端尚未就绪，交给后面的自动/手动检查 */
  }
}

function openRelease(): void {
  void app.rpc
    .call('update.open')
    .catch((err: Error) => setText('u-checked', `打开失败：${err.message}`));
}

/** 按当前开关状态安排/取消定时检查。 */
function scheduleAutoCheck(enabled: boolean): void {
  if (autoTimer) {
    window.clearInterval(autoTimer);
    autoTimer = 0;
  }
  if (enabled) {
    autoTimer = window.setInterval(() => void checkNow(false), AUTO_CHECK_MS);
  }
}

export function initUpdate(): void {
  $<HTMLButtonElement>('#btn-update-check').addEventListener('click', () => void checkNow(true));
  $<HTMLButtonElement>('#btn-update-open').addEventListener('click', openRelease);

  // boot 之后才调用本函数，settings 已是磁盘上的真实值；
  // 主动同步一次，避免后端关着自动检查、界面却显示勾选的假状态。
  $<HTMLInputElement>('#f-autoupdate').checked = app.settings.autoUpdate !== false;

  $<HTMLInputElement>('#f-autoupdate').addEventListener('change', (e) => {
    const enabled = (e.target as HTMLInputElement).checked;
    void app.saveSettings({ autoUpdate: enabled });
    scheduleAutoCheck(enabled);
  });

  document.addEventListener('goshell:settings', (e) => {
    const s = (e as CustomEvent).detail as Settings;
    const toggle = document.querySelector<HTMLInputElement>('#f-autoupdate');
    if (toggle && document.activeElement !== toggle) toggle.checked = s.autoUpdate;
  });

  const enabled = app.settings.autoUpdate !== false;
  scheduleAutoCheck(enabled);
  void loadStatus();

  if (enabled) {
    window.setTimeout(() => void checkNow(false), FIRST_CHECK_DELAY_MS);
  }
}
