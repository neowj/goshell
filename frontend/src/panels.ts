import { app, type Profile, type Settings } from './app';
import { initSftpPanel, onSftpProgress } from './sftp';
import { WALLPAPERS, isCustomWallpaper } from './config/wallpapers';
import {
  anyCustomized,
  bindShortcut,
  isCustomized,
  resetAllShortcuts,
  shortcutList,
} from './config/shortcuts';

const $ = <T extends HTMLElement = HTMLElement>(sel: string): T =>
  document.querySelector(sel) as T;

type SettingsTab = 'personal' | 'terminal' | 'about';

/** 强调色候选。第一个是默认值，恢复默认会回来。 */
const ACCENTS = ['#4f7cff', '#8b5cf6', '#14b8a6', '#f59e0b', '#ef4444'];

let closeAll = () => {};

export function initPanels(): void {
  const connect = $<HTMLElement>('#drawer-connect');
  const settings = $<HTMLElement>('#drawer-settings');
  const otpPanel = $<HTMLElement>('#drawer-otp');
  const scrim = $<HTMLElement>('#scrim');

  const sftpPanel = $<HTMLElement>('#drawer-sftp');

  closeAll = () => {
    connect.hidden = true;
    settings.hidden = true;
    otpPanel.hidden = true;
    sftpPanel.hidden = true;
    scrim.hidden = true;
    stopOtpClock();
  };
  document.addEventListener('goshell:close-drawers', () => closeAll());

  const openConnect = () => {
    closeAll();
    connect.hidden = false;
    scrim.hidden = false;
    void app.loadProfilesPublic();
    // 用户可能在别处刚加了新私钥，每次打开都重扫一遍。
    reloadKeys();
  };

  const openSettings = (tab: SettingsTab = 'personal') => {
    closeAll();
    settings.hidden = false;
    scrim.hidden = false;
    selectTab(tab);
    renderWallpapers();
    renderAccents();
    syncSettings(app.settings);
  };

  const selectTab = (tab: SettingsTab) => {
    settings.querySelectorAll<HTMLElement>('.dtab').forEach((b) => {
      b.classList.toggle('is-active', b.dataset.stab === tab);
    });
    settings.querySelectorAll<HTMLElement>('.pane-body').forEach((p) => {
      p.hidden = p.dataset.spane !== tab;
    });
  };

  settings.querySelectorAll<HTMLElement>('.dtab').forEach((btn) => {
    btn.addEventListener('click', () => selectTab(btn.dataset.stab as SettingsTab));
  });

  document.querySelectorAll<HTMLElement>('[data-close]').forEach((btn) => {
    btn.addEventListener('click', closeAll);
  });
  scrim.addEventListener('click', closeAll);
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeAll();
  });

  const openOtp = () => {
    closeAll();
    otpPanel.hidden = false;
    scrim.hidden = false;
    void loadOtp();
    startOtpClock();
  };

  $<HTMLElement>('#btn-settings').addEventListener('click', () => openSettings('personal'));
  $<HTMLElement>('#btn-otp').addEventListener('click', openOtp);
  initOtpForm();
  $<HTMLElement>('#btn-sessions').addEventListener('click', openConnect);
  // 新建终端只在标题栏一个入口（app.ts 绑定 btn-new）。
  // 左栏不再有按钮，这里也不能再绑一次——绑两次会让一次点击开出两个终端。

  document.addEventListener('goshell:open-connect', openConnect);
  document.addEventListener('goshell:open-settings', (e) => {
    openSettings(((e as CustomEvent).detail as SettingsTab) || 'personal');
  });

  initSftpPanel();
  // SFTP 进度事件：后端 200ms 节流推送全量任务列表。
  app.rpc.on('sftp.progress', (tasks) => onSftpProgress(tasks as any));

  initConnectForm();
  initHostList();
  initPersonal();
  initTerminal();
  initShortcutReset();
  renderShortcutTable();

  document.addEventListener('goshell:settings', (e) => {
    const s = (e as CustomEvent).detail as Settings;
    syncSettings(s);
    renderWallpapers();
    renderAccents();
  });
  document.addEventListener('goshell:profiles', (e) => {
    renderHosts((e as CustomEvent).detail as Profile[]);
  });
}

// ------------------------------------------------------------------ 连接

