import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { Unicode11Addon } from '@xterm/addon-unicode11';
import '@xterm/xterm/css/xterm.css';

export type TermOptions = {
  fontSize: number;
  fontFamily: string;
  cursorStyle: 'block' | 'bar' | 'underline';
  cursorBlink: boolean;
  onInput: (bytes: Uint8Array) => void;
  onResize: (cols: number, rows: number) => void;
};

/** 深色玻璃主题：背景透明，让底下的星空透出来。 */
const THEME = {
  background: 'rgba(0,0,0,0)',
  foreground: '#e6ecff',
  cursor: '#ffffff',
  cursorAccent: '#0b1020',
  selectionBackground: 'rgba(97, 140, 255, 0.35)',
  black: '#0b1020',
  red: '#ff6b81',
  green: '#7ee787',
  yellow: '#f7c873',
  blue: '#6ea8fe',
  magenta: '#c792ea',
  cyan: '#7fd4e0',
  white: '#dfe7ff',
  brightBlack: '#5a6a8c',
  brightRed: '#ff8fa0',
  brightGreen: '#a6f0ac',
  brightYellow: '#ffd99a',
  brightBlue: '#9bc2ff',
  brightMagenta: '#dcb0f5',
  brightCyan: '#a4e6ef',
  brightWhite: '#ffffff',
};

/**
 * 一个终端视图：xterm 实例 + 自适应尺寸 + 输入输出胶水。
 * 只管渲染与事件，不认识后端会话。
 */
export class TermView {
  readonly term: Terminal;
  readonly host: HTMLDivElement;
  private fitAddon: FitAddon;
  private opts: TermOptions;
  private ro: ResizeObserver | null = null;
  private fitTimer: number | null = null;
  private disposed = false;
  private isOpen = false;

  constructor(opts: TermOptions) {
    this.opts = opts;
    this.host = document.createElement('div');
    this.host.className = 'term-host';

    this.term = new Terminal({
      // unicode11 插件走的是 proposed API，必须显式开启。
      allowProposedApi: true,
      allowTransparency: true,
      theme: THEME,
      fontFamily: opts.fontFamily,
      fontSize: opts.fontSize,
      lineHeight: 1.28,
      letterSpacing: 0.2,
      cursorStyle: opts.cursorStyle,
      cursorBlink: opts.cursorBlink,
      scrollback: 10000,
      macOptionIsMeta: true,
      convertEol: false,
      drawBoldTextInBrightColors: true,
      fontWeight: '400',
      fontWeightBold: '600',
    });

    this.fitAddon = new FitAddon();
    this.term.loadAddon(this.fitAddon);

    this.term.onData((data) => {
      this.opts.onInput(new TextEncoder().encode(data));
    });
    this.term.onBinary((data) => {
      const bytes = new Uint8Array(data.length);
      for (let i = 0; i < data.length; i++) bytes[i] = data.charCodeAt(i) & 0xff;
      this.opts.onInput(bytes);
    });
    this.term.onResize(({ cols, rows }) => {
      this.opts.onResize(cols, rows);
    });
  }

  /** 挂载到容器后才能量出真实尺寸，所以 open 放在这里而不是构造函数。 */
  mount(parent: HTMLElement): void {
    // 一个 pane 只容纳一个终端。切换标签时必须把上一个摘干净，
    // 否则多个 .term-host 会被 flex 横向摊开，看起来像莫名分屏了。
    for (const el of Array.from(parent.children)) {
      if (el !== this.host && el.classList.contains('term-host')) el.remove();
    }

    if (this.isOpen) {
      // 分屏切换时只是把已有 DOM 换个父节点，重建会丢掉缓冲区。
      if (this.host.parentElement !== parent) parent.appendChild(this.host);
      this.scheduleFit();
      return;
    }
    parent.appendChild(this.host);
    this.term.open(this.host);
    this.isOpen = true;

    // Unicode 11 宽度表：中文字符、emoji 的列宽按 East Asian Width 计算，
    // 否则 ls、vim、htop 这类按列对齐的输出会错位。
    const unicode11 = new Unicode11Addon();
    this.term.loadAddon(unicode11);
    this.term.unicode.activeVersion = '11';

    this.ro = new ResizeObserver(() => this.scheduleFit());
    this.ro.observe(this.host);
    this.scheduleFit();
  }

  scheduleFit(): void {
    if (this.fitTimer !== null) cancelAnimationFrame(this.fitTimer);
    this.fitTimer = requestAnimationFrame(() => {
      this.fitTimer = null;
      if (this.disposed) return;
      if (this.host.clientWidth === 0 || this.host.clientHeight === 0) return;
      try {
        this.fitAddon.fit();
      } catch {
        /* 容器正在重建时 fit 可能抛错，忽略即可 */
      }
    });
  }

  write(bytes: Uint8Array): void {
    this.term.write(bytes);
  }

  writeText(text: string): void {
    this.term.write(text);
  }

  /**
   * 清空屏幕与回滚缓冲，但保留终端实例。
   *
   * 重连复用同一个视图：xterm 一旦 dispose 就要重新 open、重新量尺寸、
   * 重新装载 unicode 插件，既慢又会丢掉分屏位置。reset 只清内容。
   */
  reset(): void {
    this.term.reset();
  }

  focus(): void {
    this.term.focus();
  }

  applyOptions(patch: Partial<TermOptions>): void {
    this.opts = { ...this.opts, ...patch };
    if (patch.fontSize) this.term.options.fontSize = patch.fontSize;
    if (patch.fontFamily) this.term.options.fontFamily = patch.fontFamily;
    if (patch.cursorStyle) this.term.options.cursorStyle = patch.cursorStyle;
    if (patch.cursorBlink !== undefined) this.term.options.cursorBlink = patch.cursorBlink;
    this.scheduleFit();
  }

  get cols(): number {
    return this.term.cols;
  }

  get rows(): number {
    return this.term.rows;
  }

  /** 读出当前屏幕文本。自检和将来做"复制全部"时用得上。 */
  readBuffer(): string {
    const buf = this.term.buffer.active;
    const lines: string[] = [];
    for (let i = 0; i < buf.length; i++) {
      const line = buf.getLine(i);
      if (line) lines.push(line.translateToString(true));
    }
    return lines.join('\n');
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.ro?.disconnect();
    try {
      this.term.dispose();
    } catch {
      // 已经销毁过就忽略，重复 dispose 不该打断调用方的清理流程。
    }
    this.host.remove();
  }
}
