import { MarkdownEditor, type OutlineItem } from './md';

/**
 * 内置文本编辑器。
 *
 * 为什么自己写而不用 CodeMirror：这个应用的全部前端依赖加起来不到 400 KB，
 * 一个编辑器库能把体积翻倍，而我们只需要"看得清 + 改得动"——语法高亮、
 * 行号、自动保存。文本编辑的撤销、输入法、光标行为全部交给原生 textarea，
 * 它比任何自研实现都可靠；高亮只是垫在它下面的一层彩色影子。
 */

export type Doc = {
  path: string;
  name: string;
  dir: string;
  lang: string;
  content: string;
  modTime: number;
  size: number;
  /** 打开代次，保存时原样带回，防止旧内容覆盖新内容。 */
  docId: string;
};

export type SaveResult = { modTime: number; size: number };

/** 二进制/Office 文件的只读预览。Data 是 base64，HTML 由后端生成并已转义。 */
export type Preview = {
  path: string;
  name: string;
  dir: string;
  kind: 'pdf' | 'image' | 'docx' | 'xlsx' | 'doc' | 'xls' | 'none';
  mime?: string;
  data?: string;
  html?: string;
  note?: string;
  size: number;
  /** 打开时的修改时间（毫秒），二进制写回时用来发现外部修改。 */
  modTime?: number;
  /** PDF 页数。 */
  pages?: number;
};

export type VersionEntry = {
  id: string;
  time: number;
  blob: string;
  size: number;
  /** baseline 会话基线 / anchor 定时锚点 / mark 手动标记 */
  kind: 'baseline' | 'anchor' | 'mark';
};

export type VersionSession = {
  id: string;
  start: number;
  end: number;
  entries: VersionEntry[];
};

export type EditorHooks = {
  /** 写回磁盘。conflict 由调用方抛出的错误消息标识。 */
  onSave: (
    path: string,
    content: string,
    docId: string,
    modTime: number,
    force: boolean,
  ) => Promise<SaveResult>;
  /** 打开文件后通知外部："当前目录"变了，新终端应该开在这里。 */
  onDirChange: (dir: string) => void;
  onReveal: (path: string) => void;
  /** 交给系统默认应用打开（旧版 Office、超大 PDF 的兜底）。 */
  onOpenExternal: (path: string) => void;
  /** 列出某个文件的历史版本。 */
  onHistory: (path: string) => Promise<{ sessions: VersionSession[]; binary: boolean }>;
  /** 读取某个历史版本的内容，用于恢复前对比。 */
  onHistoryRead: (path: string, id: string) => Promise<{ binary: boolean; content?: string; size: number }>;
  /** 手动记一版当前内容（面板上的"存个标记"）。 */
  onHistoryMark: (path: string, content: string) => Promise<void>;
  /** 把某个版本写回文件；返回恢复后的文档/预览，供界面立即刷新。 */
  onRestore: (path: string, id: string, modTime: number) => Promise<{ kind: string; doc?: Doc; preview?: Preview }>;
  /** 把表格单元格改动写回 xlsx。 */
  onXlsxSave: (
    path: string,
    edits: Array<{ sheet: string; ref: string; value: string }>,
    modTime: number,
  ) => Promise<{ modTime: number; size: number }>;
  /** PDF 页面编辑（旋转 / 删页），返回重新打开后的预览。 */
  onPdfEdit: (
    path: string,
    action: string,
    page: number,
    modTime: number,
  ) => Promise<{ kind: string; doc?: Doc; preview?: Preview }>;
  onClose: () => void;
};

const esc = (s: string): string =>
  s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');

/** 历史面板里的人类可读体积。 */
function formatSize(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

type DiffRow = { kind: 'same' | 'add' | 'del'; text: string };

/**
 * 行级 LCS 对比。before = 历史版本，after = 当前内容。
 *
 * 超过 cap 行直接放弃（返回 null）：O(n·m) 的表在界面线程里跑大文件会卡死，
 * 那种时候"能恢复"比"能逐行看"更重要。
 */
function diffLines(before: string[], after: string[], cap = 800): DiffRow[] | null {
  const n = before.length;
  const m = after.length;
  if (n > cap || m > cap) return null;

  const w = m + 1;
  const dp = new Uint32Array((n + 1) * w);
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      dp[i * w + j] =
        before[i] === after[j]
          ? dp[(i + 1) * w + j + 1] + 1
          : Math.max(dp[(i + 1) * w + j], dp[i * w + j + 1]);
    }
  }

  const rows: DiffRow[] = [];
  let i = 0;
  let j = 0;
  while (i < n && j < m) {
    if (before[i] === after[j]) {
      rows.push({ kind: 'same', text: before[i] });
      i++;
      j++;
    } else if (dp[(i + 1) * w + j] >= dp[i * w + j + 1]) {
      rows.push({ kind: 'del', text: before[i] });
      i++;
    } else {
      rows.push({ kind: 'add', text: after[j] });
      j++;
    }
  }
  while (i < n) rows.push({ kind: 'del', text: before[i++] });
  while (j < m) rows.push({ kind: 'add', text: after[j++] });
  return rows;
}

/** 会话标题："今天 14:30 的编辑" / "昨天 20:10 的编辑" / "11月28日 14:30 的编辑"。 */
function sessionLabel(ms: number): string {
  const d = new Date(ms);
  const now = new Date();
  const pad = (n: number) => String(n).padStart(2, '0');
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  if (d.toDateString() === now.toDateString()) return `今天 ${hm} 的编辑`;
  const y = new Date(now);
  y.setDate(y.getDate() - 1);
  if (d.toDateString() === y.toDateString()) return `昨天 ${hm} 的编辑`;
  return `${d.getMonth() + 1}月${d.getDate()}日 ${hm} 的编辑`;
}

function renderDiffRow(r: DiffRow): HTMLElement {
  const div = document.createElement('div');
  div.className = `ed-diff-line is-${r.kind}`;
  const mark = r.kind === 'add' ? '+' : r.kind === 'del' ? '-' : ' ';
  div.textContent = `${mark} ${r.text}`;
  return div;
}

/** 占位符：把已生成的 HTML 片段先抽出来，避免后续正则改到标签内部。 */
class Holds {
  private parts: string[] = [];