/** 本机 ~/.ssh 下识别到的私钥，来自后端 ssh.keys。 */
type LocalKey = {
  path: string;
  name: string;
  type?: string;
  fingerprint?: string;
  encrypted: boolean;
  insecure: boolean;
};

/** 抽屉每次打开时重新扫描一遍（用户可能刚往 ~/.ssh 里放了新密钥）。 */
let reloadKeys: () => void = () => {};

/**
 * 本次连接是否使用密码库里已保存的密码（表单里不填）。
 * 点已保存的主机时置位；用户改了密码框或换了认证方式就作废。
 */
let useSavedPassword = false;

function initConnectForm(): void {
  const authGroup = $<HTMLElement>('#f-auth');
  const errBox = $<HTMLElement>('#connect-err');
  // 默认"自动"：与直接敲 ssh host 的行为一致，不用每台机器都填密码。
  let authType = 'auto';
  let keys: LocalKey[] = [];

  const syncAuthPanels = () => {
    authGroup.querySelectorAll<HTMLElement>('button').forEach((b) => {
      b.classList.toggle('is-active', b.dataset.auth === authType);
    });
    document.querySelectorAll<HTMLElement>('[data-auth-panel]').forEach((p) => {
      p.hidden = p.dataset.authPanel !== authType;
    });
  };

  authGroup.querySelectorAll<HTMLElement>('button').forEach((btn) => {
    btn.addEventListener('click', () => {
      authType = btn.dataset.auth!;
      useSavedPassword = false;
      syncAuthPanels();
    });
  });
  syncAuthPanels();

  /** 一个私钥胶囊。可点的那种点一下就填进路径框并切到"私钥"页。 */
  const keyChip = (k: LocalKey, interactive: boolean): HTMLElement => {
    const el = document.createElement(interactive ? 'button' : 'span');
    el.className = 'key-chip';
    if (interactive) (el as HTMLButtonElement).type = 'button';
    el.classList.toggle('is-encrypted', k.encrypted);
    el.title =
      k.path +
      (k.encrypted ? '\n已加密，需要口令' : '') +
      (k.insecure ? '\n权限过宽（组或其他用户可读），OpenSSH 会拒绝；建议 chmod 600' : '');

    const name = document.createElement('b');
    name.textContent = k.name;
    const meta = document.createElement('span');
    // 加密状态由胶囊的 ::after 统一标，这里只说类型和权限问题。
    meta.textContent = [k.type || '私钥', k.insecure ? '权限过宽' : ''].filter(Boolean).join(' · ');
    el.append(name, meta);

    if (interactive) {
      el.addEventListener('click', () => {
        $<HTMLInputElement>('#f-keypath').value = k.path;
        authType = 'key';
        syncAuthPanels();
        if (k.encrypted) $<HTMLInputElement>('#f-keypass').focus();
      });
    }
    return el;
  };

  const renderKeys = () => {
    const forKeyPanel = document.getElementById('key-hints');
    const forAutoPanel = document.getElementById('key-hints-auto');

    const empty = (text: string) => {
      const p = document.createElement('p');
      p.className = 'hint-inline';
      p.textContent = text;
      return p;
    };

    if (forKeyPanel) {
      forKeyPanel.replaceChildren(
        ...(keys.length
          ? keys.map((k) => keyChip(k, true))
          : [empty('~/.ssh 下没有识别到私钥，请手动填写路径')]),
      );
    }
    if (forAutoPanel) {
      forAutoPanel.replaceChildren(
        ...(keys.length
          ? keys.map((k) => keyChip(k, false))
          : [empty('~/.ssh 下没有识别到私钥；将只尝试 ssh-agent')]),
      );
    }
  };

  const loadKeys = async () => {
    try {
      keys = (await app.rpc.call('ssh.keys')) as LocalKey[];
    } catch {
      keys = [];
    }
    renderKeys();
  };
  reloadKeys = () => void loadKeys();
  void loadKeys();

  const showErr = (msg: string) => {
    errBox.textContent = msg;
    errBox.hidden = false;
  };

  const collect = () => ({
    host: $<HTMLInputElement>('#f-host').value.trim(),
    group: $<HTMLInputElement>('#f-group').value.trim(),
    port: Number($<HTMLInputElement>('#f-port').value.trim() || 22),
    user: $<HTMLInputElement>('#f-user').value.trim(),
    authType,
    password: $<HTMLInputElement>('#f-password').value,
    savePassword: $<HTMLInputElement>('#f-remember').checked,
    keyPath: $<HTMLInputElement>('#f-keypath').value.trim(),
    keyPassphrase: $<HTMLInputElement>('#f-keypass').value,
  });

  $<HTMLElement>('#btn-connect').addEventListener('click', async () => {
    const form = collect();
    errBox.hidden = true;

    if (!form.host) return showErr('请填写主机地址');
    if (!form.user) return showErr('请填写用户名');
    if (!Number.isInteger(form.port) || form.port < 1 || form.port > 65535) {
      return showErr('端口必须是 1 到 65535 之间的整数');
    }
    if (form.authType === 'password' && !form.password && !useSavedPassword) {
      return showErr('请填写密码');
    }
    if (form.authType === 'key' && !form.keyPath) return showErr('请填写私钥路径');
    // 自动模式不校验凭据：让后端去 ~/.ssh 和 agent 里找，找不到会给出明确错误。

    const btn = $<HTMLButtonElement>('#btn-connect');
    btn.disabled = true;
    btn.textContent = '连接中…';
    try {
      await app.connectSsh(form);
      $<HTMLInputElement>('#f-password').value = '';
      useSavedPassword = false;
      closeAll();
    } catch (err) {
      showErr((err as Error).message);
    } finally {
      btn.disabled = false;
      btn.textContent = '连接';
    }
  });

  $<HTMLElement>('#btn-save-host').addEventListener('click', async () => {
    const form = collect();
    if (!form.host || !form.user) return showErr('先填好主机和用户名再保存');
    await app.rpc.call('profile.save', {
      name: `${form.user}@${form.host}`,
      host: form.host,
      port: form.port,
      user: form.user,
      authType: form.authType,
      keyPath: form.authType === 'key' ? form.keyPath : '',
      group: form.group,
      // 只有用户真的填了密码才存；留空表示"沿用已保存的那一份"。
      password: form.authType === 'password' ? form.password : '',
      savePassword: form.authType === 'password' && form.savePassword,
    });
    await app.loadProfilesPublic();
    errBox.hidden = true;
  });

  // 用户一动密码框，就说明这次要用自己填的，不再走"库里那份"。
  $<HTMLInputElement>('#f-password').addEventListener('input', () => {
    useSavedPassword = false;
  });

  ['#f-host', '#f-port', '#f-user', '#f-password', '#f-keypath', '#f-keypass', '#f-group'].forEach((sel) => {
    $(sel).addEventListener('keydown', (e) => {
      if ((e as KeyboardEvent).key === 'Enter') $<HTMLElement>('#btn-connect').click();
    });
  });
}

