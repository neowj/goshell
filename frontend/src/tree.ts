/**
 * 文件树。
 *
 * 只做"展开 / 收起 / 选中"这三件事，目录内容从后端按需拉取（懒加载），
 * 不在前端缓存整棵树——项目目录动辄上万文件，一次全读会把首屏拖慢。
 */

export type Entry = {
  name: string;
  path: string;
  isDir: boolean;
  size: number;
  lang?: string;
};

export type TreeHooks = {
  list: (path: string) => Promise<Entry[]>;
  open: (entry: Entry) => void;
};

const ICON_DIR =
  '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"><path d="M1.6 4.4a1 1 0 011-1h3l1.3 1.6h6.5a1 1 0 011 1v6.6a1 1 0 01-1 1H2.6a1 1 0 01-1-1z"/></svg>';
const ICON_MD =
  '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"><path d="M4 2.4h5.2L12 5.2v8.4a.8.8 0 01-.8.8H4a.8.8 0 01-.8-.8V3.2a.8.8 0 01.8-.8z"/><path d="M9 2.4v3h3"/><path d="M5.4 9h1.2l.9 1.3.9-1.3h1.2"/></svg>';
const ICON_FILE =
  '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"><path d="M4 2.4h5.2L12 5.2v8.4a.8.8 0 01-.8.8H4a.8.8 0 01-.8-.8V3.2a.8.8 0 01.8-.8z"/><path d="M9 2.4v3h3"/></svg>';

export class FileTree {
  private host: HTMLElement;
  private hooks: TreeHooks;
  private expanded = new Set<string>();
  private activePath = '';
  private activeIsDir = false;

  constructor(host: HTMLElement, hooks: TreeHooks) {
    this.host = host;
    this.hooks = hooks;
  }

  /** 用根目录的一级子项初始化。 */
  async show(entries: Entry[]): Promise<void> {
    this.expanded.clear();
    this.activePath = '';
    await this.render(entries);
  }

  setActive(path: string, isDir = false): void {
    this.activePath = path;
    this.activeIsDir = isDir;
    this.host.querySelectorAll<HTMLElement>('.tree-row').forEach((row) => {
      row.classList.toggle('is-active', row.dataset.path === path);
    });
  }

  /**
   * 新建文件/目录落在哪里：选中目录就放它里面，选中文件就放它同级，
   * 什么都没选就放在根目录。
   */
  targetDir(root: string): string {
    if (!this.activePath) return root;
    if (this.activeIsDir) return this.activePath;
    const cut = this.activePath.lastIndexOf('/');
    return cut > 0 ? this.activePath.slice(0, cut) : root;
  }

  /** 重新列出某个已展开的目录（新建之后刷新用）。 */
  async reload(path: string): Promise<void> {
    const row = Array.from(this.host.querySelectorAll<HTMLElement>('.tree-row')).find(
      (r) => r.dataset.path === path,
    );
    if (!row) return;

    const kids = row.parentElement?.querySelector<HTMLElement>('.tree-kids');
    if (!kids) return;

    this.expanded.add(path);
    row.classList.add('is-open');
    kids.hidden = false;
    await this.fill(kids, path, Number(row.dataset.depth ?? '0') + 1);
  }

  /** 拉取并渲染某个目录的子项。 */
  private async fill(kids: HTMLElement, path: string, depth: number): Promise<void> {
    kids.innerHTML = '<div class="tree-empty">读取中…</div>';
    try {
      const list = await this.hooks.list(path);
      const frag = document.createDocumentFragment();
      if (!list.length) {
        const empty = document.createElement('div');
        empty.className = 'tree-empty';
        empty.textContent = '空目录';
        frag.append(empty);
      } else {
        for (const e of list) frag.append(await this.node(e, depth));
      }
      kids.replaceChildren(frag);
    } catch (err) {
      kids.innerHTML = '';
      const fail = document.createElement('div');
      fail.className = 'tree-empty';
      fail.textContent = (err as Error).message;
      kids.append(fail);
    }
  }

  private async render(entries: Entry[]): Promise<void> {
    const frag = document.createDocumentFragment();
    if (!entries.length) {
      const empty = document.createElement('div');
      empty.className = 'tree-empty';
      empty.textContent = '空目录';
      frag.append(empty);
    } else {
      for (const e of entries) frag.append(await this.node(e, 0));
    }
    this.host.replaceChildren(frag);
  }

  private async node(entry: Entry, depth: number): Promise<HTMLElement> {
    const wrap = document.createElement('div');

    const row = document.createElement('div');
    row.className = 'tree-row';
    row.dataset.path = entry.path;
    row.dataset.depth = String(depth);
    row.style.paddingLeft = `${6 + depth * 13}px`;
    row.classList.toggle('is-active', entry.path === this.activePath);

    const caret = document.createElement('span');
    caret.className = 'tree-caret';
    caret.textContent = entry.isDir ? '▶' : '';
    if (this.expanded.has(entry.path)) row.classList.add('is-open');

    const icon = document.createElement('span');
    icon.className = 'tree-icon';
    icon.innerHTML = entry.isDir ? ICON_DIR : entry.lang === 'markdown' ? ICON_MD : ICON_FILE;

    const label = document.createElement('span');
    label.className = 'tree-label';
    label.textContent = entry.name;
    label.title = entry.path;

    row.append(caret, icon, label);
    wrap.append(row);

    if (entry.isDir) {
      const kids = document.createElement('div');
      kids.className = 'tree-kids';
      kids.hidden = !this.expanded.has(entry.path);
      wrap.append(kids);

      row.addEventListener('click', async () => {
        this.setActive(entry.path, true);
        const open = !this.expanded.has(entry.path);
        if (open) this.expanded.add(entry.path);
        else this.expanded.delete(entry.path);

        row.classList.toggle('is-open', open);
        kids.hidden = !open;
        if (!open || kids.childElementCount) return;
        await this.fill(kids, entry.path, depth + 1);
      });
      return wrap;
    }

    row.addEventListener('click', () => {
      this.setActive(entry.path, false);
      this.hooks.open(entry);
    });
    return wrap;
  }
}
