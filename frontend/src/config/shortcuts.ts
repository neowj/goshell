/**
 * 快捷键表。
 *
 * 这张表同时是三样东西：按键匹配规则、行为派发依据、设置页的说明文字。
 * 加一个快捷键 = 在 DEFAULTS 里加一条 + 在 app.ts 的 ACTIONS 里加一个处理函数，
 * 不需要再改事件监听或界面。
 *
 * 用户改过的组合键存在 localStorage（`goshell:shortcuts`），只覆盖 key/ctrl/shift，
 * 标签与动作仍以这里的定义为准——界面文字不会因为改键而漂移。
 */

export type ShortcutAction =
  | 'new-terminal'
  | 'goto-tab'
  | 'goto-tab-no'
  | 'next-tab'
  | 'split'
  | 'close-terminal'
  | 'open-connect'
  | 'open-settings'
  | 'open-file'
  | 'open-dir'
  | 'open-snippets'
  | 'multi-exec'
  | 'layout-menu';

export type Shortcut = {
  id: string;
  label: string;
  action: ShortcutAction;
  /** 与 KeyboardEvent.key 的小写值比对。 */
  key: string;
  /** 需要 Ctrl（macOS 上 Cmd 等价）。 */
  ctrl: boolean;
  /** 是否需要同时按住 Shift。 */
  shift: boolean;
  /** 设置页展示用，按顺序渲染成 kbd。 */
  display: string[];
  /**
   * 固定组合键：不提供「修改」入口。
   *
   * 用于"一组键对应同一件事"的情况（Ctrl+1…9 这种按编号选择），
   * 逐条可改既没法在表里表达，也会让设置页多出九行。
   */
  fixed?: boolean;
};

/** 可持久化的部分：只存组合键，不存标签与动作。 */
export type Binding = { key: string; ctrl: boolean; shift: boolean };

const STORAGE_KEY = 'goshell:shortcuts';

const DEFAULTS: Shortcut[] = [
  { id: 'new-terminal', label: '新建终端', action: 'new-terminal', key: 't', ctrl: true, shift: false, display: ['Ctrl', 'T'] },
  // 按编号直接跳：Ctrl+1 到第 1 个、Ctrl+5 到第 5 个，和 SecureCRT 一致。
  // 固定键、不可改：这是"一组键做同一件事"，逐条可改既没法在表里表达，
  // 也会让设置页多出九行。
  { id: 'goto-tab', label: '切换终端（按编号 1–9）', action: 'goto-tab', key: '1', ctrl: true, shift: false, display: ['Ctrl', '1', '…', '9'], fixed: true },
  // 超过九个标签时用这个：唤起输入框，输入几就跳第几个。
  { id: 'goto-tab-no', label: '切换终端（输入编号）', action: 'goto-tab-no', key: 'g', ctrl: true, shift: false, display: ['Ctrl', 'G'] },
  { id: 'next-tab', label: '下一个终端', action: 'next-tab', key: 'tab', ctrl: true, shift: false, display: ['Ctrl', 'Tab'] },
  { id: 'split', label: '分屏', action: 'split', key: 'd', ctrl: true, shift: true, display: ['Ctrl', 'Shift', 'D'] },
  { id: 'close-terminal', label: '关闭终端', action: 'close-terminal', key: 'w', ctrl: true, shift: false, display: ['Ctrl', 'W'] },
  { id: 'layout-menu', label: '布局菜单', action: 'layout-menu', key: 'd', ctrl: true, shift: false, display: ['Ctrl', 'D'] },
  { id: 'open-connect', label: '连接主机', action: 'open-connect', key: 'k', ctrl: true, shift: true, display: ['Ctrl', 'Shift', 'K'] },
  { id: 'open-settings', label: '打开设置', action: 'open-settings', key: ',', ctrl: true, shift: false, display: ['Ctrl', ','] },
  { id: 'open-file', label: '打开文件', action: 'open-file', key: 'e', ctrl: true, shift: false, display: ['Ctrl', 'E'] },
  { id: 'open-dir', label: '打开目录', action: 'open-dir', key: 'o', ctrl: true, shift: false, display: ['Ctrl', 'O'] },
  // Ctrl+Space 在 macOS 可能被输入法占用，所以另留一个 Ctrl+Shift+P 作等价入口。
  { id: 'open-snippets', label: '命令片段库', action: 'open-snippets', key: ' ', ctrl: true, shift: false, display: ['Ctrl', 'Space'] },
  { id: 'open-snippets-alt', label: '命令片段库（备用）', action: 'open-snippets', key: 'p', ctrl: true, shift: true, display: ['Ctrl', 'Shift', 'P'] },
  { id: 'multi-exec', label: '批量执行', action: 'multi-exec', key: 'm', ctrl: true, shift: true, display: ['Ctrl', 'Shift', 'M'] },
];