function initHostList(): void {
  const list = $<HTMLElement>('#host-list');

  list.addEventListener('click', async (e) => {
    const del = (e.target as HTMLElement).closest('.host-del') as HTMLElement | null;
    if (del) {
      e.stopPropagation();
      await app.rpc.call('profile.delete', { id: del.dataset.id });
      await app.loadProfilesPublic();
      return;
    }

    const item = (e.target as HTMLElement).closest('.host-item') as HTMLElement | null;
    if (!item) return;

    const profile = app.profiles.find((p) => p.id === item.dataset.id);
    if (!profile) return;

    $<HTMLInputElement>('#f-host').value = profile.host;
    $<HTMLInputElement>('#f-port').value = String(profile.port || 22);
    $<HTMLInputElement>('#f-user').value = profile.user;
    if (profile.keyPath) $<HTMLInputElement>('#f-keypath').value = profile.keyPath;
    $<HTMLInputElement>('#f-group').value = profile.group ?? '';

    $<HTMLElement>('#f-auth')
      .querySelectorAll<HTMLElement>('button')
      .forEach((b) => {
        if (b.dataset.auth === profile.authType) b.click();
      });

    if (profile.authType === 'password') {
      // 密码库里存过这份密码：直接连，不用再让用户输一遍。
      // 没存过才把光标落到密码框，让用户补一次。
      if (profile.hasPassword) {
        $<HTMLInputElement>('#f-password').value = '';
        useSavedPassword = true;
        $<HTMLButtonElement>('#btn-connect').click();
      } else {
        $<HTMLInputElement>('#f-password').focus();
      }
      return;
    }
    $<HTMLButtonElement>('#btn-connect').click();
  });
}

