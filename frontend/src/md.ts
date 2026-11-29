/**
 * Markdown 所见即所得编辑器。
 *
 * 模型是"块"：标题、段落、列表项、引用、代码块各是一块，每块单独
 * contenteditable。这样每块的内容永远是纯文本，序列化回 Markdown
 * 不会有嵌套 HTML 的歧义，光标行为也交给浏览器自己处理。
 *
 * 结构标记（#、-、>、```）永远不显示；行内标记（**粗体**）在块失焦后
 * 渲染成样式，聚焦时回到源码——这是 Typora 之外唯一可靠的做法，
 * 实时变形需要精细的光标迁移，输入法一切换就会错位。
 */

export type BlockKind = 'h1' | 'h2' | 'h3' | 'h4' | 'h5' | 'h6' | 'p' | 'ul' | 'ol' | 'quote' | 'code' | 'hr';

export type Block = {
  kind: BlockKind;
  text: string;
  /** 代码块的语言标记（``` 后面那串的第一个词）。 */
  lang?: string;
  /**
   * 本块在源文档后是否跟着空行。序列化时按它决定要不要补空行——
   * 没有它，"A\nB" 这种软换行段落在每次自动保存后都会被改写成
   * "A\n\nB"，文档被悄悄撑大；反过来丢了该有的空行也一样是变形。
   */
  blankAfter?: boolean;
  /** 有序列表的原始序号（"2." / "3)"），序列化时原样保留，不重排。 */
  marker?: string;
  /** hr 的原始写法（--- / *** / ___），原样保留。 */
  raw?: string;
  /** 代码块围栏（``` 或 ~~~）。用 ~~~ 的文档不能被改写成 ```——围栏里可能有 ```。 */
  fence?: string;
  /** 代码块围栏后的完整信息串（含语言之外的信息），原样保留。 */
  info?: string;
};

export type OutlineItem = { level: number; text: string; index: number };

export type MdHooks = {
  onChange: () => void;
  onOutline: (items: OutlineItem[]) => void;
};

// 引号必须转义：链接语法会把 URL 拼进 href="..."，不转义引号就能用
// [x](" onmouseover=alert(1)) 这类写法逃出属性——那是本地文件到
// wails:// 上下文 JS 执行的直通车。
const esc = (s: string): string =>
  s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');

// 链接只放行安全形态，javascript:/data: 这类执行型协议降级成纯文本。
function safeHref(u: string): string {
  const bare = u.replace(/\s+/g, '').toLowerCase();
  if (/^(javascript|data|vbscript|blob|file):/.test(bare)) return '';
  return u.trim();
}

/** 行内标记 → HTML（失焦态）。 */
function inlineHTML(text: string): string {
  let out = esc(text);
  const holds: string[] = [];
  const hold = (html: string) => `\u0000${holds.push(html) - 1}\u0000`;

  out = out.replace(/`([^`]+)`/g, (_, c: string) => hold(`<code>${c}</code>`));
  out = out.replace(/\[([^\]]+)\]\(([^)]+)\)/g, (_, t: string, u: string) => {
    const href = safeHref(u);
    if (!href) {
      return hold(`<span title="该链接协议被禁用">${t}</span>`);
    }
    return hold(`<a href="${href}" title="${href}">${t}</a>`);
  });
  out = out.replace(/\*\*([^*]+)\*\*/g, (_, c: string) => hold(`<strong>${c}</strong>`));
  out = out.replace(/(^|[^*])\*([^*\n]+)\*/g, (_m, pre: string, c: string) =>
    pre + hold(`<em>${c}</em>`),
  );
  out = out.replace(/~~([^~]+)~~/g, (_, c: string) => hold(`<del>${c}</del>`));

  // 占位符里可能还嵌着占位符（如 `*a \`b\` c*`——em 包住 code），
  // 单趟 replace 不会重扫替换结果，会留下字面 NUL 字符。循环展开直到收敛。
  let prev = out;
  for (let n = 0; n < 8; n++) {
    const next = prev.replace(/\u0000(\d+)\u0000/g, (_, i) => holds[Number(i)] ?? '');
    if (next === prev) break;
    prev = next;
  }
  return prev;
}

