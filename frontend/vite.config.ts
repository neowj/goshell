import { readFileSync } from 'node:fs';
import { defineConfig } from 'vite';

// 前端版本从 package.json 读，构建时注入成常量。
// 它必须和 build/config.yml 里的版本一致——不一致时界面会提示，
// 避免"发了新包、前端还是旧的"这种最难查的问题。
const pkg = JSON.parse(readFileSync(new URL('./package.json', import.meta.url), 'utf-8'));

export default defineConfig({
  define: { __APP_VERSION__: JSON.stringify(pkg.version) },
  server: {
    host: '127.0.0.1',
    port: Number(process.env.WAILS_VITE_PORT) || 9245,
    strictPort: true,
  },
  // 必须清空 dist：go:embed all:frontend/dist 会把目录里**所有**文件打进
  // 二进制，emptyOutDir:false 会让每次构建的旧 chunk 全部累积进去
  //（实测一次打包带着 54 个历史 selftest chunk）。带 hash 的新文件名
  // 本来就是为"清空重建"设计的。
  build: { outDir: 'dist', emptyOutDir: true },
});