function renderHosts(profiles: Profile[]): void {
  const list = $<HTMLElement>('#host-list');
  renderGroupOptions(profiles);

  if (!profiles.length) {
    list.innerHTML = '<li class="empty">还没有保存的主机</li>';
    return;
  }

  // 按分组聚合，没填分组的归到「未分组」。不额外排序，保持添加顺序。
  const groups = new Map<string, Profile[]>();
  for (const p of profiles) {
    const name = (p.group ?? '').trim() || '未分组';
    const bucket = groups.get(name);
    if (bucket) bucket.push(p);
    else groups.set(name, [p]);
  }

  // 未分组永远排最后，用户自定义的组按创建顺序在前。
  const ordered = [...groups.entries()].sort((a, b) => {
    const ua = a[0] === '未分组' ? 1 : 0;
    const ub = b[0] === '未分组' ? 1 : 0;
    return ua - ub;
  });

  const nodes: HTMLElement[] = [];
  for (const [name, items] of ordered) {
    const head = document.createElement('li');
    head.className = 'host-group';
    head.textContent = `${name} · ${items.length}`;
    nodes.push(head, ...items.map(renderHostItem));
  }
  list.replaceChildren(...nodes);
}

function renderHostItem(p: Profile): HTMLElement {
  const li = document.createElement('li');
  li.className = 'host-item';
  li.dataset.id = p.id;

  const main = document.createElement('div');
  main.className = 'host-main';
  const name = document.createElement('div');
  name.className = 'host-name';
  name.textContent = p.name || `${p.user}@${p.host}`;
  const meta = document.createElement('div');
  meta.className = 'host-meta';
  meta.textContent = `${p.user}@${p.host}:${p.port} · ${authLabel(p.authType)}`;
  main.append(name, meta);

  const del = document.createElement('button');
  del.className = 'host-del';
  del.title = '删除';
  del.dataset.id = p.id;
  del.innerHTML =
    '<svg viewBox="0 0 12 12" stroke="currentColor" stroke-width="1.2" fill="none"><path d="M2.5 3.5h7M5 3.5V2.5h2v1M3.5 3.5l.5 6h4l.5-6"/></svg>';

  li.append(main, del);
  return li;
}

/** 已有分组的名字喂给输入框的候选列表。 */
function renderGroupOptions(profiles: Profile[]): void {
  const dl = document.getElementById('group-options');
  if (!dl) return;
  const names = [...new Set(profiles.map((p) => (p.group ?? '').trim()).filter(Boolean))];
  dl.replaceChildren(
    ...names.map((n) => {
      const o = document.createElement('option');
      o.value = n;
      return o;
    }),
  );
}

function authLabel(auth: string): string {
  return auth === 'key' ? '私钥' : auth === 'agent' ? 'ssh-agent' : auth === 'auto' ? '自动' : '密码';
}

// ------------------------------------------------------------------ 个性化

function initPersonal(): void {
  $<HTMLElement>('#btn-pick-wallpaper').addEventListener('click', () => void pickWallpaper());

  $<HTMLInputElement>('#f-opacity').addEventListener('input', (e) => {
    const pct = Number((e.target as HTMLInputElement).value);
    $('#v-opacity').textContent = `${pct}%`;
    void app.saveSettings({ opacity: pct / 100 });
  });

  $<HTMLInputElement>('#f-blur').addEventListener('input', (e) => {
    const v = Number((e.target as HTMLInputElement).value);
    $('#v-blur').textContent = `${v}px`;
    void app.saveSettings({ blur: v });
  });

  $<HTMLElement>('#btn-reset').addEventListener('click', async () => {
    await app.resetSettings();
  });
}

