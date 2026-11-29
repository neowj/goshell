import type { Host } from './host';

/**
 * 命令片段库（Snippets）。
 *
 * 数据存在后端，落盘加密（AES-256-GCM + 系统钥匙串里的主密钥），
 * 前端只负责搜索与插入——不缓存到 localStorage，避免一份明文副本留在浏览器存储里。
 *
 * 交互按"键盘优先"设计：Ctrl+Space 唤起，输入即过滤，↑↓ 选择，Enter 插入。
 * 插入只发送命令文本、**不带回车**：让人先看一眼再自己按回车，
 * 这是片段库和"自动执行"的区别。
 */

type Snippet = {
  id: string;
  title: string;
  command: string;
  tags?: string[];
  createdAt: number;
  updatedAt: number;
};

let root: HTMLDivElement | null = null;
let input: HTMLInputElement | null = null;
let listEl: HTMLDivElement | null = null;
let addBox: HTMLDivElement | null = null;
let titleInput: HTMLInputElement | null = null;
let cmdInput: HTMLTextAreaElement | null = null;
let footHint: HTMLElement | null = null;

let host: Host | null = null;

let entries: Snippet[] = [];
let shown: Snippet[] = [];
let cursor = 0;

export function initSnippets(app: Host): void {
  if (root) return;
  host = app;

  root = document.createElement('div');
  root.className = 'snip-scrim';
  root.hidden = true;
  root.innerHTML = `
    <div class="snip-panel" role="dialog" aria-label="命令片段库">
      <div class="snip-head">
        <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true">
          <path d="M6.2 4.2L3 7.4l3.2 3.2M9.8 4.2L13 7.4l-3.2 3.2" />
        </svg>
        <input class="snip-search" type="text" spellcheck="false" autocomplete="off"
               placeholder="搜索命令片段（名称 / 内容 / 标签）" />
        <kbd>Esc</kbd>
      </div>
      <div class="snip-list" role="listbox"></div>
      <div class="snip-add" hidden>
        <input class="snip-title" type="text" spellcheck="false" placeholder="名称，如：查看 Pod 重启次数" />
        <textarea class="snip-cmd" spellcheck="false" rows="4"
                  placeholder="命令内容，会原样插入当前终端光标处"></textarea>
        <div class="snip-add-row">
          <button class="snip-primary" data-act="save">保存</button>
          <button class="snip-ghost" data-act="cancel">取消</button>
        </div>
      </div>
      <div class="snip-foot">
        <button class="snip-ghost" data-act="add">＋ 新建片段</button>
        <span class="snip-hint">仅存本机 · AES-256-GCM 加密</span>
      </div>
    </div>
  `;
  document.body.append(root);

  input = root.querySelector<HTMLInputElement>('.snip-search')!;
  listEl = root.querySelector<HTMLDivElement>('.snip-list')!;
  addBox = root.querySelector<HTMLDivElement>('.snip-add')!;
  titleInput = root.querySelector<HTMLInputElement>('.snip-title')!;
  cmdInput = root.querySelector<HTMLTextAreaElement>('.snip-cmd')!;
  footHint = root.querySelector<HTMLElement>('.snip-hint')!;

  input.addEventListener('input', () => {
    renderList();
  });

  input.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      move(1);
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      move(-1);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      insertCurrent();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      closeSnippets();
    }
  });

  root.addEventListener('click', (e) => {
    if (e.target === root) closeSnippets();
  });

  // 面板是模态的：焦点哪怕跑到终端上，Esc 也应该收起它。
  document.addEventListener(
    'keydown',
    (e) => {
      if (e.key !== 'Escape' || !root || root.hidden) return;
      e.preventDefault();
      e.stopPropagation();
      closeSnippets();
    },
    true,
  );

  root.querySelector('[data-act="add"]')?.addEventListener('click', () => setAdding(true));
  root.querySelector('[data-act="cancel"]')?.addEventListener('click', () => setAdding(false));
  root.querySelector('[data-act="save"]')?.addEventListener('click', () => void saveNew());

  // 在"新建"里按 Esc 退回搜索，Ctrl+Enter 直接保存。
  addBox.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      e.preventDefault();
      setAdding(false);
    } else if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      void saveNew();
    }
  });
}

export function openSnippets(): void {
  if (!root || !host) return;
  if (!root || !input) return;

  root.hidden = false;
  setAdding(false);
  input.value = '';
  cursor = 0;
  // 每次打开重新拉一次：另一个窗口可能刚改过。
  void reload();
  window.setTimeout(() => input?.focus(), 10);
}

export function closeSnippets(): void {
  if (!root) return;
  root.hidden = true;
  host?.focusActiveTerminal();
}

export function snippetsVisible(): boolean {
  return !!root && !root.hidden;
}

async function reload(): Promise<void> {
  try {
    entries = (await host!.rpc.call('snippet.list')) as Snippet[];
  } catch (err) {
    entries = [];
    console.warn('[goshell] 读取片段失败', err);
  }
  renderList();
}

