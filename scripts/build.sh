#!/usr/bin/env bash
# goshell 构建入口：环境预检 + 装依赖 + 开发 + 打包 + 清理。
# 用法：./scripts/build.sh [check|setup|dev|dmg|clean]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# wails3 常装在 $GOPATH/bin，未必在 PATH 里；先找 PATH，再找默认位置。
WAILS3="$(command -v wails3 2>/dev/null || true)"
if [[ -z "$WAILS3" && -x "$HOME/go/bin/wails3" ]]; then
  WAILS3="$HOME/go/bin/wails3"
fi

# 版本号只从 build/config.yml 读，和任务脚本保持同一口径。
VERSION="$(grep -E '^\s+version:' build/config.yml | head -1 | sed 's/.*"\(.*\)".*/\1/')"
# Go 最低版本取 go.mod（比 wails3 自身要求的 1.26 更严，以本项目为准）。
GO_MIN="$(grep -E '^go ' go.mod | awk '{print $2}')"
# wails3 CLI 必须与 go.mod 里的库版本一致。
WAILS_LIB_VER="$(grep -E 'wailsapp/wails/v3 ' go.mod | awk '{print $2}' | sed 's/^v//')"

# 点分版本号比较：$1 >= $2 返回 0。
ver_ge() {
  local a=(${1//./ }) b=(${2//./ }) i av bv
  for i in 0 1 2; do
    av="${a[$i]:-0}"; bv="${b[$i]:-0}"
    (( av > bv )) && return 0
    (( av < bv )) && return 1
  done
  return 0
}

FAIL=0
IGNORE_WAILS=0
ok()   { printf '  [OK]   %s\n' "$1"; }
bad()  { printf '  [缺失] %s\n' "$1"; FAIL=1; }
warn() { printf '  [注意] %s\n' "$1"; }

# 环境预检：check 单独跑；其余子命令按需调用。
# 参数 ignore-wails 用于 setup：允许 wails3 缺失（setup 自己会装）。
check() {
  local go_ver wails_ver
  echo "环境检查（项目 Go >= ${GO_MIN}，wails3 == v${WAILS_LIB_VER}）："

  if command -v go >/dev/null 2>&1; then
    go_ver="$(go version | awk '{print $3}' | sed 's/^go//')"
    if ver_ge "$go_ver" "$GO_MIN"; then
      ok "Go ${go_ver}（满足 >= ${GO_MIN}）"
    else
      bad "Go ${go_ver} 过低，需要 >= ${GO_MIN}"
    fi
  else
    bad "找不到 go，请先安装 Go >= ${GO_MIN}"
  fi

  if command -v npm >/dev/null 2>&1; then
    ok "npm $(npm -v)"
  else
    bad "找不到 npm（Node.js 未安装或不在 PATH）"
  fi

  if [[ -n "$WAILS3" ]]; then
    # wails3 的 version 输出到 stderr，必须合并流再取。
    wails_ver="$("$WAILS3" version 2>&1 | head -1 | sed 's/^v//')"
    if [[ "$wails_ver" == "$WAILS_LIB_VER" ]]; then
      ok "wails3 CLI v${wails_ver}（与库版本一致）"
    else
      bad "wails3 CLI 是 ${wails_ver:-未知}，但 go.mod 用的是 v${WAILS_LIB_VER}；请执行 setup 重装匹配版本"
    fi
  elif [[ "$IGNORE_WAILS" == "1" ]]; then
    warn "找不到 wails3 CLI，setup 将安装 v${WAILS_LIB_VER}"
  else
    bad "找不到 wails3 CLI，请先执行 setup"
  fi

  if [[ "$(uname -s)" == "Darwin" ]]; then
    if xcode-select -p >/dev/null 2>&1; then
      ok "Xcode Command Line Tools（$(xcode-select -p)）"
    else
      bad "缺少 Xcode Command Line Tools：xcode-select --install"
    fi
    if command -v codesign >/dev/null 2>&1; then
      ok "codesign 可用（dmg 用 ad-hoc 签名，不需要 Developer ID 证书）"
    else
      bad "找不到 codesign"
    fi
  fi

  local d
  for d in bin release frontend; do
    if [[ -w "$ROOT/$d" ]]; then
      ok "目录可写：$d/"
    else
      bad "目录不可写：$d/"
    fi
  done

  if [[ $FAIL -ne 0 ]]; then
    echo "预检未通过，请按上面提示处理后重试。" >&2
    return 1
  fi
  echo "预检通过。"
}

usage() {
  cat <<EOF
goshell 构建脚本（当前版本 ${VERSION}）

用法：
  ./scripts/build.sh check   检查工具链与权限（其他命令会按需自动检查）
  ./scripts/build.sh setup   安装 wails3 CLI 与前端依赖（首次构建跑一次）
  ./scripts/build.sh dev     开发模式，Vite 热更新
  ./scripts/build.sh dmg     构建 + 签名 + 打包 dmg，产物在 release/
  ./scripts/build.sh clean   清理中间产物（bin/*.app、bin/*.dmg）

要求：Go >= ${GO_MIN}、Node.js/npm、wails3 v${WAILS_LIB_VER}（与库版本一致）；
      macOS 另需 Xcode Command Line Tools 与 codesign（ad-hoc 签名无需证书）。
EOF
}

case "${1:-}" in
  check)
    check
    ;;
  setup)
    IGNORE_WAILS=1
    check
    if [[ -z "$WAILS3" ]]; then
      go install "github.com/wailsapp/wails/v3/cmd/wails3@v${WAILS_LIB_VER}"
      WAILS3="$HOME/go/bin/wails3"
    fi
    (cd frontend && npm install)
    echo "依赖就绪，wails3 = $WAILS3（$("$WAILS3" version 2>&1 | head -1)）"
    ;;
  dev)
    check
    "$WAILS3" dev
    ;;
  dmg)
    check
    "$WAILS3" task darwin:package:dmg
    mkdir -p release
    cp "bin/goshell-${VERSION}-arm64.dmg" "release/"
    echo "产物：release/goshell-${VERSION}-arm64.dmg"
    ;;
  clean)
    rm -rf bin/goshell.app bin/goshell.dev.app bin/goshell.dmg
    echo "中间产物已清理"
    ;;
  ""|-h|--help|help)
    usage
    ;;
  *)
    echo "未知命令：$1" >&2
    usage >&2
    exit 2
    ;;
esac
