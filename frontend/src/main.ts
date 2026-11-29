import { app } from './app';
import { initPanels, syncSettings, refreshFingerprints } from './panels';
import { initUpdate } from './update';

async function main(): Promise<void> {
  initPanels();

  try {
    await app.boot();
    syncSettings(app.settings);
    void refreshFingerprints();
    initUpdate();
    // 调试入口：控制台可以直接看会话与布局状态。
    (window as any).__goshell = app;

    // 自检只在显式开启时跑（GOSHELL_SELFTEST=1 会带上 ?selftest=1）。
    if (new URLSearchParams(location.search).has('selftest')) {
      const { runSelfTest } = await import('./selftest');
      void runSelfTest();
    }
  } catch (err) {
    console.error(err);
    const hint = document.getElementById('stage-hint');
    if (hint) {
      hint.hidden = false;
      hint.innerHTML = `<p class="hint-title">无法连接后端服务</p><p class="hint-sub">${(err as Error).message}</p>`;
    }
  }
}

void main();