function renderList(): void {
  if (!listEl || !input) return;
  const q = input.value.trim();
  shown = q ? rank(entries, q) : entries.slice();
  if (cursor >= shown.length) cursor = Math.max(0, shown.length - 1);
  listEl.replaceChildren();

  if (!shown.length) {
    const empty = document.createElement('div');
    empty.className = 'snip-empty';
    empty.textContent = q
      ? `没有匹配「${q}」的片段`
      : '片段库是空的。点下面的「＋ 新建片段」，或在终端里用 Ctrl+Space 随时唤起。';
    listEl.append(empty);
    return;
  }

  shown.forEach((it, i) => {
    const row = document.createElement('div');
    row.className = 'snip-item';
    row.dataset.id = it.id;
    row.classList.toggle('is-active', i === cursor);
    row.setAttribute('role', 'option');

    const main = document.createElement('div');
    main.className = 'snip-item-main';

    const title = document.createElement('div');
    title.className = 'snip-item-title';
    title.textContent = it.title;

    const cmd = document.createElement('code');
    cmd.className = 'snip-item-cmd';
    cmd.textContent = firstLine(it.command);

    main.append(title, cmd);

    if (it.tags?.length) {
      const tags = document.createElement('div');
      tags.className = 'snip-item-tags';
      for (const t of it.tags.slice(0, 3)) {
        const span = document.createElement('span');
        span.textContent = t;
        tags.append(span);
      }
      main.append(tags);
    }

    const del = document.createElement('button');
    del.className = 'snip-del';
    del.title = '删除这条片段';
    del.textContent = '×';
    del.addEventListener('click', async (e) => {
      e.stopPropagation();
      try {
        await host!.rpc.call('snippet.delete', { id: it.id });
        await reload();
      } catch (err) {
        hint(`删除失败：${(err as Error).message}`);
      }
    });

    row.append(main, del);
    row.addEventListener('click', () => {
      cursor = i;
      insertCurrent();
    });
    listEl!.append(row);
  });

  hint(q ? `${shown.length} / ${entries.length} 条` : `${entries.length} 条 · 仅存本机`);
}

function move(delta: number): void {
  if (!shown.length) return;
  cursor = (cursor + delta + shown.length) % shown.length;
  renderList();
  listEl?.querySelector('.snip-item.is-active')?.scrollIntoView({ block: 'nearest' });
}

function insertCurrent(): void {
  const it = shown[cursor];
  if (!it) return;
  if (!host!.insertToActiveTerminal(it.command)) {
    hint('当前没有可输入的终端');
    return;
  }
  closeSnippets();
}

function setAdding(on: boolean): void {
  if (!addBox || !root) return;
  addBox.hidden = !on;
  listEl!.hidden = on;
  root.querySelector<HTMLElement>('.snip-head')?.classList.toggle('is-adding', on);
  if (on) {
    titleInput!.value = '';
    cmdInput!.value = '';
    window.setTimeout(() => titleInput?.focus(), 10);
    hint('Ctrl+Enter 保存');
  } else {
    window.setTimeout(() => input?.focus(), 10);
  }
}

async function saveNew(): Promise<void> {
  if (!cmdInput) return;
  const command = cmdInput.value.trim();
  if (!command) {
    hint('命令内容不能为空');
    cmdInput.focus();
    return;
  }
  try {
    await host!.rpc.call('snippet.save', {
      title: titleInput?.value.trim() ?? '',
      command,
    });
    setAdding(false);
    if (input) input.value = '';
    await reload();
    hint('已保存');
  } catch (err) {
    hint(`保存失败：${(err as Error).message}`);
  }
}

function hint(text: string): void {
  if (!footHint) return;
  footHint.textContent = text;
}

function firstLine(s: string): string {
  const i = s.indexOf('\n');
  return i >= 0 ? s.slice(0, i) : s;
}

/**
 * 模糊匹配：先按子序列判断能否命中，再按"连续命中/开头命中"加权排序。
 * 不引 fuzzy 库——这里的数据量是几十条，排序质量比算法名声更重要。
 */
function rank(items: Snippet[], query: string): Snippet[] {
  const q = query.toLowerCase();
  const scored: { it: Snippet; score: number }[] = [];

  for (const it of items) {
    const title = it.title.toLowerCase();
    const cmd = it.command.toLowerCase();
    const tags = (it.tags ?? []).join(' ').toLowerCase();

    const byTitle = fuzzy(q, title);
    const byCmd = fuzzy(q, cmd);
    const byTags = fuzzy(q, tags);
    const best = Math.max(byTitle, byCmd * 0.85, byTags * 0.7);
    if (best <= 0) continue;

    let score = best;
    if (title.includes(q)) score += 60;
    if (title.startsWith(q)) score += 40;
    scored.push({ it, score });
  }

  scored.sort((a, b) => b.score - a.score);
  return scored.map((s) => s.it);
}

/** 返回 0 表示不匹配；分数越高越接近"整串连续命中"。 */
function fuzzy(q: string, text: string): number {
  if (!q) return 1;
  const at = text.indexOf(q);
  if (at >= 0) return 100 - Math.min(at, 40) * 0.5;

  let qi = 0;
  let score = 0;
  let streak = 0;
  for (let i = 0; i < text.length && qi < q.length; i++) {
    if (text[i] === q[qi]) {
      qi++;
      streak++;
      score += 1 + streak * 0.6;
    } else {
      streak = 0;
    }
  }
  return qi === q.length ? Math.min(score, 60) : 0;
}
