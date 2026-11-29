import type { Host } from './host';

/**
 * 标题栏右侧的 k8s / 云 CLI 上下文指示。
 *
 * 数据来自后端（读 ~/.kube/config 与 AWS_PROFILE），不是本地猜的。
 * 生产环境用红色：这类信息的意义就在于"扫一眼知道自己在哪"，
 * 灰色小字很容易被忽略，而打错集群的代价通常不可逆。
 *
 * 切换 kube 上下文会改写 kubeconfig 文件；切换 AWS profile 只改本进程环境变量，
 * 因此**只影响之后新开的终端**——这一点必须在面板里写清楚，不能让人以为老窗口也变了。
 */

type Snapshot = {
  kubePath: string;
  kubeContext: string;
  kubeCluster: string;
  kubeNamespace: string;
  kubeContexts: string[] | null;
  kubeError?: string;
  kubeProd: boolean;
  awsProfile: string;
  awsRegion: string;
  awsProfiles: string[] | null;
  awsProd: boolean;
  prodReasons?: string[] | null;
};

let host: Host | null = null;

let chips: HTMLDivElement | null = null;
let snap: Snapshot | null = null;
let timer: number | null = null;
let pop: HTMLDivElement | null = null;
let popFor: 'kube' | 'aws' | null = null;

const REFRESH_MS = 4000;

export function initCliCtx(app: Host): void {
  host = app;
  const box = document.querySelector<HTMLElement>('.tb-left');
  if (!box || chips) return;

  chips = document.createElement('div');
  chips.className = 'ctx-chips';
  box.append(chips);

  chips.addEventListener('click', (e) => {
    const btn = (e.target as HTMLElement).closest<HTMLElement>('[data-ctx]');
    if (!btn) return;
    e.stopPropagation();
    togglePopover(btn.dataset.ctx === 'aws' ? 'aws' : 'kube');
  });

  document.addEventListener('click', (e) => {
    if (!pop || pop.hidden) return;
    if (pop.contains(e.target as Node)) return;
    if (chips?.contains(e.target as Node)) return;
    closePopover();
  });

  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closePopover();
  });

  // 窗口重新获得焦点时立刻刷一次：用户很可能是切到别的终端改过 context 才回来。
  window.addEventListener('focus', () => void refresh());
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) void refresh();
  });

  void refresh();
  timer = window.setInterval(() => void refresh(), REFRESH_MS);
  // 页面卸载时清掉，避免热更新/刷新后留下多个轮询。
  window.addEventListener('beforeunload', () => {
    if (timer) window.clearInterval(timer);
  });
}

export async function refresh(): Promise<void> {
  try {
    snap = (await host!.rpc.call('ctx.get')) as Snapshot;
    renderChips();
  } catch {
    // 读不到就把指示藏起来：显示一个假的状态比不显示更危险。
    if (chips) chips.hidden = true;
  }
}

function renderChips(): void {
  if (!chips || !snap) return;
  chips.hidden = false;
  chips.replaceChildren(
    chip('kube', 'k8s', snap.kubeContext || '未配置', snap.kubeProd, snap.kubeContext ? snap.kubeNamespace : ''),
    chip('aws', 'aws', snap.awsProfile || '—', snap.awsProd, snap.awsRegion),
  );
}

function chip(
  kind: 'kube' | 'aws',
  label: string,
  value: string,
  prod: boolean,
  extra: string,
): HTMLElement {
  const btn = document.createElement('button');
  btn.className = 'ctx-chip';
  btn.dataset.ctx = kind;
  btn.classList.toggle('is-prod', prod);
  btn.title = prod ? `${label} · 生产环境` : `${label} · 非生产`;

  const tag = document.createElement('span');
  tag.className = 'ctx-chip-tag';
  tag.textContent = label;

  const val = document.createElement('span');
  val.className = 'ctx-chip-val';
  val.textContent = value;

  btn.append(tag, val);
  if (extra) {
    const more = document.createElement('span');
    more.className = 'ctx-chip-extra';
    more.textContent = extra;
    btn.append(more);
  }
  if (prod) {
    const dot = document.createElement('span');
    dot.className = 'ctx-chip-dot';
    dot.textContent = 'PROD';
    btn.append(dot);
  }
  return btn;
}