  hold(html: string): string {
    this.parts.push(html);
    return `\u0000${this.parts.length - 1}\u0000`;
  }

  restore(s: string): string {
    return s.replace(/\u0000(\d+)\u0000/g, (_, i) => this.parts[Number(i)] ?? '');
  }
}

const LANG_LABEL: Record<string, string> = {
  markdown: 'Markdown',
  yaml: 'YAML',
  json: 'JSON',
  toml: 'TOML',
  ini: '配置',
  shell: 'Shell',
  go: 'Go',
  python: 'Python',
  javascript: 'JavaScript',
  markup: 'HTML/XML',
  css: 'CSS',
  plain: '文本',
};

const KIND_LABEL: Record<string, string> = {
  pdf: 'PDF',
  image: '图片',
  docx: 'Word 文档',
  xlsx: 'Excel 表格',
  pptx: '演示文稿',
  doc: 'Word 文档',
  xls: 'Excel（旧版）',
  ppt: 'PPT（旧版）',
  odf: 'ODF 文档',
  ofd: 'OFD 版式',
  rtf: 'RTF',
  csv: 'CSV 表格',
  tsv: 'TSV 表格',
  zip: '压缩包',
  none: '无法预览',
};

// ------------------------------------------------------------------ 高亮

const span = (cls: string, text: string) => `<span class="${cls}">${text}</span>`;

function hlJSON(text: string): string {
  const re =
    /("(?:\\.|[^"\\])*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|\b(true|false|null)\b|([{}[\],:])/g;
  return text
    .split('\n')
    .map((line) => {
      let out = '';
      let last = 0;
      let m: RegExpExecArray | null;
      re.lastIndex = 0;
      while ((m = re.exec(line))) {
        out += esc(line.slice(last, m.index));
        if (m[1]) {
          const key = esc(m[1]);
          out += m[2] ? span('tok-key', key) + esc(m[2]) : span('tok-str', key);
        } else if (m[3]) out += span('tok-num', m[3]);
        else if (m[4]) out += span('tok-bool', m[4]);
        else if (m[5]) out += span('tok-punc', esc(m[5]));
        last = m.index + m[0].length;
      }
      return out + esc(line.slice(last));
    })
    .join('\n');
}

/**
 * YAML 的缩进参考线。
 *
 * 把每两个空格包成一个 span，靠内阴影画一条竖线（inset 不影响布局宽度，
 * 所以和上层 textarea 的字符位置仍然逐像素对齐）。连续几行的同层缩进
 * 自然接成一条贯穿的竖线，就是截图里那种效果。
 */
function indentGuides(indent: string): string {
  let out = '';
  let i = 0;
  for (; i + 2 <= indent.length; i += 2) out += '<span class="ig">  </span>';
  return out + esc(indent.slice(i));
}