// ------------------------------------------------------------------ 解析 / 序列化

export function parseMarkdown(text: string): Block[] {
  const src = text.replace(/\r\n?/g, '\n').split('\n');
  const blocks: Block[] = [];
  // 跨过的空行数：下一块入列时记到前一块的 blankAfter 上，
  // 序列化时原样还回去（保真往返，不悄悄增删空行）。
  let pendingBlank = false;

  for (let i = 0; i < src.length; i++) {
    const line = src[i];

    const fence = /^\s*(```|~~~)\s*(.*)$/.exec(line);
    if (fence) {
      const marker = fence[1];
      const info = fence[2].trim();
      const lang = info.split(/\s+/)[0] || '';
      const body: string[] = [];
      i++;
      while (i < src.length && !new RegExp(`^\\s*${marker}`).test(src[i])) {
        body.push(src[i]);
        i++;
      }
      if (blocks.length && pendingBlank) blocks[blocks.length - 1].blankAfter = true;
      pendingBlank = false;
      blocks.push({ kind: 'code', text: body.join('\n'), lang, fence: marker, info });
      continue;
    }

    if (/^\s*(-{3,}|\*{3,}|_{3,})\s*$/.test(line)) {
      if (blocks.length && pendingBlank) blocks[blocks.length - 1].blankAfter = true;
      pendingBlank = false;
      blocks.push({ kind: 'hr', text: '', raw: line.trim() });
      continue;
    }

    if (!line.trim()) {
      pendingBlank = true;
      continue;
    }

    if (blocks.length && pendingBlank) blocks[blocks.length - 1].blankAfter = true;
    pendingBlank = false;

    const heading = /^(#{1,6})\s+(.*)$/.exec(line);
    if (heading) {
      const kind = `h${heading[1].length}` as BlockKind;
      blocks.push({ kind, text: heading[2] });
      continue;
    }

    const quote = /^>\s?(.*)$/.exec(line);
    if (quote) {
      blocks.push({ kind: 'quote', text: quote[1] });
      continue;
    }

    const ul = /^\s*[-*+]\s+(.*)$/.exec(line);
    if (ul) {
      blocks.push({ kind: 'ul', text: ul[1] });
      continue;
    }

    const ol = /^\s*(\d+[.)])\s+(.*)$/.exec(line);
    if (ol) {
      blocks.push({ kind: 'ol', text: ol[2], marker: ol[1] });
      continue;
    }

    // 连续的普通行各成一段（blankAfter 保证序列化时还原原有的软换行形态）。
    blocks.push({ kind: 'p', text: line.trim() });
  }

  if (!blocks.length) blocks.push({ kind: 'p', text: '' });
  return blocks;
}

export function toMarkdown(blocks: Block[]): string {
  const out: string[] = [];

  blocks.forEach((b, i) => {
    // 块之间是否补空行，完全以源文档为准（blankAfter）：
    // 之前"非列表一律补空行"会把软换行段落越存越松、把紧凑列表越存越散，
    // 每次自动保存都在悄悄改写用户的文件。
    if (i > 0 && blocks[i - 1].blankAfter) out.push('');

    switch (b.kind) {
      case 'h1':
      case 'h2':
      case 'h3':
      case 'h4':
      case 'h5':
      case 'h6':
        out.push(`${'#'.repeat(Number(b.kind[1]))} ${b.text}`);
        break;
      case 'ul':
        out.push(`- ${b.text}`);
        break;
      case 'ol':
        out.push(`${b.marker ?? '1.'} ${b.text}`);
        break;
      case 'quote':
        out.push(`> ${b.text}`);
        break;
      case 'code':
        // 信息串紧跟围栏（```sh），不补空格——补了空格等于每次保存都改写用户文件。
        out.push((b.fence ?? '```') + (b.info ?? ''));
        out.push(b.text);
        out.push(b.fence ?? '```');
        break;
      case 'hr':
        out.push(b.raw || '---');
        break;
      default:
        out.push(b.text);
    }
  });

  return out.join('\n') + '\n';
}

// ------------------------------------------------------------------ 编辑器