function renderWallpapers(): void {
  const grid = document.getElementById('wall-grid');
  if (!grid) return;

  const current = app.settings.background;
  const items: Array<{
    id: string;
    name: string;
    image: string;
    scale?: number;
    position?: string;
    filter?: string;
  }> = [];

  for (const w of WALLPAPERS) {
    items.push({
      id: w.id,
      name: w.name,
      image: w.src ? `url("${w.src}")` : (w.color ?? 'none'),
      scale: w.scale,
      position: w.position,
      filter: w.filter,
    });
  }

  // 自定义壁纸不占格子，否则项数会随选择在 9/10 之间跳。
  const hint = document.getElementById('wall-custom-hint');
  if (hint) {
    if (isCustomWallpaper(current)) {
      hint.hidden = false;
      hint.textContent = '当前使用自定义壁纸（点上方按钮可更换）';
    } else {
      hint.hidden = true;
    }
  }

  grid.replaceChildren(
    ...items.map((item) => {
      const b = document.createElement('button');
      b.className = 'bg-swatch';
      b.title = item.name;
      b.classList.toggle('is-active', item.id === current);

      // 缩略图和真实背景用同一套裁切/色调参数，所见即所得。
      const layer = document.createElement('i');
      layer.style.backgroundImage = item.image;
      layer.style.backgroundSize = item.scale ? `${Math.round(item.scale * 100)}%` : 'cover';
      layer.style.backgroundPosition = item.position ?? 'center';
      if (item.filter) layer.style.filter = item.filter;

      const label = document.createElement('span');
      label.textContent = item.name;

      b.append(layer, label);
      b.addEventListener('click', () => void app.saveSettings({ background: item.id }));
      return b;
    }),
  );
}

function renderAccents(): void {
  const row = document.getElementById('accent-row');
  if (!row) return;
  row.replaceChildren(
    ...ACCENTS.map((color) => {
      const b = document.createElement('button');
      b.className = 'accent-dot';
      b.style.background = color;
      b.title = color;
      b.classList.toggle('is-active', color.toLowerCase() === app.settings.accent.toLowerCase());
      b.addEventListener('click', () => void app.saveSettings({ accent: color }));
      return b;
    }),
  );
}

/**
 * 选图并保存。
 *
 * 图片以 base64 走 Stream 通道上行，落盘后由 asset server 用 GET 提供 ——
 * 上传不能用 fetch POST（wails:// 的 scheme handler 拿不到 body），
 * 显示则必须走 GET（CSS url() 没法引用 RPC 返回值）。
 */
async function pickWallpaper(): Promise<void> {
  // 错误要写在用户当前能看见的地方：设置抽屉里的提示行，
  // 而不是连接抽屉的 #connect-err —— 那个元素此时是隐藏的。
  const hint = document.getElementById('wall-custom-hint');
  try {
    const file = await pickFile();
    if (!file) return;

    // 走 Stream 通道而不是 fetch POST：wails:// 由自定义 scheme 承担，
    // WebKit 不会把 POST body 交给它，后端只能收到空请求。
    const bytes = new Uint8Array(await file.arrayBuffer());
    const data = toBase64(bytes);
    const saved = (await app.rpc.call('wallpaper.save', {
      mime: file.type || 'image/jpeg',
      data,
    })) as { value: string };
    await app.saveSettings({ background: saved.value });
    if (hint) hint.hidden = true;
  } catch (e) {
    if (hint) {
      hint.textContent = `换壁纸失败：${(e as Error).message}`;
      hint.hidden = false;
    }
  }
}