function hlYAML(text: string): string {
  const valueRe =
    /("(?:\\.|[^"\\])*"|'(?:''|[^'])*')|(-?\d+(?:\.\d+)?)|\b(true|false|null|yes|no|on|off)\b/gi;

  const value = (raw: string): string => {
    const hash = raw.search(/\s#/);
    const body = hash >= 0 ? raw.slice(0, hash) : raw;
    const tail = hash >= 0 ? raw.slice(hash) : '';

    let out = '';
    let last = 0;
    let m: RegExpExecArray | null;
    valueRe.lastIndex = 0;
    while ((m = valueRe.exec(body))) {
      out += esc(body.slice(last, m.index));
      if (m[1]) out += span('tok-str', esc(m[1]));
      else if (m[2]) out += span('tok-num', m[2]);
      else if (m[3]) out += span('tok-bool', m[3]);
      last = m.index + m[0].length;
    }
    out += esc(body.slice(last));
    return out + (tail ? span('tok-com', esc(tail)) : '');
  };

  return text
    .split('\n')
    .map((line) => {
      if (/^\s*#/.test(line)) {
        const m = /^(\s*)(.*)$/.exec(line)!;
        return indentGuides(m[1]) + span('tok-com', esc(m[2]));
      }
      if (/^\s*(---|\.\.\.)\s*$/.test(line)) return span('tok-punc', esc(line));

      const kv = /^(\s*)(-\s+)?([A-Za-z0-9_.\-"'/]+)(\s*:)(.*)$/.exec(line);
      if (kv) {
        const [, indent, dash, key, colon, rest] = kv;
        return (
          indentGuides(indent) +
          (dash ? span('tok-punc', esc(dash)) : '') +
          span('tok-key', esc(key)) +
          span('tok-punc', esc(colon)) +
          value(rest)
        );
      }

      const li = /^(\s*)(-\s+)(.*)$/.exec(line);
      if (li) {
        return indentGuides(li[1]) + span('tok-punc', esc(li[2])) + value(li[3]);
      }
      const plain = /^(\s*)(.*)$/.exec(line)!;
      return indentGuides(plain[1]) + value(plain[2]);
    })
    .join('\n');
}

function hlMarkdown(text: string): string {
  let inFence = false;

  return text
    .split('\n')
    .map((line) => {
      if (/^\s*(```|~~~)/.test(line)) {
        inFence = !inFence;
        return span('tok-com', esc(line));
      }
      if (inFence) return span('tok-code', esc(line));

      if (/^\s{0,3}#{1,6}\s/.test(line)) return span('tok-head', esc(line));
      if (/^\s{0,3}>/.test(line)) return span('tok-quote', esc(line));

      const holds = new Holds();
      let out = esc(line);

      // 行内先抽成占位符，后面的规则就不会改到已生成的标签。
      out = out.replace(/`([^`]+)`/g, (_, c: string) => holds.hold(span('tok-code', `\`${c}\``)));
      out = out.replace(/\[([^\]]+)\]\(([^)]+)\)/g, (_, t: string, u: string) =>
        holds.hold(span('tok-link', `[${t}](${u})`)),
      );
      out = out.replace(/(\*\*[^*]+\*\*|__[^_]+__)/g, (m: string) => holds.hold(span('tok-bold', m)));
      out = out.replace(/(?<!\*)\*([^*\n]+)\*(?!\*)/g, (_m, c: string) =>
        holds.hold(span('tok-em', `*${c}*`)),
      );

      if (/^\s*([-*+]|\d+\.)\s/.test(line)) out = span('tok-list', out);
      return holds.restore(out);
    })
    .join('\n');
}

/** INI / TOML / nginx.conf / .env 这类键值配置。 */
function hlConfig(text: string): string {
  return text
    .split('\n')
    .map((line) => {
      if (/^\s*[#;]/.test(line)) return span('tok-com', esc(line));
      const sec = /^\s*(\[[^\]]+\])/.exec(line);
      if (sec) {
        return esc(line.slice(0, sec.index)) + span('tok-head', esc(sec[1])) + esc(line.slice(sec.index + sec[0].length));
      }
      const kv = /^(\s*)([A-Za-z0-9_.\-]+)(\s*=\s*)(.*)$/.exec(line);
      if (kv) {
        return esc(kv[1]) + span('tok-key', esc(kv[2])) + span('tok-punc', esc(kv[3])) + hlJSONish(kv[4]);
      }
      const spaceKv = /^(\s*)([A-Za-z0-9_.\-]+)(\s+)([^#;]+)(.*)$/.exec(line);
      if (spaceKv) {
        return (
          esc(spaceKv[1]) +
          span('tok-key', esc(spaceKv[2])) +
          esc(spaceKv[3]) +
          span('tok-str', esc(spaceKv[4])) +
          (spaceKv[5] ? span('tok-com', esc(spaceKv[5])) : '')
        );
      }
      return hlJSONish(line);
    })
    .join('\n');
}

/** 值部分：字符串/数字/注释，够用即可。 */
function hlJSONish(raw: string): string {
  const hash = raw.search(/\s[#;]/);
  const body = hash >= 0 ? raw.slice(0, hash) : raw;
  const tail = hash >= 0 ? raw.slice(hash) : '';

  const holds = new Holds();
  let out = esc(body);
  out = out.replace(/("(?:\\.|[^"\\])*"|'(?:''|[^'])*')/g, (m: string) => holds.hold(span('tok-str', m)));
  out = out.replace(/\b(true|false|null)\b/g, (m: string) => holds.hold(span('tok-bool', m)));
  out = out.replace(/(?<![\w.])(-?\d+(?:\.\d+)?)(?![\w.])/g, (m: string) => holds.hold(span('tok-num', m)));
  return holds.restore(out) + (tail ? span('tok-com', esc(tail)) : '');
}

function hlShell(text: string): string {
  return text
    .split('\n')
    .map((line) => {
      if (/^\s*#/.test(line)) return span('tok-com', esc(line));
      const holds = new Holds();
      let out = esc(line);
      out = out.replace(/(["'])(?:\\.|(?!\1).)*\1/g, (m: string) => holds.hold(span('tok-str', m)));
      out = out.replace(/\$\{?[A-Za-z_][A-Za-z0-9_]*\}?/g, (m: string) => holds.hold(span('tok-num', m)));
      out = out.replace(
        /\b(if|then|else|elif|fi|for|while|do|done|case|esac|function|return|export|local|echo)\b/g,
        (m: string) => holds.hold(span('tok-key', m)),
      );
      return holds.restore(out);
    })
    .join('\n');
}

/** 只标注释和字符串的通用高亮，覆盖 go/python/js 这类。 */
function hlGeneric(text: string): string {
  return text
    .split('\n')
    .map((line) => {
      const holds = new Holds();
      let out = esc(line);
      out = out.replace(/("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*')/g, (m: string) => holds.hold(span('tok-str', m)));
      out = out.replace(/(#|\/\/).*$/, (m: string) => holds.hold(span('tok-com', m)));
      return holds.restore(out);
    })
    .join('\n');
}

export function highlight(text: string, lang: string): string {
  switch (lang) {
    case 'json':
      return hlJSON(text);
    case 'yaml':
      return hlYAML(text);
    case 'markdown':
      return hlMarkdown(text);
    case 'toml':
    case 'ini':
      return hlConfig(text);
    case 'shell':
      return hlShell(text);
    case 'go':
    case 'python':
    case 'javascript':
      return hlGeneric(text);
    default:
      return esc(text);
  }
}

// ------------------------------------------------------------------ 编辑器

/**
 * 超过这个体量就不做高亮了：全量重建一次 innerHTML 要几十毫秒，
 * 每敲一个字都卡一下比没有颜色难用得多。
 */
const HL_LIMIT = 256 * 1024;

export class EditorPane {
  readonly el: HTMLDivElement;
  private nameEl: HTMLElement;
  private pathEl: HTMLElement;
  private langEl: HTMLElement;
  private stateEl: HTMLElement;
  private gutter: HTMLDivElement;
  private code: HTMLElement;
  private input: HTMLTextAreaElement;

  private hooks: EditorHooks;
  private doc: Doc | null = null;
  /** Markdown 文档走所见即所得模式，其余格式用带高亮的纯文本模式。 */
  private md: MarkdownEditor | null = null;
  private mode: 'text' | 'md' | 'doc' = 'text';
  private docHost: HTMLDivElement;
  /** PDF/图片的临时 Object URL，切换文件时必须回收，否则 blob 会一直驻留内存。 */
  private blobUrl: string | null = null;
  private previewPath = '';
  /** 预览打开时的修改时间，PDF 写回时用于冲突检查。 */
  private previewModTime = 0;
  private outlineEl: HTMLDivElement;
  private mdHost: HTMLDivElement;
  private gutterEl: HTMLDivElement;
  private scrollEl: HTMLDivElement;
  private dirty = false;
  private saving = false;
  private saveTimer: number | null = null;
  // inputSeq 记录"保存发起之后有没有新输入"：在途保存完成时不能无脑把
  // dirty 清掉，否则保存期间敲进去的那段会被标成"已保存"实际却没写盘。
  private inputSeq = 0;
  // closing 表示 close() 被在途保存挡住：保存落地后再收尾，
  // 直接置空 doc 会把最后一段编辑丢掉。
  private closing = false;
  private hlTimer: number | null = null;
  private conflict = false;

  /** Excel 编辑：待保存的单元格改动，键是 sheet|ref。 */
  private xlsxEdits = new Map<string, { sheet: string; ref: string; value: string }>();
  private xlsxModTime = 0;
  private xlsxTimer: number | null = null;

  constructor(hooks: EditorHooks) {
    this.hooks = hooks;

    this.el = document.createElement('div');
    this.el.className = 'editor';
    this.el.hidden = true;
    this.el.innerHTML = `
      <header class="ed-head">
        <div class="ed-title">
          <b class="ed-name">—</b>
          <span class="ed-path"></span>
        </div>
        <span class="ed-lang">—</span>
        <span class="ed-state">—</span>
        <button class="ed-btn" data-ed="history" title="历史版本（最近 20 次）">历史</button>
        <button class="ed-btn" data-ed="external" title="用系统应用打开" hidden>系统打开</button>
        <button class="ed-btn" data-ed="reveal" title="在文件管理器中显示">定位</button>
        <button class="ed-btn ed-close" data-ed="close" title="关闭编辑器">✕</button>
      </header>
      <div class="ed-history" hidden>
        <div class="ed-history-head">
          <span>历史版本（最近 30 天）</span>
          <span class="ed-history-actions">
            <button class="ed-btn" data-ed="history-mark" title="把当前内容立刻记一版">存个标记</button>
            <button class="ed-history-x" data-ed="history-close" title="关闭">✕</button>
          </span>
        </div>
        <ul class="ed-history-list"></ul>
        <div class="ed-history-diff" hidden>
          <div class="ed-diff-head"><span class="ed-diff-title">与当前内容对比</span><button class="ed-history-x" data-ed="diff-close" title="收起">✕</button></div>
          <div class="ed-diff-body"></div>
        </div>
      </div>
      <div class="ed-body">
        <div class="ed-outline" hidden></div>
        <div class="ed-gutter"></div>
        <div class="ed-scroll">
          <pre class="ed-hl" aria-hidden="true"><code></code></pre>
          <textarea class="ed-input" spellcheck="false" wrap="off"></textarea>
        </div>
        <div class="md-host" hidden></div>
        <div class="doc-host" hidden></div>
      </div>
      <div class="ed-grip" title="拖动调整高度"></div>
      <footer class="ed-foot"><span class="ed-conflict" hidden>文件已被外部修改</span><button class="ed-force" hidden>覆盖</button></footer>
    `;

    this.nameEl = this.el.querySelector('.ed-name')!;
    this.pathEl = this.el.querySelector('.ed-path')!;
    this.langEl = this.el.querySelector('.ed-lang')!;
    this.stateEl = this.el.querySelector('.ed-state')!;
    this.gutter = this.el.querySelector('.ed-gutter')!;
    this.code = this.el.querySelector('.ed-hl code')!;
    this.input = this.el.querySelector('.ed-input')!;
    this.outlineEl = this.el.querySelector('.ed-outline')!;
    this.mdHost = this.el.querySelector('.md-host')!;
    this.gutterEl = this.el.querySelector('.ed-gutter')!;
    this.scrollEl = this.el.querySelector('.ed-scroll')!;
    this.docHost = this.el.querySelector('.doc-host')!;

    this.el.querySelector('[data-ed="close"]')!.addEventListener('click', () => this.close());
    this.el.querySelector('[data-ed="reveal"]')!.addEventListener('click', () => {
      const path = this.doc?.path ?? this.previewPath;
      if (path) this.hooks.onReveal(path);
    });
    this.el.querySelector('[data-ed="external"]')!.addEventListener('click', () => {
      if (this.previewPath) this.hooks.onOpenExternal(this.previewPath);
    });
    this.el.querySelector('[data-ed="history"]')!.addEventListener('click', () => void this.openHistory());
    this.el.querySelector('[data-ed="history-close"]')!.addEventListener('click', () => {
      const panel = this.el.querySelector<HTMLElement>('.ed-history');
      if (panel) panel.hidden = true;
    });
    this.el.querySelector('[data-ed="history-mark"]')!.addEventListener('click', () => void this.markVersion());
    this.el.querySelector('[data-ed="diff-close"]')!.addEventListener('click', () => {
      const diff = this.el.querySelector<HTMLElement>('.ed-history-diff');
      if (diff) diff.hidden = true;
    });
    this.el.querySelector('.ed-force')!.addEventListener('click', () => void this.save(true));

    this.initGrip();

    this.input.addEventListener('input', () => this.onInput());
    this.input.addEventListener('scroll', () => this.syncScroll());
    this.input.addEventListener('keydown', (e) => {
      // Ctrl/Cmd+S 立即保存——自动保存之外，用户按了就应该马上落盘。
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's') {
        e.preventDefault();
        void this.save(false);
      }
      // Tab 缩进两个空格，而不是把焦点移走。
      if (e.key === 'Tab') {
        e.preventDefault();
        const { selectionStart: s, selectionEnd: e2 } = this.input;
        this.input.setRangeText('  ', s, e2, 'end');
        this.onInput();
      }
    });
    // Markdown 模式下源码 textarea 是隐藏的，焦点在 contenteditable 上，
    // Ctrl+S 必须绑在这条真实焦点路径上才拦得到。
    this.mdHost.addEventListener('keydown', (e) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's') {
        e.preventDefault();
        void this.save(false);
      }
    });
    // 拖动窗口改变宽度时，行号与代码的对齐会依赖等宽字体，无需重排；
    // 但要保证滚动同步仍然正确。
    window.addEventListener('resize', () => this.syncScroll());
  }

  /**
   * 拖动分隔条调整编辑器高度。
   *
   * 内容在上、终端在下，两者都需要空间：看文档时要大，敲命令时要小。
   * 高度写进 CSS 变量由样式统一消费，终端自己靠 ResizeObserver 重排。
   */
  private initGrip(): void {
    const grip = this.el.querySelector<HTMLElement>('.ed-grip');
    if (!grip) return;

    // 构造时这个面板还没插进 stage，所以 parentElement 要拖到真正拖拽时再取。
    grip.addEventListener('pointerdown', (e) => {
      const stage = this.el.parentElement;
      if (!stage) return;
      e.preventDefault();
      grip.setPointerCapture(e.pointerId);
      const top = stage.getBoundingClientRect().top;
      const total = stage.getBoundingClientRect().height;

      const move = (ev: PointerEvent) => {
        if (e.pointerId !== ev.pointerId) return;
        const h = Math.min(Math.max(ev.clientY - top, 140), total - 180);
        stage.style.setProperty('--editor-h', `${Math.round(h)}px`);
      };
      const detach = () => {
        grip.removeEventListener('pointermove', move);
        grip.removeEventListener('pointerup', up);
        grip.removeEventListener('pointercancel', cancel);
      };
      const up = (ev: PointerEvent) => {
        if (e.pointerId !== ev.pointerId) return;
        detach();
        const h = stage.style.getPropertyValue('--editor-h').replace('px', '');
        if (h) localStorage.setItem('goshell:editor-h', h);
      };
      // pointercancel（拖拽被系统打断，比如手势冲突）也要摘监听，
      // 否则每次打断泄漏一对 listener，拖几十次后移动事件越叠越多。
      const cancel = (ev: PointerEvent) => {
        if (e.pointerId !== ev.pointerId) return;
        detach();
      };

      grip.addEventListener('pointermove', move);
      grip.addEventListener('pointerup', up);
      grip.addEventListener('pointercancel', cancel);
    });
  }

  get currentDir(): string {
    return this.doc?.dir ?? '';
  }

  get isOpen(): boolean {
    return !this.el.hidden;
  }

  /** 打开一个文档（内容已由后端读好）。flush=false 用于恢复历史后直接换内容。 */
  open(doc: Doc, flush = true): void {
    if (flush) {
      this.flushPendingSave();
      this.flushXlsx();
    }
    // 上一份文档的"在途保存"可能还挂着 closing 标记（保存落地后补关）。
    // 现在打开的是新文档，那个收尾不能再执行——否则刚打开就被隐藏。
    this.closing = false;
    this.doc = doc;
    this.dirty = false;
    this.conflict = false;

    this.el.hidden = false;
    this.applySavedHeight();
    this.el.classList.remove('is-doc');
    this.docHost.hidden = true;
    this.previewPath = '';
    this.revokeBlob();
    this.setExternal(false);
    const hp = this.el.querySelector<HTMLElement>('.ed-history');
    if (hp) hp.hidden = true;

    this.nameEl.textContent = doc.name;
    this.pathEl.textContent = doc.dir;
    this.pathEl.title = doc.path;
    this.langEl.textContent = LANG_LABEL[doc.lang] ?? doc.lang;

    // Markdown 走所见即所得：不显示 #、-、> 这些标记，直接在文档上编辑。
    this.mode = doc.lang === 'markdown' ? 'md' : 'text';
    const isMd = this.mode === 'md';
    this.el.classList.toggle('is-md', isMd);
    this.gutterEl.hidden = isMd;
    this.scrollEl.hidden = isMd;
    this.mdHost.hidden = !isMd;
    this.outlineEl.hidden = true;

    if (isMd) {
      if (!this.md) {
        this.md = new MarkdownEditor({
          onChange: () => this.onMdChange(),
          onOutline: (items) => this.renderOutline(items),
        });
        this.mdHost.append(this.md.el);
      }
      this.md.load(doc.content);
    } else {
      this.input.value = doc.content;
      this.render();
      this.input.focus();
    }

    this.setState('已保存');
    this.hooks.onDirChange(doc.dir);
  }

  close(): void {
    this.flushXlsx();
    // 关掉编辑器不等于丢弃改动：自动保存的承诺要兑现到最后一刻。
    // 有保存正在途时不能直接置空 doc——flush 会被 saving 挡掉，
    // 最后一段编辑就丢了。挂起收尾，等在途保存落地（或补一刀）再关。
    this.flushPendingSave();
    if (this.saving) {
      this.closing = true;
      return;
    }
    this.finishClose();
  }

  private finishClose(): void {
    this.closing = false;
    this.el.hidden = true;
    this.doc = null;
    this.revokeBlob();
    this.hooks.onClose();
  }

  /**
   * 打开一份只读预览。
   *
   * 和文本编辑共用同一个面板：头部、目录联动、拖拽调高都复用，
   * 只有中间那块内容换成文档/表格/PDF。
   */
  openPreview(pv: Preview): void {
    this.flushPendingSave();
    this.flushXlsx();
    // 同 open()：旧文档的在途保存不得把新打开的预览关掉。
    this.closing = false;
    this.doc = null;
    this.dirty = false;
    this.conflict = false;
    this.setConflict(false);

    this.mode = 'doc';
    this.el.hidden = false;
    this.applySavedHeight();
    this.el.classList.remove('is-md');
    this.el.classList.add('is-doc');
    this.gutterEl.hidden = true;
    this.scrollEl.hidden = true;
    this.mdHost.hidden = true;
    this.outlineEl.hidden = true;
    this.docHost.hidden = false;
    const hp = this.el.querySelector<HTMLElement>('.ed-history');
    if (hp) hp.hidden = true;

    this.nameEl.textContent = pv.name;
    this.pathEl.textContent = pv.dir;
    this.pathEl.title = pv.path;
    this.langEl.textContent = KIND_LABEL[pv.kind] ?? pv.kind;
    this.previewPath = pv.path;
    this.previewModTime = pv.modTime ?? 0;
    this.setState(pv.kind === 'pdf' || pv.kind === 'image' ? '只读预览' : '只读');

    // 只有真读不了的东西才需要"系统打开"；能预览的给个按钮反而误导。
    this.setExternal(pv.kind === 'doc' || pv.kind === 'xls' || pv.kind === 'none' || pv.kind === 'pdf');

    this.renderPreview(pv);
    this.hooks.onDirChange(pv.dir);
  }

  private renderPreview(pv: Preview): void {
    this.revokeBlob();
    this.docHost.replaceChildren();
    this.docHost.scrollTop = 0;

    if (pv.kind === 'pdf' || pv.kind === 'image') {
      const bytes = this.base64ToBytes(pv.data ?? '');
      const url = URL.createObjectURL(
        new Blob([bytes], { type: pv.mime || 'application/octet-stream' }),
      );
      this.blobUrl = url;

      if (pv.kind === 'image') {
        const img = document.createElement('img');
        img.className = 'pv-image';
        img.src = url;
        img.alt = pv.name;
        this.docHost.append(img);
      } else {
        // WKWebView 内建 PDF 渲染；万一某台机器上是空白，
        // 头部的"系统打开"就是出路，不给用户留死胡同。
        const wrap = document.createElement('div');
        wrap.className = 'pv-pdf-wrap';

        const bar = document.createElement('div');
        bar.className = 'pv-pdf-bar';
        const count = document.createElement('span');
        count.className = 'pv-pdf-count';
        count.textContent = pv.pages ? `共 ${pv.pages} 页` : '';
        bar.append(count);

        const mkBtn = (label: string, title: string, fn: () => void) => {
          const b = document.createElement('button');
          b.className = 'ed-btn';
          b.textContent = label;
          b.title = title;
          b.addEventListener('click', fn);
          bar.append(b);
          return b;
        };

        const runEdit = async (action: string, page = 0) => {
          bar.querySelectorAll('button').forEach((b) => ((b as HTMLButtonElement).disabled = true));
          this.setState('处理中…');
          try {
            const res = await this.hooks.onPdfEdit(this.previewPath, action, page, this.previewModTime);
            if (res.preview) this.openPreview(res.preview);
            else if (res.doc) this.open(res.doc);
          } catch (err) {
            this.setState(`操作失败：${(err as Error).message}`);
            bar.querySelectorAll('button').forEach((b) => ((b as HTMLButtonElement).disabled = false));
          }
        };

        mkBtn('左转 90°', '所有页面逆时针旋转 90°', () => void runEdit('rotate-ccw'));
        mkBtn('右转 90°', '所有页面顺时针旋转 90°', () => void runEdit('rotate-cw'));

        const pageInput = document.createElement('input');
        pageInput.className = 'pv-pdf-page';
        pageInput.type = 'number';
        pageInput.min = '1';
        pageInput.value = '1';
        pageInput.title = '要删除的页码';
        if (pv.pages && pv.pages > 1) pageInput.max = String(pv.pages);
        bar.append(pageInput);

        const del = mkBtn('删除该页', '删除上面输入的页码', () => {
          const n = Number.parseInt(pageInput.value, 10);
          if (!Number.isFinite(n) || n < 1) {
            this.setState('请输入有效页码');
            return;
          }
          if (!window.confirm(`删除第 ${n} 页？会先存一版历史，可以恢复。`)) return;
          void runEdit('delete', n);
        });
        if (pv.pages && pv.pages <= 1) del.disabled = true;

        const frame = document.createElement('iframe');
        frame.className = 'pv-pdf';
        frame.title = pv.name;
        frame.src = url;

        wrap.append(bar, frame);
        this.docHost.append(wrap);
      }
      return;
    }

    if (pv.html) {
      const box = document.createElement('div');
      box.className = 'pv-doc';
      // 内容是后端用 html.EscapeString 生成的结构化标签，不含脚本。
      box.innerHTML = pv.html ?? '';
      this.docHost.append(box);
      if (pv.kind === 'xlsx') this.setupXlsxEdit(pv);
      return;
    }

    const box = document.createElement('div');
    box.className = 'pv-note';
    const p = document.createElement('p');
    p.textContent = pv.note || '这个文件暂时无法预览。';
    box.append(p);
    this.docHost.append(box);
  }

  /**
   * Excel 编辑模式：每个单元格可改，停手 1 秒后自动写回。
   *
   * 只把改过的单元格发给后端，后端在原 xlsx 上定点替换——
   * 其余单元格的样式、公式、合并关系都不动。
   */
  private setupXlsxEdit(pv: Preview): void {
    this.xlsxEdits.clear();
    this.xlsxModTime = pv.modTime ?? 0;

    this.docHost.querySelectorAll<HTMLElement>('[data-ref]').forEach((cell) => {
      cell.contentEditable = 'true';
      cell.spellcheck = false;
      cell.classList.add('pv-edit');

      cell.addEventListener('input', () => {
        const sheet = cell.closest<HTMLElement>('[data-sheet]')?.dataset.sheet ?? '';
        const ref = cell.dataset.ref;
        if (!sheet || !ref) return;
        this.xlsxEdits.set(`${sheet}|${ref}`, { sheet, ref, value: cell.textContent ?? '' });
        this.setState('未保存');
        this.scheduleXlsxSave();
      });
      cell.addEventListener('keydown', (e) => {
        // 表格里 Enter 应该是"改完了"，换行没有意义。
        if (e.key === 'Enter') {
          e.preventDefault();
          cell.blur();
        }
      });
    });
  }

  private scheduleXlsxSave(): void {
    if (this.xlsxTimer) window.clearTimeout(this.xlsxTimer);
    this.xlsxTimer = window.setTimeout(() => {
      this.xlsxTimer = null;
      void this.saveXlsx();
    }, 1000);
  }

  /** 离开表格/关闭面板前把未落盘的单元格改动补写掉。 */
  private flushXlsx(): void {
    if (this.xlsxTimer) {
      window.clearTimeout(this.xlsxTimer);
      this.xlsxTimer = null;
    }
    if (this.xlsxEdits.size > 0) void this.saveXlsx();
  }

  private async saveXlsx(): Promise<void> {
    if (!this.previewPath || this.xlsxEdits.size === 0) return;
    const edits = [...this.xlsxEdits.values()];
    this.xlsxEdits.clear();
    this.setState('保存中…');
    try {
      const res = await this.hooks.onXlsxSave(this.previewPath, edits, this.xlsxModTime);
      this.xlsxModTime = res.modTime;
      this.setState('已保存 ' + new Date().toLocaleTimeString('zh-CN', { hour12: false }));
    } catch (err) {
      // 失败把改动放回队列，下一次输入或关闭时重试，不丢用户刚敲的字。
      for (const e of edits) this.xlsxEdits.set(`${e.sheet}|${e.ref}`, e);
      this.setState('保存失败');
      console.error('[goshell] 表格保存失败', err);
    }
  }

  /** 恢复上次拖出来的高度：面板位置是用户的习惯，不该每次重开都回到默认。 */
  private applySavedHeight(): void {    const stage = this.el.parentElement;
    const saved = Number(localStorage.getItem('goshell:editor-h') || 0);
    if (!stage || !saved) return;
    // 必须给终端留出空间：存下来的高度可能比当前窗口还高（换过窗口大小、
    // 或上次拖到了底），那时新建的终端会整块藏在内容后面。
    const max = Math.max(140, stage.clientHeight - 180);
    stage.style.setProperty('--editor-h', `${Math.min(saved, max)}px`);
  }

  private setExternal(on: boolean): void {
    const btn = this.el.querySelector<HTMLElement>('[data-ed="external"]');
    if (btn) btn.hidden = !on;
  }

  private revokeBlob(): void {
    if (!this.blobUrl) return;
    URL.revokeObjectURL(this.blobUrl);
    this.blobUrl = null;
  }

  /** base64 → 字节。atob 只处理 latin1，必须按 charCode 逐字节还原。 */
  private base64ToBytes(data: string): Uint8Array<ArrayBuffer> {
    const bin = atob(data);
    const buf = new ArrayBuffer(bin.length);
    const out = new Uint8Array(buf);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  /** 外部（终端联动）用：当前正在编辑的目录。 */
  private onInput(): void {
    if (!this.doc) return;
    this.inputSeq++;
    this.dirty = true;
    this.setState('未保存');
    this.scheduleHighlight();
    this.scheduleSave();
  }

  /** Markdown 模式的改动：和高亮模式共用同一套脏标记与自动保存。 */
  private onMdChange(): void {
    if (!this.doc) return;
    this.inputSeq++;
    this.dirty = true;
    this.setState('未保存');
    this.scheduleSave();
  }

  /** 大纲：只列 h1–h6，点击滚到对应块。 */
  private renderOutline(items: OutlineItem[]): void {
    if (this.mode !== 'md') return;
    this.outlineEl.hidden = items.length === 0;
    this.outlineEl.replaceChildren(
      ...items.map((it) => {
        const btn = document.createElement('button');
        btn.className = 'ol-item';
        btn.dataset.level = String(it.level);
        btn.style.paddingLeft = `${8 + (it.level - 1) * 11}px`;
        btn.textContent = it.text;
        btn.title = it.text;
        btn.addEventListener('click', () => this.md?.jumpTo(it.index));
        return btn;
      }),
    );
  }

  /** 当前编辑内容：两种模式各取各的。 */
  private currentText(): string {
    return this.mode === 'md' && this.md ? this.md.toMarkdown() : this.input.value;
  }

  private scheduleHighlight(): void {
    if (this.hlTimer) cancelAnimationFrame(this.hlTimer);
    this.hlTimer = requestAnimationFrame(() => {
      this.hlTimer = null;
      this.render(true);
    });
  }

  /** 重绘高亮层与行号。文本编辑本身完全由 textarea 负责。 */
  private render(light = false): void {
    const text = this.input.value;
    const lang = this.doc?.lang ?? 'plain';

    if (text.length > HL_LIMIT) {
      this.code.textContent = text; // 纯文本，丢掉颜色换流畅
    } else {
      this.code.innerHTML = highlight(text, lang) + '\n';
    }

    const lines = text.split('\n').length;
    if (light && this.gutter.childElementCount === lines) {
      this.syncScroll();
      return;
    }
    let g = '';
    for (let i = 1; i <= lines; i++) g += i + '\n';
    this.gutter.textContent = g;
    this.syncScroll();
  }

  /**
   * 让高亮层和行号跟着 textarea 滚动。
   *
   * 用 transform 而不是 scrollTop：pre 设了 overflow:hidden，
   * 直接改 scrollTop 在部分 WebKit 版本上不生效。
   */
  private syncScroll(): void {
    const x = this.input.scrollLeft;
    const y = this.input.scrollTop;
    this.code.style.transform = `translate(${-x}px, ${-y}px)`;
    this.gutter.style.transform = `translateY(${-y}px)`;
  }

  private scheduleSave(): void {
    if (this.saveTimer) window.clearTimeout(this.saveTimer);
    this.saveTimer = window.setTimeout(() => {
      this.saveTimer = null;
      void this.save(false);
    }, 1200);
  }
  private flushPendingSave(): void {
    if (this.saveTimer) {
      window.clearTimeout(this.saveTimer);
      this.saveTimer = null;
    }
    if (this.dirty && this.doc) void this.save(false);
  }

  private async save(force: boolean): Promise<void> {
    const doc = this.doc;
    if (!doc || this.saving) return;
    if (!force && !this.dirty) return;

    const seq = this.inputSeq;
    this.saving = true;
    this.setState('保存中…');
    let ok = false;
    try {
      const res = await this.hooks.onSave(doc.path, this.currentText(), doc.docId, doc.modTime, force);
      doc.modTime = res.modTime;
      doc.size = res.size;
      // 只在"保存发起后没有新输入"时才清脏标记；在途期间的输入保持 dirty，
      // 由下面统一排下一轮保存。
      this.dirty = seq !== this.inputSeq;
      this.conflict = false;
      this.setConflict(false);
      this.setState('已保存 ' + new Date().toLocaleTimeString('zh-CN', { hour12: false }));
      ok = true;
    } catch (err) {
      const msg = (err as Error).message ?? String(err);
      if (msg.includes('外部修改') || msg.includes('conflict')) {
        this.conflict = true;
        this.setConflict(true);
        this.setState('有冲突');
      } else {
        // 保存失败保留脏标记，下一次输入或关闭时会再试，不弹窗打断。
        this.setState('保存失败');
        console.error('[goshell] 保存失败', err);
      }
    } finally {
      this.saving = false;
      if (this.closing) {
        // 关闭在等这次保存：成功且期间又有输入就补一刀；失败或已干净就收尾。
        // 失败不再无限重试（与"保存失败不弹窗"的既有约定一致）。
        if (ok && this.dirty && this.doc) void this.save(false);
        else this.finishClose();
      } else if (ok && this.dirty && this.doc) {
        this.scheduleSave();
      }
    }
  }

  /**
   * 历史版本面板：列出最近 30 天的版本，可对比、可恢复。
   *
   * 恢复前先看一眼差异——"点了恢复结果回到三小时前"比"恢复没反应"更糟。
   * 恢复流程也修过一个真实缺陷：以前恢复后走 open()，而 open() 会先
   * flushPendingSave，把编辑器里的旧内容又写回磁盘、盖掉刚恢复的版本。
   * 现在恢复前主动落盘当前内容，再用 flush=false 重新载入。
   */
  private async openHistory(): Promise<void> {
    const path = this.doc?.path ?? this.previewPath;
    if (!path) return;
    const panel = this.el.querySelector<HTMLElement>('.ed-history')!;
    const list = panel.querySelector<HTMLUListElement>('.ed-history-list')!;
    const diffBox = panel.querySelector<HTMLElement>('.ed-history-diff')!;
    const diffBody = panel.querySelector<HTMLElement>('.ed-diff-body')!;
    panel.hidden = false;
    diffBox.hidden = true;
    list.replaceChildren(this.historyHint('读取中…'));

    let sessions: VersionSession[] = [];
    try {
      sessions = (await this.hooks.onHistory(path)).sessions ?? [];
    } catch (err) {
      list.replaceChildren(this.historyHint(`读取失败：${(err as Error).message}`));
      return;
    }
    if (sessions.length === 0) {
      list.replaceChildren(this.historyHint('还没有历史版本——打开或保存过这个文件才会产生。'));
      return;
    }

    const showDiff = async (e: VersionEntry): Promise<void> => {
      diffBox.hidden = false;
      diffBody.replaceChildren(this.historyHint('读取中…'));
      try {
        const res = await this.hooks.onHistoryRead(path, e.id);
        if (res.binary) {
          diffBody.replaceChildren(
            this.historyHint(`二进制文件（${formatSize(res.size)}），无法逐行对比；恢复前会自动快照当前版本。`),
          );
          return;
        }
        const before = String(res.content ?? '').split('\n');
        const after = this.currentText().split('\n');
        const rows = diffLines(before, after);
        if (!rows) {
          diffBody.replaceChildren(this.historyHint('内容过长，无法逐行对比；可以直接恢复，恢复前会快照当前版本。'));
          return;
        }
        diffBody.replaceChildren(...rows.map(renderDiffRow));
      } catch (err) {
        diffBody.replaceChildren(this.historyHint(`读取失败：${(err as Error).message}`));
      }
    };

    const restore = async (e: VersionEntry): Promise<void> => {
      if (!window.confirm('恢复这个版本？当前内容会先存为一版历史，可以再退回。')) return;
      try {
        // 先把编辑器里未保存的内容落盘：否则恢复完成后它可能被 flush 回去。
        if (this.doc && this.dirty) await this.save(false);
        if (this.doc && this.dirty) throw new Error('当前内容保存失败，已取消恢复');
        const res = await this.hooks.onRestore(path, e.id, this.doc?.modTime ?? this.previewModTime);
        panel.hidden = true;
        diffBox.hidden = true;
        // flush=false：恢复后不能再把旧内容写回磁盘。
        if (res.kind === 'text' && res.doc) this.open(res.doc, false);
        else if (res.preview) this.openPreview(res.preview);
      } catch (err) {
        this.setState(`恢复失败：${(err as Error).message}`);
      }
    };

    const rows: HTMLElement[] = [];
    for (const s of sessions) {
      const head = document.createElement('li');
      head.className = 'ed-history-session';
      const title = document.createElement('span');
      title.textContent = sessionLabel(s.start);
      const count = document.createElement('span');
      count.className = 'ed-history-size';
      count.textContent = `${s.entries.length} 版`;
      head.append(title, count);
      rows.push(head);

      // 组内新的在前，和整体顺序一致。
      for (const e of [...s.entries].reverse()) {
        rows.push(this.entryRow(e, showDiff, restore));
      }
    }
    list.replaceChildren(...rows);
  }

  /** 历史列表里的一行：时间 + 类型 + 大小 + 对比/恢复。 */
  private entryRow(
    e: VersionEntry,
    showDiff: (e: VersionEntry) => Promise<void>,
    restore: (e: VersionEntry) => Promise<void>,
  ): HTMLLIElement {
    const li = document.createElement('li');
    li.className = 'ed-history-item';

    const when = document.createElement('span');
    when.className = 'ed-history-time';
    when.textContent = new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false });

    const kind = document.createElement('span');
    kind.className = `ed-history-kind is-${e.kind}`;
    kind.textContent = e.kind === 'mark' ? '标记' : e.kind === 'anchor' ? '锚点' : '基线';

    const size = document.createElement('span');
    size.className = 'ed-history-size';
    size.textContent = formatSize(e.size);

    const diffBtn = document.createElement('button');
    diffBtn.className = 'ed-btn';
    diffBtn.textContent = '对比';
    diffBtn.addEventListener('click', () => void showDiff(e));

    const btn = document.createElement('button');
    btn.className = 'ed-btn';
    btn.textContent = '恢复';
    btn.addEventListener('click', async () => {
      btn.disabled = true;
      await restore(e);
      btn.disabled = false;
    });

    li.append(when, kind, size, diffBtn, btn);
    return li;
  }

  /** 立刻把当前内容记一版（不受会话/节流限制）。 */
  private async markVersion(): Promise<void> {
    const path = this.doc?.path ?? this.previewPath;
    if (!path) return;
    try {
      await this.hooks.onHistoryMark(path, this.doc ? this.currentText() : '');
      await this.openHistory();
    } catch (err) {
      this.setState(`标记失败：${(err as Error).message}`);
    }
  }

  private historyHint(text: string): HTMLLIElement {
    const li = document.createElement('li');
    li.className = 'ed-history-empty';
    li.textContent = text;
    return li;
  }

  private setConflict(on: boolean): void {
    const box = this.el.querySelector<HTMLElement>('.ed-conflict')!;
    const btn = this.el.querySelector<HTMLElement>('.ed-force')!;
    box.hidden = !on;
    btn.hidden = !on;
  }

  private setState(text: string): void {
    this.stateEl.textContent = text;
    this.stateEl.classList.toggle('is-dirty', this.dirty);
    this.stateEl.classList.toggle('is-error', this.conflict);
  }
}