export class MarkdownEditor {
  readonly el: HTMLDivElement;
  private hooks: MdHooks;
  private blocks: Block[] = [];
  private nodes: HTMLElement[] = [];

  constructor(hooks: MdHooks) {
    this.hooks = hooks;
    this.el = document.createElement('div');
    this.el.className = 'md-doc';
    this.el.setAttribute('spellcheck', 'false');
  }

  load(markdown: string): void {
    this.blocks = parseMarkdown(markdown);
    this.rebuild();
  }

  toMarkdown(): string {
    this.syncFromDOM();
    return toMarkdown(this.blocks);
  }

  /** 大纲点击：滚到块并聚焦到末尾。 */
  jumpTo(index: number): void {
    const node = this.nodes[index];
    if (!node) return;
    node.scrollIntoView({ block: 'center', behavior: 'smooth' });
    if (node.dataset.kind === 'code') {
      node.querySelector<HTMLTextAreaElement>('textarea')?.focus();
    } else {
      node.focus();
    }
  }

  // ---------------------------------------------------------------- 渲染

  private rebuild(): void {
    this.el.replaceChildren(...this.blocks.map((b, i) => this.buildNode(b, i)));
    this.emitOutline();
  }

  private buildNode(block: Block, index: number): HTMLElement {
    const node = document.createElement('div');
    node.className = 'md-block';
    node.dataset.kind = block.kind;
    node.dataset.index = String(index);
    this.nodes[index] = node;

    if (block.kind === 'hr') {
      node.append(document.createElement('hr'));
      return node;
    }

    if (block.kind === 'code') {
      const pre = document.createElement('div');
      pre.className = 'md-code-box';
      const langTag = document.createElement('span');
      langTag.className = 'md-code-lang';
      langTag.textContent = block.lang || 'text';
      const area = document.createElement('textarea');
      area.className = 'md-code';
      area.spellcheck = false;
      area.value = block.text;
      area.rows = Math.max(2, block.text.split('\n').length);
      area.addEventListener('input', () => {
        this.blocks[index].text = area.value;
        area.rows = Math.max(2, area.value.split('\n').length);
        this.hooks.onChange();
      });
      area.addEventListener('keydown', (e) => this.onCodeKey(e, area, index));
      pre.append(langTag, area);
      node.append(pre);
      return node;
    }

    // 有序列表要显示真实序号：往前数连续的同级项。
    if (block.kind === 'ol') {
      let n = 1;
      for (let i = index - 1; i >= 0 && this.blocks[i].kind === 'ol'; i--) n++;
      node.dataset.no = String(n);
    }

    node.contentEditable = 'true';
    node.innerHTML = inlineHTML(block.text);
    // 失焦时把源码渲染成样式，聚焦时还原源码——这样行内标记不会一直刺眼，
    // 又能随时改。dataset.raw 标记"当前 DOM 显示的是源码"：
    // syncFromDOM 只回收源码态节点的 textContent；渲染态节点的源码
    // 已经在 blur 时写回模型，再读 textContent 会把 **粗体** 这类
    // 标记连同链接 URL 一起抹掉——之前自动保存就是从这里丢格式的。
    node.addEventListener('focus', () => {
      node.dataset.raw = '1';
      if (node.textContent !== block.text) node.textContent = block.text;
    });
    node.addEventListener('blur', () => {
      const text = node.textContent ?? '';
      this.blocks[index].text = text;
      node.innerHTML = inlineHTML(text);
      delete node.dataset.raw;
      this.hooks.onChange();
      this.emitOutline();
    });
    node.addEventListener('input', () => {
      this.blocks[index].text = node.textContent ?? '';
      this.upgradeBlock(node, index);
      this.hooks.onChange();
    });
    node.addEventListener('keydown', (e) => this.onBlockKey(e, node, index));
    node.addEventListener('paste', (e) => {
      // 粘贴一律按纯文本处理：外部 HTML 会带进一堆字体和颜色，
      // 而这里只认 Markdown 语法。
      e.preventDefault();
      const text = e.clipboardData?.getData('text/plain') ?? '';
      document.execCommand('insertText', false, text);
    });
    return node;
  }