function loadOverrides(): Record<string, Binding> {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as Record<string, Binding>;
    const out: Record<string, Binding> = {};
    for (const [id, b] of Object.entries(parsed)) {
      // 只接受形状完整的项：localStorage 可能被手改成任何东西。
      if (b && typeof b.key === 'string' && typeof b.ctrl === 'boolean' && typeof b.shift === 'boolean') {
        out[id] = b;
      }
    }
    return out;
  } catch {
    return {};
  }
}

let overrides: Record<string, Binding> = loadOverrides();

/** 当前生效的快捷键表（默认值 + 用户覆盖）。 */
export function shortcutList(): Shortcut[] {
  return DEFAULTS.map((d) => {
    const o = overrides[d.id];
    if (!o) return d;
    return { ...d, key: o.key, ctrl: o.ctrl, shift: o.shift, display: keyParts(o) };
  });
}

export function isCustomized(id: string): boolean {
  return !!overrides[id];
}

export function anyCustomized(): boolean {
  return Object.keys(overrides).length > 0;
}

/**
 * 绑定一个组合键。冲突时拒绝并返回冲突项——
 * 静默让两个动作抢同一个键，用户会以为是"某个功能时好时坏"。
 */
export function bindShortcut(id: string, b: Binding): { ok: boolean; conflict?: string } {
  // Ctrl+1…9 被"按编号切换终端"整体占用：绑到这些键上不会生效
  // （matchShortcut 先命中按编号那条），所以在绑定阶段就拒绝，
  // 而不是让用户改完发现"按了没反应"。
  if (id !== 'goto-tab' && b.ctrl && !b.shift && /^[1-9]$/.test(b.key)) {
    return { ok: false, conflict: '切换终端（按编号 1–9）' };
  }

  const clash = shortcutList().find(
    (s) => s.id !== id && s.key === b.key && s.ctrl === b.ctrl && s.shift === b.shift,
  );
  if (clash) return { ok: false, conflict: clash.label };

  overrides[id] = b;
  persist();
  return { ok: true };
}

export function resetShortcut(id: string): void {
  delete overrides[id];
  persist();
}

export function resetAllShortcuts(): void {
  overrides = {};
  persist();
}

function persist(): void {
  try {
    // 没有覆盖项时直接删掉这条记录：留一个 "{}" 会让"是否自定义过"的判断失真。
    if (Object.keys(overrides).length === 0) localStorage.removeItem(STORAGE_KEY);
    else localStorage.setItem(STORAGE_KEY, JSON.stringify(overrides));
  } catch {
    // 存不进去只影响"下次启动还记得"，当前会话仍然生效，不值得打断用户。
  }
}

/** 把组合键渲染成 kbd 文本。 */
export function keyParts(b: Binding): string[] {
  const parts: string[] = [];
  if (b.ctrl) parts.push('Ctrl');
  if (b.shift) parts.push('Shift');
  parts.push(keyName(b.key));
  return parts;
}

function keyName(key: string): string {
  switch (key) {
    case ' ':
    case 'space':
      return 'Space';
    case 'tab':
      return 'Tab';
    case 'escape':
      return 'Esc';
    case 'enter':
      return 'Enter';
    case 'arrowup':
      return '↑';
    case 'arrowdown':
      return '↓';
    case 'arrowleft':
      return '←';
    case 'arrowright':
      return '→';
    default:
      return key.length === 1 ? key.toUpperCase() : key;
  }
}

/** 在表里找匹配的快捷键；找不到返回 undefined。 */
export function matchShortcut(e: KeyboardEvent, modPressed: boolean): Shortcut | undefined {
  const key = e.key.toLowerCase();

  // Ctrl+1…9：按编号直接跳到第 N 个终端（SecureCRT / 浏览器的习惯）。
  // 单独判一位数字，而不是在表里写九条：一行就够，也不必让用户逐条改。
  // 注意 Ctrl+Shift+1 之类的组合不算，留给终端自己处理。
  if (modPressed && !e.shiftKey && /^[1-9]$/.test(key)) {
    return shortcutList().find((s) => s.action === 'goto-tab');
  }

  return shortcutList().find(
    (s) => s.key === key && s.ctrl === modPressed && s.shift === e.shiftKey,
  );
}
