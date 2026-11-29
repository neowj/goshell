/**
 * 启动自检。
 *
 * 用 `GOSHELL_SELFTEST=1` 启动时运行，走的是和用户完全一样的交互路径：
 * 键盘事件派发到 xterm 的隐藏 textarea、真的开 PTY、真的读回显。
 * 结果通过 debug.log 打到后端日志，跑完即可在终端里看到。
 *
 * 之所以要这么测：之前用「往 document 派发合成事件」验证快捷键，
 * 事件目标不是 textarea，正好绕过了真实路径上的拦截缺陷，结果全绿但用户按不出来。
 */

import { Window } from '@wailsio/runtime';
import { app } from './app';
import { WALLPAPERS } from './config/wallpapers';
import type { LayoutId } from './layout';

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

type Line = { name: string; pass: boolean; detail?: string };

export async function runSelfTest(): Promise<void> {
  const lines: Line[] = [];
  const check = (name: string, pass: boolean, detail?: string) => {
    lines.push({ name, pass, detail });
  };

  const report = async (note: string) => {
    const passed = lines.filter((l) => l.pass).length;
    const header = `\n===== goshell 自检 ${note}：${passed}/${lines.length} 通过 =====`;
    const body = lines
      .map((l) => `${l.pass ? 'PASS' : 'FAIL'}  ${l.name}${l.detail ? '  → ' + l.detail : ''}`)
      .join('\n');
    await app.rpc.call('debug.log', { text: `${header}\n${body}\n===== 自检结束 =====` });
  };

  // 每次重新定位焦点元素：关闭会话后旧的 textarea 已从 DOM 摘掉，
  // 往它上面派发事件不会冒泡到 document，快捷键自然"失灵"——那是测试的坑，不是产品的。
  const press = (key: string, opts: KeyboardEventInit = {}) => {
    const target =
      document.querySelector('.xterm-helper-textarea') ??
      document.querySelector('.xterm-screen') ??
      document.body;
    target.dispatchEvent(
      new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true, ...opts }),
    );
  };

  // 自检会把 shell 临时换成 sh 来加速。如果上一次自检被强行终止，
  // 设置里可能残留 /bin/sh，这里自愈回系统默认，避免把用户终端搞成 sh。
  const rawShell = app.settings.shell;
  const originalShell = rawShell === '/bin/sh' ? '' : rawShell;
  // 结尾要还原的用户原始设置。字号不能硬编码回 14——那会把用户自定的
  // 字号悄悄改掉；壁纸同理，异常中断时也要还原。
  const originalFontSize = app.settings.fontSize;
  const originalBg = app.settings.background;
  // 测试会动侧栏的目录记忆（dir.open 持久化到 localStorage）：
  // 记下原值，finally 里还原，别把用户的目录记成自检目录。
  const originalDir = localStorage.getItem('goshell:dir');
  // 测试中创建的持久化记录（档案/验证器条目/片段）在这里登记，
  // finally 统一清账——中途异常时不能把测试数据留在用户库里。
  const cleanups: Array<{ rpc: string; params: Record<string, unknown> }> = [];

  try {
    // 测试要开十几个会话，用 sh 把每个的启动时间从 8 秒压到不到 1 秒；
    // 这不会影响被测逻辑，退出前会还原。
    await app.saveSettings({ shell: '/bin/sh' });

    // ---------------------------------------------------------- 基础
    check('后端信息已加载', !!app.info.version, `v${String(app.info.version)}`);
    check('数据目录可读', !!app.info.dataDir, String(app.info.dataDir));
    check('初始会话存在', app.tabs.length >= 1, `tabs=${app.tabs.length}`);

    // 标题栏留白 + 格子编号：会话一多靠角标分辨是第几个。
    check('标题栏已留白', !document.getElementById('tb-title'));
    const badge = document.querySelector('.pane-no');
    check(
      '终端显示编号角标',
      !!badge && /本地终端 \d+/.test(badge.textContent ?? ''),
      badge?.textContent ?? '(无)',
    );
    check('xterm 输入区存在', !!document.querySelector('.xterm-helper-textarea'));

    // 用用户原始 shell 起的那一个终端，验证别名是否继承下来。
    // ll 是 oh-my-zsh 自带的 ls -lh 别名，只存在于 zsh；设成 bash 就会丢。
    const first = app.tabs[0];
    // 这条断言验证的是"用户 zsh 的 rc 被继承下来了"。如果进程是从一个
    // SHELL 不是 zsh 的环境启动的（定时任务、CI、被别的程序拉起），
    // 断言的前提就不成立：如实标注跳过，而不是记一条假失败。
    const shellName = String(app.info.shell ?? '');
    if (shellName && !/zsh/.test(shellName)) {
      check('本地 shell 别名可用（ll）', true, `跳过：默认 shell 是 ${shellName}`);
    } else if (first?.sessionId) {
      // oh-my-zsh 之类的 rc 加载需要一两秒，太早发命令会被吞掉。
      await sleep(2500);
      app.rpc.sendInput(first.sessionId, new TextEncoder().encode('echo PROMPT_READY; type ll\n'));
      await sleep(2500);
      const aliasOut = first.view.readBuffer();
      const hit = /ll is an alias|alias for/i.test(aliasOut);
      const tail = aliasOut.split('\n').filter((l) => l.trim()).slice(-3).join(' | ');
      check('本地 shell 别名可用（ll）', hit, hit ? 'll = ls -lh' : `末尾输出: ${tail.slice(0, 160)}`);
    } else {
      check('本地 shell 别名可用（ll）', false, '首个终端不可用');
    }

    // ---------------------------------------------------------- 个性化：9 项
    check('壁纸共 9 项', WALLPAPERS.length === 9, `count=${WALLPAPERS.length}`);
    const bgIds = WALLPAPERS.map((w) => w.id);
    check('壁纸 id 唯一', new Set(bgIds).size === bgIds.length, bgIds.join(','));

    let bgOk = 0;
    for (const w of WALLPAPERS) {
      await app.saveSettings({ background: w.id });
      await sleep(120);
      const css = getComputedStyle(document.documentElement).getPropertyValue('--bg-image');
      if (css.trim()) bgOk++;
    }
    check('9 项壁纸均可应用', bgOk === WALLPAPERS.length, `applied=${bgOk}/${WALLPAPERS.length}`);

    // 自定义壁纸：上传走 Stream，读回走 asset server。两条链路都得通。
    const png1x1 =
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';
    const wall = (await app.rpc.call('wallpaper.save', {
      mime: 'image/png',
      data: png1x1,
    })) as { value: string; name: string };
    check('自定义壁纸可上传', wall.value === `custom:${wall.name}`, wall.value);

    const fetched = await fetch(app.wallpaperUrl(wall.name));
    check('自定义壁纸可读回', fetched.ok, `status=${fetched.status}`);

    await app.saveSettings({ background: wall.value });
    await sleep(200);
    const customCss = getComputedStyle(document.documentElement).getPropertyValue('--bg-image');
    check('自定义壁纸已生效', customCss.includes(wall.name), customCss.trim().slice(0, 70));
    await app.saveSettings({ background: originalBg });

    // ---------------------------------------------------------- 左侧栏
    // 顺序要求：打开目录 → SSH 会话 → 验证器 →（底部）设置（图标为应用 logo）。
    const railIds = [...document.querySelectorAll('.rail > *')].map(
      (el) => (el as HTMLElement).id || el.className,
    );
    check(
      '左侧栏顺序正确',
      railIds.join(',') === 'btn-open-dir,btn-sessions,btn-otp,rail-spacer,btn-settings',
      railIds.join(' > '),
    );
    check('标题栏无下拉菜单', !document.getElementById('btn-menu'));

    // 侧栏头部的"新建文件 / 新建目录"入口，以及它用的内联输入框。
    check(
      '侧栏有新建文件/目录入口',
      !!document.getElementById('sb-new-file') &&
        !!document.getElementById('sb-new-dir') &&
        !!document.getElementById('sb-new-input'),
    );

    // 三个按钮各自只干一件事：SSH 开会话抽屉、+ 新建终端、齿轮开设置。
    const tabsBeforeRail = app.tabs.length;
    const keysBeforeRail = app.tabs.map((t) => t.key).join(',');
    (document.getElementById('btn-new') as HTMLElement).click();
    await sleep(2500);
    check(
      '标题栏 + 能新建终端',
      app.tabs.length === tabsBeforeRail + 1,
      `${keysBeforeRail} → ${app.tabs.map((t) => t.key).join(',')}`,
    );

    // 标签栏编号：三个"本地终端"并排时必须能分辨是第几个。
    const tabNos = Array.from(document.querySelectorAll('.tab-no')).map((el) => el.textContent ?? '');
    check(
      '标签栏显示编号',
      tabNos.length === app.tabs.length && tabNos[0] === '1',
      tabNos.join(',') || '(无)',
    );

    (document.getElementById('btn-sessions') as HTMLElement).click();
    await sleep(600);
    check('左栏 SSH 打开连接抽屉', !document.getElementById('drawer-connect')?.hidden);

    // 认证方式默认应该是"自动"（与直接 ssh host 一致），
    // 并且自动页里能列出 ~/.ssh 识别到的私钥。
    const autoBtn = document.querySelector<HTMLElement>('#f-auth button[data-auth="auto"]');
    check('默认认证方式为自动', !!autoBtn?.classList.contains('is-active'));

    const keyHints = document.getElementById('key-hints-auto');
    const chipCount = keyHints?.querySelectorAll('.key-chip').length ?? 0;
    check(
      '自动页列出本地私钥',
      (keyHints?.children.length ?? 0) > 0,
      chipCount ? `${chipCount} 个私钥` : '本机无可用私钥（已给出提示）',
    );

    document.getElementById('scrim')?.click();
    await sleep(300);

    (document.getElementById('btn-settings') as HTMLElement).click();
    await sleep(400);
    check('左栏底部图标打开设置', !document.getElementById('drawer-settings')?.hidden);
    document.getElementById('scrim')?.click();
    await sleep(300);
    await app.saveSettings({ background: originalBg });

    // ---------------------------------------------------------- 多终端：4 / 9 / 10 / 15
    const createTo = async (target: number) => {
      let guard = 0;
      while (app.tabs.length < target && guard++ < 40) {
        press('t', { ctrlKey: true });
        await sleep(600);
      }
    };

    // 按编号跳转：Ctrl+G 唤起输入框，输入几就跳第几个。
    const gotoTabByNo = async (n: number): Promise<boolean> => {
      press('g', { ctrlKey: true });
      await sleep(260);
      const box = document.querySelector<HTMLInputElement>('.goto-no input');
      if (!box) return false;
      box.value = String(n);
      box.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
      await sleep(380);
      return true;
    };

    await createTo(4);
    check('创建 4 个终端', app.tabs.length === 4, `tabs=${app.tabs.length}`);

    const opened4 = await gotoTabByNo(4);
    check(
      'Ctrl+G 按编号跳到第 4 个',
      opened4 && app.activeKey === app.tabs[3].key,
      `active=${app.activeKey}`,
    );

    await createTo(9);
    check('创建 9 个终端', app.tabs.length === 9, `tabs=${app.tabs.length}`);
    await gotoTabByNo(9);
    check('按编号跳到第 9 个', app.activeKey === app.tabs[8].key, `active=${app.activeKey}`);

    await gotoTabByNo(1);
    check('按编号跳回第 1 个', app.activeKey === app.tabs[0].key);

    // Ctrl+1…9 直接按编号跳（SecureCRT 习惯），不经过输入框
    press('5', { ctrlKey: true });
    await sleep(250);
    check('Ctrl+5 直接跳到第 5 个', app.activeKey === app.tabs[4].key, `active=${app.activeKey}`);
    press('2', { ctrlKey: true });
    await sleep(250);
    check('Ctrl+2 直接跳到第 2 个', app.activeKey === app.tabs[1].key, `active=${app.activeKey}`);

    // Ctrl+Tab 向前循环
    const beforeNext = app.activeKey;
    press('Tab', { ctrlKey: true });
    await sleep(200);
    check(
      'Ctrl+Tab 切到下一个',
      app.activeKey === app.tabs[2].key && app.activeKey !== beforeNext,
      `active=${app.activeKey}`,
    );

    await createTo(10);
    check('创建第 10 个终端', app.tabs.length === 10, `tabs=${app.tabs.length}`);
    await gotoTabByNo(10);
    check('超过 9 个也能按编号跳（第 10 个）', app.activeKey === app.tabs[9].key, `active=${app.activeKey}`);

    await createTo(15);
    check('创建 15 个终端', app.tabs.length === 15, `tabs=${app.tabs.length}`);
    // 15 个标签时 Ctrl+9 应落到第 9 个（编号键只到 9，剩下的靠 Ctrl+Tab / Ctrl+G）
    press('9', { ctrlKey: true });
    await sleep(250);
    check('15 个标签时 Ctrl+9 落到第 9 个', app.activeKey === app.tabs[8].key, `active=${app.activeKey}`);

    // ---------------------------------------------------------- 切换保留会话内容
    const probe = app.tabs[0];
    if (probe?.sessionId) {
      app.rpc.sendInput(probe.sessionId, new TextEncoder().encode('echo KEEP_ALIVE_MARK\n'));
      await sleep(700);
      await gotoTabByNo(8);
      await sleep(250);
      await gotoTabByNo(1);
      await sleep(500);
      const text = probe.view.readBuffer();
      check('切走再切回，输出仍在', text.includes('KEEP_ALIVE_MARK'), `active=${app.activeKey}`);
      check('会话未重建（同一实例）', app.tabs[0] === probe && !!probe.sessionId);
    } else {
      check('切换保留内容', false, '第 1 个终端没有 sessionId');
    }

    // ---------------------------------------------------------- 关闭后编号动态更新
    const thirdBefore = app.tabs[2].key;
    const fourthBefore = app.tabs[3].key;
    app.closeTab(app.tabs[1].key);
    await sleep(400);
    check('关闭第 2 个终端', app.tabs.length === 14, `tabs=${app.tabs.length}`);
    check('原第 3 个前移为第 2', app.tabs[1].key === thirdBefore);

    await gotoTabByNo(3);
    check(
      '按编号 3 指向新的第 3 个',
      app.activeKey === fourthBefore,
      `expect=${fourthBefore} actual=${app.activeKey}`,
    );

    // ---------------------------------------------------------- 布局与分屏
    const layoutChecks: Array<[LayoutId, number]> = [
      ['cols2', 2],
      ['cols3', 3],
      ['grid2x2', 4],
    ];
    for (const [id, cap] of layoutChecks) {
      app.setLayout(id);
      await sleep(600);
      check(`布局 ${id}`, app.layout === id && app.panes.length <= cap, `panes=${app.panes.length}`);
    }

    press('D', { ctrlKey: true, shiftKey: true });
    await sleep(800);
    check('Ctrl+Shift+D 分屏', app.layout === 'cols2', `layout=${app.layout}`);

    // 连续切布局：补格是异步长流程，旧循环不能把用户刚选的布局顶掉。
    app.setLayout('grid2x2');
    app.setLayout('cols2');
    await sleep(1600);
    check('连续切布局以最后一次为准', app.layout === 'cols2', `layout=${app.layout}`);

    // ---------------------------------------------------------- 窗口控制
    // 三个按钮曾因 Window.Get('main') 拿不到窗口而全哑（后端默认叫 window-N）。
    // 用只读的 IsMaximised 探一次，能通说明句柄是对的。
    let winOk = false;
    try {
      const win = (Window as any).Get?.('main');
      winOk = await Promise.resolve(win.IsMaximised())
        .then(() => true)
        .catch(() => false);
    } catch {
      winOk = false;
    }
    check('窗口句柄可用（最小化/最大化/关闭）', winOk);

    // ---------------------------------------------------------- 终端 I/O 与中文
    const io = app.tabs[0];
    if (io?.sessionId) {
      const marker = `SELFTEST_${Date.now().toString().slice(-6)}`;
      app.rpc.sendInput(io.sessionId, new TextEncoder().encode(`echo ${marker}\n`));
      await sleep(700);
      check('终端回显正常', io.view.readBuffer().includes(marker), marker);

      const cn = `中文${marker.slice(-3)}`;
      app.rpc.sendInput(io.sessionId, new TextEncoder().encode(`printf '${cn}\\n'\n`));
      await sleep(700);
      // 输入回显行里也有这几个字（printf '中文xx\n' 原样出现在回显里），
      // includes 会被回显骗绿——必须断言 printf 真正打出来的独立输出行。
      const cnOk = io.view
        .readBuffer()
        .split(/\r?\n/)
        .some((l) => l.trim() === cn);
      check('中文输入输出', cnOk, cn);
    }

    // ---------------------------------------------------------- 设置与档案
    await app.saveSettings({ fontSize: 16 });
    const saved = (await app.rpc.call('settings.get')) as { fontSize: number };
    check('设置写入后端', saved.fontSize === 16, `fontSize=${saved.fontSize}`);

    await app.rpc.call('profile.save', {
      name: 'selftest-host',
      host: '127.0.0.1',
      port: 22,
      user: 'root',
      authType: 'key',
      keyPath: '~/.ssh/id_rsa',
      group: '自检',
    });
    const profiles = (await app.rpc.call('profile.list')) as Array<{
      id?: string;
      name: string;
      group?: string;
    }>;
    const saved2 = profiles.find((p) => p.name === 'selftest-host');
    if (saved2?.id) cleanups.push({ rpc: 'profile.delete', params: { id: saved2.id } });
    check('档案保存带分组', !!saved2 && saved2.group === '自检', `group=${saved2?.group}`);
    if (saved2?.id) await app.rpc.call('profile.delete', { id: saved2.id });

    // ---------------------------------------------------------- 退出后重连
    // 用户报的线上问题：会话退出以后格子里只剩一行"进程已退出"，没有任何
    // 可点的出路，只能新开标签、连接参数全丢。这里走完整链路：
    // 敲 exit → 等 term.exit → 点横幅上的「重新连接」→ 新会话能正常输入输出。
    press('t', { ctrlKey: true });
    // 等会话真正就绪，而不是固定睡一段时间：机器负载高时本地 shell
    // 启动会超过 1.6 秒，固定等待会让这条测试随机失败。
    let dying = app.tabs.find((t) => t.key === app.activeKey);
    for (let i = 0; i < 40 && (!dying || !dying.sessionId); i++) {
      await sleep(300);
      dying = app.tabs.find((t) => t.key === app.activeKey);
    }
    const oldSid = dying?.sessionId ?? '';

    if (dying && oldSid) {
      app.rpc.sendInput(oldSid, new TextEncoder().encode('exit\n'));
      // 不固定睡眠：后台挂着十几个 shell 时退出可能慢，轮询而不是赌 1.3 秒。
      for (let i = 0; i < 20 && !dying.dead; i++) await sleep(150);
      check('会话退出后标记为已结束', dying.dead, dying.exitMsg ?? '(无提示)');

      const retryBtn = dying.view.host.parentElement?.querySelector<HTMLElement>('.exit-retry');
      check('退出后给出「重新连接」入口', !!retryBtn);

      retryBtn?.click();
      // 同样不固定睡眠：此刻后台挂着十几个 shell，新建一个可能要几秒。
      for (let i = 0; i < 40 && (!dying.sessionId || dying.sessionId === oldSid); i++) {
        await sleep(300);
      }
      check(
        '重连换到了新会话',
        !dying.dead && !!dying.sessionId && dying.sessionId !== oldSid,
        `${oldSid} → ${dying.sessionId || '(空)'} dead=${dying.dead} msg=${dying.exitMsg ?? '-'} booted=${dying.booted}`,
      );
      check('重连后横幅消失', !dying.view.host.parentElement?.querySelector('.exit-banner'));

      const revive = `RE_ALIVE_${Date.now().toString().slice(-6)}`;
      app.rpc.sendInput(dying.sessionId, new TextEncoder().encode(`echo ${revive}\n`));
      for (let i = 0; i < 20 && !dying.view.readBuffer().includes(revive); i++) {
        await sleep(200);
      }
      check('重连后的终端可正常输入输出', dying.view.readBuffer().includes(revive), revive);
    } else {
      const dump = app.tabs
        .slice(-3)
        .map((t) => `${t.key}:${t.sessionId || '-'}:${t.dead ? 'dead' : 'live'}:${t.title}`)
        .join(' | ');
      check('退出后重连', false, `active=${app.activeKey || '(空)'} panes=${app.panes.length} ${dump}`);
    }

    // ---------------------------------------------------------- 断线自动重连
    // 真实链路断开无法在自检里造（那需要一台服务器），这里驱动状态机：
    // 掉线 → 进入退避 → 横幅显示倒计时 → 关闭标签后定时器被清掉。
    const probeKey = app.debugSpawnDroppedSsh();
    await sleep(200);
    const dropProbe = app.tabs.find((t) => t.key === probeKey);
    check('掉线后进入自动重连', !!dropProbe?.retrying, `attempt=${dropProbe?.retryAttempt ?? 0}`);

    const probeLabel = dropProbe?.view.host.parentElement?.querySelector('.exit-text');
    check(
      '横幅显示自动重连倒计时',
      /自动重连/.test(probeLabel?.textContent ?? ''),
      probeLabel?.textContent ?? '(无横幅)',
    );

    app.closeTab(probeKey);
    await sleep(150);
    check(
      '关闭标签后不再重试',
      !app.tabs.some((t) => t.key === probeKey),
      `tabs=${app.tabs.length}`,
    );

    // ---------------------------------------------------------- 收尾：关闭
    // 先直调接口，确认关闭逻辑本身没问题；再按键，确认事件路径没问题。
    const beforeDirect = app.tabs.length;
    app.closeTab(app.activeKey);
    await sleep(400);
    check(
      '关闭接口可用',
      app.tabs.length === beforeDirect - 1,
      `${beforeDirect}→${app.tabs.length}`,
    );

    const beforeW = app.tabs.length;
    const activeW = app.activeKey;
    press('w', { ctrlKey: true });
    await sleep(600);
    check(
      'Ctrl+W 关闭当前终端',
      app.tabs.length === beforeW - 1,
      `${beforeW}→${app.tabs.length} active=${activeW || '(空)'}`,
    );

    // ---------------------------------------------------------- 内置编辑器
    // 样本文件由 main.go 在 GOSHELL_SELFTEST 下写入，可以随便改。
    const dataDir = String(app.info.dataDir ?? '');
    // file.read 现在要求在已授权的目录内（防止任意路径读取），
    // 自检读样本前先把数据目录开成根。
    await app.rpc.call('dir.open', { path: dataDir });
    const sample = `${dataDir}/selftest-sample.md`;
    const doc = (await app.rpc.call('file.read', { path: sample })) as {
      path: string;
      name: string;
      dir: string;
      lang: string;
      content: string;
    };
    check('编辑器能读取本地文件', !!doc?.path && doc.lang === 'markdown', `${doc?.name} · ${doc?.lang}`);

    app.showDoc(doc as any);
    await sleep(400);
    const stage = document.getElementById('stage');
    const editor = document.querySelector<HTMLElement>('.editor');
    check('编辑器面板已打开并让出终端宽度', !editor?.hidden && !!stage?.classList.contains('is-split'));

    // 所见即所得：结构标记不该出现，标题直接是标题样式。
    const mdDoc = document.querySelector('.md-doc');
    const h1 = document.querySelector('.md-block[data-kind="h1"]');
    check(
      'Markdown 直接渲染（不显示 # 标记）',
      !!mdDoc && !!h1 && !(h1.textContent ?? '').startsWith('#'),
      `h1=${h1?.textContent ?? '(无)'}`,
    );
    check('大纲列出标题', (document.querySelectorAll('.ol-item').length ?? 0) > 0, `${document.querySelectorAll('.ol-item').length} 项`);

    // 自动保存：改一个块 → 等过 debounce（1.2s）→ 从磁盘读回验证。
    const saveProbe = `AUTO_SAVE_${Date.now().toString().slice(-6)}`;
    if (h1) {
      h1.textContent = `${h1.textContent ?? ''} ${saveProbe}`;
      h1.dispatchEvent(new Event('input', { bubbles: true }));
      await sleep(1900);
      const back = (await app.rpc.call('file.read', { path: sample })) as { content: string };
      check('自动保存写回磁盘', back.content.includes(saveProbe), saveProbe);
      check('保存后仍是 Markdown 标题', back.content.includes('# '), back.content.split('\n')[0]);
    } else {
      check('自动保存写回磁盘', false, '找不到标题块');
      check('保存后仍是 Markdown 标题', false, '-');
    }

    // 目录联动：打开文件后新开的终端应落在该文件所在目录。
    void app.newLocal();
    await sleep(1600);
    const fresh = app.tabs[app.tabs.length - 1];
    check('新终端目录跟随编辑器', fresh?.dir === dataDir, `${fresh?.dir ?? '(空)'}`);

    // 上下分栏：内容占满上方，终端整个落到下方。
    const edBox = editor?.getBoundingClientRect();
    const paneBox = document.querySelector<HTMLElement>('.panes')?.getBoundingClientRect();
    check(
      '终端移到内容下方',
      !!edBox && !!paneBox && paneBox.top >= edBox.bottom - 2 && edBox.width > paneBox.width - 4,
      `editor.bottom=${Math.round(edBox?.bottom ?? 0)} panes.top=${Math.round(paneBox?.top ?? 0)}`,
    );

    // ---------------------------------------------------------- Word / Excel
    const word = (await app.rpc.call('file.open', { path: `${dataDir}/selftest-sample.docx` })) as any;
    check('Word 走预览而不是编辑器', word?.kind === 'docx', word?.kind ?? '(空)');
    if (word?.preview) {
      app.showPreview(word.preview);
      await sleep(350);
      const wordH1 = document.querySelector('.pv-doc h1')?.textContent ?? '';
      const wordP = document.querySelector('.pv-doc p')?.textContent ?? '';
      check('Word 正文渲染', wordH1 === '文档自检' && wordP.includes('预览测试'), `${wordH1} / ${wordP}`);
    } else {
      check('Word 正文渲染', false, '没有预览内容');
    }

    const book = (await app.rpc.call('file.open', { path: `${dataDir}/selftest-sample.xlsx` })) as any;
    check('Excel 走预览而不是编辑器', book?.kind === 'xlsx', book?.kind ?? '(空)');
    if (book?.preview) {
      app.showPreview(book.preview);
      await sleep(350);
      const th = Array.from(document.querySelectorAll('.pv-table th')).map((el) => el.textContent ?? '');
      const cells = Array.from(document.querySelectorAll('.pv-table td')).map((el) => el.textContent ?? '');
      check('Excel 表格渲染', th.join(',') === '名称,数量' && cells.includes('磁盘') && cells.includes('42'), `${th.join('/')} · ${cells.join('/')}`);
    } else {
      check('Excel 表格渲染', false, '没有预览内容');
    }

    // ---------------------------------------------------------- PDF
    // 只验到"拿对了字节、拼出了 Blob URL"这一层：真正画页面是 WebKit 的事，
    // 在自检里断言像素没有意义，而链路断了必须能被发现。
    const pdf = (await app.rpc.call('file.open', { path: `${dataDir}/selftest-sample.pdf` })) as any;
    check(
      'PDF 识别为预览',
      pdf?.kind === 'pdf' && String(pdf?.preview?.data ?? '').startsWith('JVBERi'),
      `${pdf?.kind} · ${pdf?.preview?.mime}`,
    );
    if (pdf?.preview) {
      app.showPreview(pdf.preview);
      await sleep(300);
      const frame = document.querySelector<HTMLIFrameElement>('.pv-pdf');
      check(
        'PDF 生成内嵌视图',
        !!frame && frame.src.startsWith('blob:'),
        frame?.src.slice(0, 24) ?? '(无)',
      );
      check('PDF 提供系统打开兜底', !document.querySelector<HTMLElement>('[data-ed="external"]')?.hidden);
    } else {
      check('PDF 生成内嵌视图', false, '没有预览内容');
      check('PDF 提供系统打开兜底', false, '-');
    }

    // ---------------------------------------------------------- CSV
    const sheet = (await app.rpc.call('file.open', { path: `${dataDir}/selftest-sample.csv` })) as any;
    check('CSV 走表格预览', sheet?.kind === 'csv', sheet?.kind ?? '(空)');
    if (sheet?.preview) {
      app.showPreview(sheet.preview);
      await sleep(300);
      const cells = Array.from(document.querySelectorAll('.pv-table td, .pv-table th')).map(
        (el) => el.textContent ?? '',
      );
      check(
        'CSV 表格渲染',
        cells.includes('项目') && cells.includes('1,200'),
        cells.join('/').slice(0, 60),
      );
    } else {
      check('CSV 表格渲染', false, '没有预览内容');
    }

    document.querySelector<HTMLElement>('.ed-close')?.click();
    await sleep(200);
    check('关闭编辑器后恢复全屏', !stage?.classList.contains('is-split'));

    // ---------------------------------------------------------- 身份验证器
    // 用 RFC 测试密钥，算出来的是标准 TOTP，不会碰到真实账号。
    const added = (await app.rpc.call('otp.add', {
      uri: 'otpauth://totp/Selftest:me?secret=JBSWY3DPEHPK3PXP&issuer=Selftest',
    })) as { id?: string; code?: string };
    if (added?.id) cleanups.push({ rpc: 'otp.delete', params: { id: added.id } });
    check('验证器能新增条目', !!added?.id && /^\d{6}$/.test(added.code ?? ''), added?.code ?? '(空)');

    (document.getElementById('btn-otp') as HTMLElement).click();
    await sleep(400);
    check('验证器抽屉能打开', !document.getElementById('drawer-otp')?.hidden);

    const codeEl = document.querySelector('.otp-code');
    check(
      '验证器显示分组后的动态码',
      !!codeEl && /^\d{3} \d{3}$/.test(codeEl.textContent ?? ''),
      codeEl?.textContent ?? '(无)',
    );
    const bar = document.querySelector<HTMLElement>('.otp-time i');
    check('验证器显示倒计时', !!bar && (bar.style.width ?? '').endsWith('%'), bar?.style.width ?? '(无)');

    if (added?.id) await app.rpc.call('otp.delete', { id: added.id });
    (document.getElementById('scrim') as HTMLElement).click();
    await sleep(200);
    check('验证器抽屉能关闭', document.getElementById('drawer-otp')?.hidden !== false);

    // ---------------------------------------------------------- 命令片段库
    const snip = (await app.rpc.call('snippet.save', {
      title: 'Selftest Snippet',
      command: 'echo SNIP_PROBE',
    })) as { id?: string };
    if (snip?.id) cleanups.push({ rpc: 'snippet.delete', params: { id: snip.id } });
    check('片段保存到加密库', !!snip?.id, snip?.id ?? '(空)');

    (document.getElementById('btn-snippets') as HTMLElement).click();
    await sleep(450);
    check('片段面板能打开', document.querySelector<HTMLElement>('.snip-scrim')?.hidden === false);

    const snipSearch = document.querySelector<HTMLInputElement>('.snip-search');
    if (snipSearch) {
      snipSearch.value = 'Selftest';
      snipSearch.dispatchEvent(new Event('input'));
    }
    await sleep(250);
    const snipItems = document.querySelectorAll('.snip-item');
    check('片段模糊搜索命中', snipItems.length === 1, `${snipItems.length} 条`);

    snipItems[0]?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await sleep(700);
    const snipTab = app.tabs.find((t) => t.key === app.activeKey);
    check(
      '片段插入到当前终端光标处',
      !!snipTab && snipTab.view.readBuffer().includes('echo SNIP_PROBE'),
      snipTab?.key ?? '(无会话)',
    );
    // 快捷键路径单独验一次：按钮和键盘是两条不同的入口，
    // 只测按钮会漏掉快捷键表写错的可能。
    press(' ', { ctrlKey: true });
    await sleep(400);
    check('Ctrl+Space 唤起片段库', document.querySelector<HTMLElement>('.snip-scrim')?.hidden === false);
    press('Escape');
    await sleep(250);
    check('Esc 收起片段库', document.querySelector<HTMLElement>('.snip-scrim')?.hidden !== false);

    if (snip?.id) await app.rpc.call('snippet.delete', { id: snip.id });

    // ---------------------------------------------------------- 上下文指示
    const chips = document.querySelectorAll<HTMLElement>('.ctx-chip');
    check('标题栏显示 k8s / aws 上下文', chips.length === 2, `${chips.length} 个`);
    chips[0]?.click();
    await sleep(300);
    check('上下文切换面板能打开', !!document.querySelector('.ctx-pop'));
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    await sleep(200);
    check('上下文面板能关闭', !document.querySelector('.ctx-pop'));

    // ---------------------------------------------------------- 批量执行
    (document.getElementById('btn-multi') as HTMLElement).click();
    await sleep(450);
    const mxBar = document.querySelector<HTMLElement>('.mx-bar');
    check(
      '批量模式能开启',
      document.body.classList.contains('mx-mode') && mxBar?.hidden === false,
    );
    const mxSelected = document.querySelectorAll('.pane.is-mx-sel').length;
    check('默认选中在线会话', mxSelected >= 1, `${mxSelected} 个格子`);

    const mxInput = document.querySelector<HTMLInputElement>('.mx-input');
    if (mxInput) {
      // 命令带已知退出码（7）和多行输出。判定必须用**独立行**：
      // 输入回显行里也有 MXL1..MXL3 字样（还有字面 \n），
      // "字符串出现"式的断言会被回显骗绿——批量执行结果的假阳性就是这么来的。
      mxInput.value = `printf 'MXL1\\nMXL2\\nMXL3\\n'; sh -c 'exit 7'`;
      mxInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    }
    await sleep(500);
    check('批量执行打开结果面板', !!document.querySelector('.mx-results'));

    let mxBlock: { status: string; out: string } | null = null;
    for (let i = 0; i < 60; i++) {
      const blocks = Array.from(document.querySelectorAll('.mx-block'));
      const statuses = blocks.map((b) => b.querySelector('.mx-block-status')?.textContent ?? '');
      if (blocks.length && statuses.every((s) => !s.includes('运行中'))) {
        mxBlock = {
          status: statuses[0] ?? '',
          out: blocks[0].querySelector('.mx-block-out')?.textContent ?? '',
        };
        break;
      }
      await sleep(250);
    }
    const mxLines = (mxBlock?.out ?? '').split('\n').map((l) => l.trim());
    check(
      '各主机输出按块聚合（真实输出独立成行）',
      mxLines.includes('MXL1') && mxLines.includes('MXL2') && mxLines.includes('MXL3'),
      `${mxLines.length} 行 · 状态=${mxBlock?.status ?? '(无块)'}`,
    );
    check(
      '批量执行退出码为真实值（exit 7）',
      /exit\s+7/.test(mxBlock?.status ?? ''),
      mxBlock?.status ?? '(无块)',
    );

    document.querySelector<HTMLElement>('.mx-res-close')?.click();
    (document.getElementById('btn-multi') as HTMLElement).click();
    await sleep(350);
    check('批量模式能退出', !document.body.classList.contains('mx-mode'));

    // ---------------------------------------------------------- 快捷键自定义
    (document.getElementById('btn-settings') as HTMLElement).click();
    await sleep(400);

    const keyCellText = (label: string): string => {
      const row = Array.from(document.querySelectorAll<HTMLTableRowElement>('#keys-body tr')).find(
        (r) => r.cells[0]?.textContent === label,
      );
      return Array.from(row?.querySelectorAll('kbd') ?? [])
        .map((k) => k.textContent ?? '')
        .join('+');
    };

    const rowFor = (label: string): HTMLTableRowElement | undefined =>
      Array.from(document.querySelectorAll<HTMLTableRowElement>('#keys-body tr')).find(
        (r) => r.cells[0]?.textContent === label,
      );

    check('设置里快捷键可修改', !!rowFor('新建终端')?.querySelector('.keys-edit'));

    rowFor('新建终端')?.querySelector<HTMLButtonElement>('.keys-edit')?.click();
    await sleep(180);
    press('j', { ctrlKey: true });
    await sleep(320);
    check(
      '自定义组合键写入并刷新表格',
      keyCellText('新建终端') === 'Ctrl+J' && !!localStorage.getItem('goshell:shortcuts'),
      keyCellText('新建终端'),
    );

    const beforeCustom = app.tabs.length;
    press('j', { ctrlKey: true });
    for (let i = 0; i < 25 && app.tabs.length === beforeCustom; i++) await sleep(200);
    check(
      '自定义组合键真的能触发',
      app.tabs.length === beforeCustom + 1,
      `${beforeCustom}→${app.tabs.length}`,
    );

    document.getElementById('keys-reset')?.click();
    await sleep(250);
    check(
      '恢复默认快捷键',
      keyCellText('新建终端') === 'Ctrl+T' && !localStorage.getItem('goshell:shortcuts'),
      keyCellText('新建终端'),
    );

    document.getElementById('scrim')?.click();
    await sleep(250);
  } catch (err) {
    check('自检异常中断', false, (err as Error).message);
  } finally {
    // 无论跑到哪一步：创建过的记录、动过的设置、目录记忆，全部还原。
    for (const c of cleanups.reverse()) {
      await app.rpc.call(c.rpc, c.params).catch(() => {});
    }
    if (originalDir === null) localStorage.removeItem('goshell:dir');
    else localStorage.setItem('goshell:dir', originalDir);
    await app.saveSettings({ shell: originalShell, fontSize: originalFontSize, background: originalBg });
  }

  await report('结果');
}