  /** 在空块开头按退格 / 在块尾回车时的结构操作。 */
  private onBlockKey(e: KeyboardEvent, node: HTMLElement, index: number): void {
    const block = this.blocks[index];

    // 输入法组字期间的 Enter / Backspace / 空格是"选字"，不是结构操作：
    // 不拦的话，中文输入按 Enter 确认候选会把段落从候选词中间劈开。
    // keyCode 229 是 WKWebView 上组字键事件的标志。
    if (e.isComposing || e.keyCode === 229) return;

    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      const text = node.textContent ?? '';
      const caret = this.caretOffset(node);

      const before = text.slice(0, caret);
      const after = text.slice(caret);
      block.text = before;

      // 列表项：空项回车表示退出列表；否则继续同一级列表。
      let nextKind: BlockKind = 'p';
      if (block.kind === 'ul' || block.kind === 'ol') {
        nextKind = before.trim() ? block.kind : 'p';
        if (!before.trim()) {
          // 当前是空列表项：把它变回普通段落，不再插新行。
          block.kind = 'p';
          this.rerender();
          node.blur();
          this.focusBlock(index);
          return;
        }
      }
      if (block.kind === 'quote' && !before.trim()) nextKind = 'p';

      // 回车分段：段落/新块之间算一个空行；但列表项、引用的**续行**
      // 是紧凑的（"> a\n> b"、"- a\n- b" 源文档里就没有空行），不能加。
      block.blankAfter = !(block.kind === nextKind && nextKind !== 'p');

      this.insertBlock(index + 1, { kind: nextKind, text: after });
      this.focusBlock(index + 1, true);
      return;
    }

    if (e.key === 'Backspace') {
      const text = node.textContent ?? '';
      const caret = this.caretOffset(node);
      if (text === '' && this.blocks.length > 1) {
        e.preventDefault();
        this.removeBlock(index);
        return;
      }
      if (caret === 0 && index > 0) {
        // 合并到前一块：和大多数编辑器的手感一致。
        // 代码块是个 textarea，段落文本并进去会变成代码的一部分——不合并。
        if (this.blocks[index - 1].kind === 'code') return;
        e.preventDefault();
        const prev = this.nodes[index - 1];
        const prevLen = (this.blocks[index - 1]?.text ?? '').length;
        this.blocks[index - 1].text += text;
        this.blocks.splice(index, 1);
        this.rerender();
        this.focusBlock(index - 1, false, prevLen);
        void prev;
        return;
      }
    }

    // Markdown 快捷输入：在段首敲 "# " / "- " / "> " 立刻变成对应块。
    if (e.key === ' ') {
      const text = node.textContent ?? '';
      const caret = this.caretOffset(node);
      if (caret === text.length) {
        const h = /^(#{1,6})$/.exec(text);
        if (h) {
          e.preventDefault();
          block.kind = `h${h[1].length}` as BlockKind;
          block.text = '';
          this.rerender();
          this.focusBlock(index);
          return;
        }
        if (text === '-' || text === '*' || text === '+') {
          e.preventDefault();
          block.kind = 'ul';
          block.text = '';
          this.rerender();
          this.focusBlock(index);
          return;
        }
        if (text === '>') {
          e.preventDefault();
          block.kind = 'quote';
          block.text = '';
          this.rerender();
          this.focusBlock(index);
          return;
        }
        if (text === '```') {
          e.preventDefault();
          block.kind = 'code';
          block.text = '';
          this.rerender();
          this.focusBlock(index);
          return;
        }
      }
    }
  }

  private onCodeKey(e: KeyboardEvent, area: HTMLTextAreaElement, index: number): void {
    // 组字期间不处理（同 onBlockKey）。
    if (e.isComposing || e.keyCode === 229) return;
    // 在代码块末尾连按两次回车退出代码块，和 Typora 的手感一致。
    if (e.key === 'Enter' && !e.shiftKey) {
      const atEnd = area.selectionStart === area.value.length;
      if (atEnd && area.value.endsWith('\n')) {
        e.preventDefault();
        area.value = area.value.slice(0, -1);
        this.blocks[index].text = area.value;
        this.blocks[index].blankAfter = true;
        this.insertBlock(index + 1, { kind: 'p', text: '' });
        this.focusBlock(index + 1);
      }
    }
    if (e.key === 'Backspace' && area.value === '' && this.blocks.length > 1) {
      e.preventDefault();
      this.removeBlock(index);
    }
  }