/** 分块拼接再编码，避免 String.fromCharCode(...) 在大数组上爆栈。 */
function toBase64(bytes: Uint8Array): string {
  const chunk = 0x8000;
  let raw = '';
  for (let i = 0; i < bytes.length; i += chunk) {
    raw += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(raw);
}

function pickFile(): Promise<File | null> {
  return new Promise((resolve) => {
    const input = document.createElement('input');
    input.type = 'file';
    input.accept = 'image/png,image/jpeg,image/webp,image/gif';
    // 不脱离文档、也不能 display:none：WKWebView 只对渲染树里的 file input 弹系统面板。
    input.style.position = 'fixed';
    input.style.left = '-9999px';
    input.style.width = '1px';
    input.style.height = '1px';

    const finish = (file: File | null) => {
      input.remove();
      resolve(file);
    };

    input.addEventListener('change', () => finish(input.files?.[0] ?? null));
    // 用户取消时 change 不触发，靠 cancel 收尾，否则这个 input 会一直留在 body 里。
    input.addEventListener('cancel', () => finish(null));

    document.body.appendChild(input);
    input.click();
  });
}

// ------------------------------------------------------------------ 终端

function initTerminal(): void {
  $<HTMLInputElement>('#f-font').addEventListener('input', (e) => {
    const v = Number((e.target as HTMLInputElement).value);
    $('#v-font').textContent = `${v}px`;
    void app.saveSettings({ fontSize: v });
  });

  $<HTMLInputElement>('#f-fontfamily').addEventListener('change', (e) => {
    void app.saveSettings({ fontFamily: (e.target as HTMLInputElement).value.trim() });
  });

  $<HTMLElement>('#f-cursor')
    .querySelectorAll<HTMLElement>('button')
    .forEach((btn) => {
      btn.addEventListener('click', () => {
        void app.saveSettings({ cursorStyle: btn.dataset.cursor as Settings['cursorStyle'] });
      });
    });

  $<HTMLInputElement>('#f-blink').addEventListener('change', (e) => {
    void app.saveSettings({ cursorBlink: (e.target as HTMLInputElement).checked });
  });

  $<HTMLInputElement>('#f-shell').addEventListener('change', (e) => {
    void app.saveSettings({ shell: (e.target as HTMLInputElement).value.trim() });
  });
}

/** 快捷键表由配置渲染，界面里不写死任何一条。 */
function renderShortcutTable(): void {
  const tbody = document.getElementById('keys-body');
  if (!tbody) return;

  tbody.replaceChildren(
    ...shortcutList().map((sc) => {
      const tr = document.createElement('tr');

      const label = document.createElement('td');
      label.textContent = sc.label;

      const keys = document.createElement('td');
      for (const k of sc.display) {
        const kbd = document.createElement('kbd');
        kbd.textContent = k;
        keys.append(kbd);
      }
      if (isCustomized(sc.id)) {
        const tag = document.createElement('span');
        tag.className = 'keys-tag';
        tag.textContent = '已改';
        keys.append(tag);
      }

      const act = document.createElement('td');
      act.className = 'keys-act';
      if (!sc.fixed) {
        // 固定键（Ctrl+数字 这种"一组键做同一件事"）不给修改入口：
        // 逐条可改既没法在表里表达，也只会让人以为能改。
        const edit = document.createElement('button');
        edit.className = 'keys-edit';
        edit.textContent = '修改';
        edit.addEventListener('click', () => captureBinding(sc.id, edit));
        act.append(edit);
      }

      tr.append(label, keys, act);
      return tr;
    }),
  );

  const reset = document.getElementById('keys-reset');
  if (reset) reset.hidden = !anyCustomized();
}

/**
 * 进入"按键捕获"状态：下一次 keydown 就是新组合键。
 *
 * 只接受带 Ctrl/Cmd 的组合：没有修饰键的话，字母键会抢走终端里的正常输入，
 * 这类"改完终端就不能打字"的坑必须在入口就堵住。
 */
function captureBinding(id: string, btn: HTMLButtonElement): void {
  if (btn.dataset.capturing === '1') return;

  const original = btn.textContent ?? '修改';
  btn.dataset.capturing = '1';
  btn.textContent = '按下组合键…';
  btn.classList.add('is-capturing');

  const cleanup = () => {
    btn.textContent = original;
    btn.classList.remove('is-capturing');
    delete btn.dataset.capturing;
    document.removeEventListener('keydown', onKey, true);
  };

  const onKey = (e: KeyboardEvent) => {
    e.preventDefault();
    e.stopPropagation();

    if (e.key === 'Escape') {
      cleanup();
      return;
    }
    // 单按修饰键不算一个组合，等真正的键。
    if (['Control', 'Meta', 'Shift', 'Alt'].includes(e.key)) return;

    if (!e.ctrlKey && !e.metaKey) {
      btn.textContent = '需要 Ctrl';
      window.setTimeout(() => {
        if (btn.dataset.capturing === '1') btn.textContent = '按下组合键…';
      }, 900);
      return;
    }

    const binding = { key: e.key.toLowerCase(), ctrl: true, shift: e.shiftKey };
    const res = bindShortcut(id, binding);
    cleanup();

    if (!res.ok) {
      btn.textContent = '冲突';
      btn.title = `与「${res.conflict}」冲突`;
      window.setTimeout(() => {
        btn.textContent = original;
        btn.title = '';
      }, 1200);
      return;
    }
    renderShortcutTable();
  };

  document.addEventListener('keydown', onKey, true);
}

/** 恢复默认：所有自定义一次性清掉，并把表格重画。 */
function initShortcutReset(): void {
  document.getElementById('keys-reset')?.addEventListener('click', () => {
    resetAllShortcuts();
    renderShortcutTable();
  });
}

// ------------------------------------------------------------------ 同步

export function syncSettings(s: Settings): void {
  const opacity = document.querySelector<HTMLInputElement>('#f-opacity');
  if (opacity) {
    opacity.value = String(Math.round(s.opacity * 100));
    const l = document.getElementById('v-opacity');
    if (l) l.textContent = `${Math.round(s.opacity * 100)}%`;
  }

  const blur = document.querySelector<HTMLInputElement>('#f-blur');
  if (blur) {
    blur.value = String(s.blur);
    const l = document.getElementById('v-blur');
    if (l) l.textContent = `${s.blur}px`;
  }

  const font = document.querySelector<HTMLInputElement>('#f-font');
  if (font) {
    font.value = String(s.fontSize);
    const l = document.getElementById('v-font');
    if (l) l.textContent = `${s.fontSize}px`;
  }

  const family = document.querySelector<HTMLInputElement>('#f-fontfamily');
  if (family && document.activeElement !== family) family.value = s.fontFamily;

  document.querySelectorAll<HTMLElement>('#f-cursor button').forEach((b) => {
    b.classList.toggle('is-active', b.dataset.cursor === s.cursorStyle);
  });

  const blink = document.querySelector<HTMLInputElement>('#f-blink');
  if (blink) blink.checked = s.cursorBlink;

  const shell = document.querySelector<HTMLInputElement>('#f-shell');
  if (shell && document.activeElement !== shell) shell.value = s.shell ?? '';
}

// ------------------------------------------------------------------ 指纹

export async function refreshFingerprints(): Promise<void> {
  const list = document.getElementById('fp-list');
  if (!list) return;
  try {
    const items = (await app.rpc.call('hostkey.list')) as Array<Record<string, string>>;
    if (!items.length) {
      list.innerHTML = '<li class="empty">连接成功后会自动记录</li>';
      return;
    }
    list.replaceChildren(
      ...items.map((it) => {
        const li = document.createElement('li');
        li.className = 'host-item';
        const main = document.createElement('div');
        main.className = 'host-main';
        const name = document.createElement('div');
        name.className = 'host-name';
        // known_hosts 数据走 textContent：主机名是磁盘上的持久化内容，
        // innerHTML 拼接等于把它当成可信输入——不设防。
        name.textContent = `${it.host}:${it.port}`;
        const fp = document.createElement('div');
        fp.className = 'host-meta mono';
        fp.textContent = it.fingerprint;
        main.append(name, fp);
        li.append(main);
        return li;
      }),
    );
  } catch {
    list.innerHTML = '<li class="empty">读取失败</li>';
  }
}

// ------------------------------------------------------------------ 身份验证器

type OtpItem = {
  id: string;
  issuer: string;
  account: string;
  code: string;
  remaining: number;
  period: number;
  digits: number;
};

let otpItems: OtpItem[] = [];
let otpClock: number | null = null;

function startOtpClock(): void {
  stopOtpClock();
  // 每秒只改倒计时的宽度与剩余秒数；验证码本身由后端在到期时重算，
  // 前端不参与算码，避免两边时钟漂移后对不上。
  otpClock = window.setInterval(() => {
    let expired = false;
    for (const it of otpItems) {
      it.remaining = Math.max(0, it.remaining - 1);
      if (it.remaining === 0) expired = true;
      const row = document.querySelector<HTMLElement>(`.otp-item[data-id="${it.id}"]`);
      if (row) {
        const bar = row.querySelector<HTMLElement>('.otp-time i');
        if (bar) bar.style.width = `${(it.remaining / it.period) * 100}%`;
        const left = row.querySelector<HTMLElement>('.otp-left');
        if (left) left.textContent = `${it.remaining}s`;
      }
    }
    if (expired) void loadOtp();
  }, 1000);
}

function stopOtpClock(): void {
  if (otpClock) window.clearInterval(otpClock);
  otpClock = null;
}

async function loadOtp(): Promise<void> {
  try {
    otpItems = (await app.rpc.call('otp.list')) as OtpItem[];
    renderOtp();
  } catch (err) {
    console.warn('[goshell] 读取验证器失败', err);
  }
}

function renderOtp(): void {
  const list = $<HTMLElement>('#otp-list');
  if (!otpItems.length) {
    list.innerHTML = '<p class="otp-empty">还没有条目。把 otpauth:// 链接或 Base32 密钥贴到上面即可。</p>';
    return;
  }

  list.replaceChildren(
    ...otpItems.map((it) => {
      const row = document.createElement('div');
      row.className = 'otp-item';
      row.dataset.id = it.id;

      const info = document.createElement('div');
      info.className = 'otp-info';
      const name = document.createElement('b');
      name.textContent = it.issuer || it.account || '未命名';
      const sub = document.createElement('span');
      sub.textContent = it.issuer && it.account ? it.account : '';
      info.append(name, sub);

      const code = document.createElement('button');
      code.className = 'otp-code';
      code.title = '点击复制';
      code.textContent = groupCode(it.code);
      code.addEventListener('click', () => void copyCode(code, it.code));

      const del = document.createElement('button');
      del.className = 'otp-del';
      del.title = '删除';
      del.textContent = '×';
      del.addEventListener('click', async (e) => {
        e.stopPropagation();
        try {
          await app.rpc.call('otp.delete', { id: it.id });
          await loadOtp();
        } catch (err) {
          console.warn('[goshell] 删除失败', err);
        }
      });

      const time = document.createElement('div');
      time.className = 'otp-time';
      const bar = document.createElement('i');
      bar.style.width = `${(it.remaining / it.period) * 100}%`;
      const left = document.createElement('span');
      left.className = 'otp-left';
      left.textContent = `${it.remaining}s`;
      time.append(bar, left);

      row.append(info, code, del, time);
      return row;
    }),
  );
}

/** 6 位码按 3+3 断开，和验证器 App 的观感一致，也更好念。 */
function groupCode(code: string): string {
  if (code.length === 6) return `${code.slice(0, 3)} ${code.slice(3)}`;
  if (code.length === 8) return `${code.slice(0, 4)} ${code.slice(4)}`;
  return code;
}

async function copyCode(btn: HTMLElement, code: string): Promise<void> {
  try {
    await navigator.clipboard.writeText(code);
  } catch {
    // WebKit 在非安全上下文会拒绝剪贴板 API，退回到老办法。
    const ta = document.createElement('textarea');
    ta.value = code;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.append(ta);
    ta.select();
    document.execCommand('copy');
    ta.remove();
  }
  const old = btn.textContent ?? '';
  btn.textContent = '已复制';
  window.setTimeout(() => (btn.textContent = old), 700);

  // 验证码是一次性凭据：留在剪贴板里，任何能读剪贴板的程序都能拿走。
  // 25 秒后清掉；清之前先确认剪贴板里还是这个码，别把用户后来复制的东西抹了。
  window.setTimeout(async () => {
    try {
      const current = await navigator.clipboard.readText();
      if (current === code) await navigator.clipboard.writeText('');
    } catch {
      // 读不到（没授权）就不动：宁可留着，也不要误清别的内容。
    }
  }, 25000);
}

function initOtpForm(): void {
  const uri = $<HTMLInputElement>('#otp-uri');
  const issuer = $<HTMLInputElement>('#otp-issuer');
  const account = $<HTMLInputElement>('#otp-account');
  const err = $<HTMLElement>('#otp-err');
  const btn = $<HTMLElement>('#otp-add-btn');

  const fail = (msg: string) => {
    err.textContent = msg;
    err.hidden = !msg;
  };

  const submit = async () => {
    fail('');
    const raw = uri.value.trim();
    if (!raw) return fail('请粘贴链接或填写密钥');

    // 贴的是链接就直接交给后端解析；否则当成 Base32 密钥。
    const isURI = raw.toLowerCase().startsWith('otpauth://');
    try {
      await app.rpc.call('otp.add', {
        uri: isURI ? raw : '',
        secret: isURI ? '' : raw,
        issuer: issuer.value.trim(),
        account: account.value.trim(),
      });
      uri.value = '';
      issuer.value = '';
      account.value = '';
      await loadOtp();
    } catch (e) {
      fail((e as Error).message);
    }
  };

  btn.addEventListener('click', () => void submit());
  [uri, issuer, account].forEach((el) =>
    el.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') {
        e.preventDefault();
        void submit();
      }
    }),
  );
}