function togglePopover(kind: 'kube' | 'aws'): void {
  if (popFor === kind && pop && !pop.hidden) {
    closePopover();
    return;
  }
  openPopover(kind);
}

function openPopover(kind: 'kube' | 'aws'): void {
  if (!snap || !chips) return;
  closePopover();

  popFor = kind;
  pop = document.createElement('div');
  pop.className = 'ctx-pop';

  const head = document.createElement('div');
  head.className = 'ctx-pop-head';
  head.textContent = kind === 'kube' ? '切换 k8s 上下文' : '切换 AWS profile';
  pop.append(head);

  if (kind === 'kube' && snap.kubeError) {
    const err = document.createElement('p');
    err.className = 'ctx-pop-note is-warn';
    err.textContent = snap.kubeError;
    pop.append(err);
  }

  const list = document.createElement('div');
  list.className = 'ctx-pop-list';

  const names =
    (kind === 'kube' ? snap.kubeContexts : snap.awsProfiles) ?? [];
  const current = kind === 'kube' ? snap.kubeContext : snap.awsProfile;

  if (!names.length) {
    const empty = document.createElement('p');
    empty.className = 'ctx-pop-note';
    empty.textContent =
      kind === 'kube'
        ? '这份 kubeconfig 里没有上下文。'
        : '没有找到 ~/.aws/config 里的 profile（可以直接改 AWS_PROFILE 后重开应用）。';
    pop.append(empty);
  } else {
    for (const name of names) {
      const row = document.createElement('button');
      row.className = 'ctx-pop-item';
      row.classList.toggle('is-active', name === current);
      const prod = /prod|prd|production|生产/i.test(name);
      row.classList.toggle('is-prod', prod);

      const text = document.createElement('span');
      text.textContent = name;
      row.append(text);

      if (prod) {
        const badge = document.createElement('span');
        badge.className = 'ctx-pop-badge';
        badge.textContent = 'PROD';
        row.append(badge);
      }
      if (name === current) {
        const check = document.createElement('span');
        check.className = 'ctx-pop-check';
        check.textContent = '✓';
        row.append(check);
      }

      row.addEventListener('click', async (e) => {
        e.stopPropagation();
        await applySwitch(kind, name);
      });
      list.append(row);
    }
    pop.append(list);
  }

  if (kind === 'aws') {
    const note = document.createElement('p');
    note.className = 'ctx-pop-note';
    note.textContent = 'AWS_PROFILE 只对新开的终端生效，已打开的 shell 仍是旧 profile。';
    pop.append(note);
  }
  if (kind === 'kube' && snap.kubePath) {
    const note = document.createElement('p');
    note.className = 'ctx-pop-note mono';
    note.textContent = snap.kubePath;
    pop.append(note);
  }

  document.body.append(pop);
  positionPopover(kind);
}

function positionPopover(kind: 'kube' | 'aws'): void {
  if (!pop || !chips) return;
  const btn = chips.querySelector<HTMLElement>(`[data-ctx="${kind}"]`);
  if (!btn) return;
  const r = btn.getBoundingClientRect();
  const w = pop.offsetWidth || 300;
  const left = Math.max(10, Math.min(r.left, window.innerWidth - w - 10));
  pop.style.left = `${Math.round(left)}px`;
  pop.style.top = `${Math.round(r.bottom + 6)}px`;
}

async function applySwitch(kind: 'kube' | 'aws', name: string): Promise<void> {
  try {
    snap = (await host!.rpc.call('ctx.switch', { kind, name })) as Snapshot;
    closePopover();
    renderChips();
    host!.notify(
      kind === 'aws'
        ? `已切换 AWS profile 为 ${name}（仅新开终端生效）`
        : `已切换 k8s 上下文为 ${name}`,
    );
  } catch (err) {
    host!.notify(`切换失败：${(err as Error).message}`);
  }
}

function closePopover(): void {
  pop?.remove();
  pop = null;
  popFor = null;
}