  /** 输入里的结构关键字（如 "# " 之后紧跟文字）在失焦前不处理，只更新文本。 */
  private upgradeBlock(node: HTMLElement, index: number): void {
    const text = this.blocks[index]?.text ?? '';
    const m = /^(#{1,6})\s+(.+)$/.exec(text);
    if (m && node.dataset.kind === 'p') {
      this.blocks[index].kind = `h${m[1].length}` as BlockKind;
      this.blocks[index].text = m[2];
      this.rerender();
      this.focusBlock(index, true);
    }
  }

  // ---------------------------------------------------------------- 结构操作

  private insertBlock(at: number, block: Block): void {
    this.blocks.splice(at, 0, block);
    this.rerender();
  }

  private removeBlock(index: number): void {
    if (this.blocks.length <= 1) {
      this.blocks[0] = { kind: 'p', text: '' };
    } else {
      this.blocks.splice(index, 1);
    }
    this.rerender();
    this.focusBlock(Math.max(0, index - 1), true);
  }

  private rerender(): void {
    this.rebuild();
    this.hooks.onChange();
  }

  private focusBlock(index: number, atEnd = false, offset?: number): void {
    const node = this.nodes[index];
    if (!node) return;
    if (node.dataset.kind === 'code') {
      const area = node.querySelector<HTMLTextAreaElement>('textarea');
      area?.focus();
      if (atEnd && area) area.setSelectionRange(area.value.length, area.value.length);
      return;
    }
    node.focus();
    const sel = window.getSelection();
    if (!sel) return;
    const range = document.createRange();
    const target = node;
    range.selectNodeContents(target);
    if (atEnd) range.collapse(false);
    else {
      const pos = Math.min(offset ?? 0, (target.textContent ?? '').length);
      this.setCaret(target, pos);
      return;
    }
    sel.removeAllRanges();
    sel.addRange(range);
  }

  private setCaret(node: HTMLElement, offset: number): void {
    const walker = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
    let remaining = offset;
    let current: Node | null = walker.nextNode();
    while (current) {
      const len = current.textContent?.length ?? 0;
      if (remaining <= len) {
        const range = document.createRange();
        range.setStart(current, remaining);
        range.collapse(true);
        const sel = window.getSelection();
        sel?.removeAllRanges();
        sel?.addRange(range);
        return;
      }
      remaining -= len;
      current = walker.nextNode();
    }
    const range = document.createRange();
    range.selectNodeContents(node);
    range.collapse(false);
    const sel = window.getSelection();
    sel?.removeAllRanges();
    sel?.addRange(range);
  }

  private caretOffset(node: HTMLElement): number {
    const sel = window.getSelection();
    if (!sel || !sel.rangeCount) return (node.textContent ?? '').length;
    const range = sel.getRangeAt(0);
    const pre = range.cloneRange();
    pre.selectNodeContents(node);
    pre.setEnd(range.endContainer, range.endOffset);
    return pre.toString().length;
  }

  /** 从 DOM 收回文本（大改动后由 toMarkdown 调用）。 */
  private syncFromDOM(): void {
    this.nodes.forEach((node, i) => {
      if (!node || !this.blocks[i]) return;
      if (node.dataset.kind === 'code') {
        const area = node.querySelector<HTMLTextAreaElement>('textarea');
        if (area) this.blocks[i].text = area.value;
      } else if (node.dataset.raw) {
        // 只有源码态的节点才以 DOM 为准；渲染态节点的源码在 blur
        // 时已经写进模型，这里读 textContent 反而是丢格式。
        this.blocks[i].text = node.textContent ?? '';
      }
    });
  }

  private emitOutline(): void {
    const items: OutlineItem[] = [];
    this.blocks.forEach((b, i) => {
      if (/^h[1-6]$/.test(b.kind)) {
        items.push({ level: Number(b.kind[1]), text: b.text.trim() || '（空标题）', index: i });
      }
    });
    this.hooks.onOutline(items);
  }
}
