#!/usr/bin/env bash
# 事务化安装一个本地 macOS .app 到 /Applications。
#
# 用法：
#   bash scripts/install-macos-app-bundle.sh <new.app> [--version X]
#
# 保证：
#   1. 先校验新 bundle 可执行文件、Info.plist 和架构；
#   2. 旧 App 完整复制为带时间戳的备份；
#   3. 用同卷 rename 原子切换，不在 /Applications 里原地覆盖；
#   4. 启动后等待 /__app/version 返回目标版本；
#   5. 启动/探活失败时自动恢复旧 bundle 并启动；
#   6. 加锁，禁止两个安装实例并发。
set -euo pipefail

log() { printf '[app-install] %s\n' "$*"; }
fail() { printf '[app-install] error: %s\n' "$*" >&2; exit 1; }

NEW_APP=""
VERSION="${GATEWAY_APP_VERSION:-}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      [[ $# -ge 2 ]] || fail "--version 缺少值"
      VERSION="$2"
      shift 2
      ;;
    --version=*)
      VERSION="${1#--version=}"
      shift
      ;;
    *)
      [[ -z "$NEW_APP" ]] || fail "多余的参数: $1"
      NEW_APP="$1"
      shift
      ;;
  esac
done
TARGET="/Applications/LLM Protocol Gateway.app"
ADDR="${LPG_INSTALL_ADDR:-127.0.0.1:18093}"
WAIT_SECONDS="${LPG_INSTALL_WAIT_SECONDS:-120}"
LOCK_DIR="${TMPDIR:-/tmp}/llm-protocol-gateway-app-install.lock"

[[ -n "$NEW_APP" ]] || fail "用法: $0 <new.app> [--version X]"
[[ -d "$NEW_APP" ]] || fail "新 App 不存在: $NEW_APP"
[[ -x "$NEW_APP/Contents/MacOS/LLM Protocol Gateway" ]] || fail "新 App 缺少可执行文件"

NEW_VERSION="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$NEW_APP/Contents/Info.plist" 2>/dev/null || true)"
[[ -n "$NEW_VERSION" ]] || fail "新 App 的 Info.plist 缺少 CFBundleShortVersionString"
if [[ -n "$VERSION" && "$VERSION" != "$NEW_VERSION" ]]; then
  fail "版本不一致：参数=${VERSION}，bundle=${NEW_VERSION}"
fi
VERSION="$NEW_VERSION"

mkdir -p "$LOCK_DIR"
if ! mkdir "$LOCK_DIR/data" 2>/dev/null; then
  fail "另一个 App 安装实例正在运行: $LOCK_DIR"
fi
cleanup_lock() { rmdir "$LOCK_DIR/data" 2>/dev/null || true; rmdir "$LOCK_DIR" 2>/dev/null || true; }
trap cleanup_lock EXIT

stamp="$(date +%Y%m%d-%H%M%S)"
backup="$TARGET.backup-$stamp"
staged="/Applications/LLM Protocol Gateway.app.staged-$stamp"

wait_healthy() {
  local expected="$1"
  local deadline=$((SECONDS + WAIT_SECONDS))
  while (( SECONDS < deadline )); do
    local body
    body="$(curl -fsS --max-time 3 "http://$ADDR/__app/version" 2>/dev/null || true)"
    if [[ -z "$expected" ]]; then
      [[ -n "$body" ]] && return 0
    elif [[ "$body" == *'"version":"'"$expected"'"'* ]]; then
      return 0
    fi
    sleep 1
  done
  return 1
}

start_app() {
  open -a "$TARGET" >/dev/null 2>&1 || true
}

stop_app_processes() {
  # 只停当前 /Applications 下的常规进程，不按模糊 PID 杀开发进程。
  local pids
  pids="$(pgrep -f '^/Applications/LLM Protocol Gateway\.app/Contents/MacOS/LLM Protocol Gateway$' || true)"
  if [[ -n "$pids" ]]; then
    kill -TERM $pids 2>/dev/null || true
    for _ in $(seq 1 30); do
      pgrep -f '^/Applications/LLM Protocol Gateway\.app/Contents/MacOS/LLM Protocol Gateway$' >/dev/null 2>&1 || return 0
      sleep 0.2
    done
  fi
}

log "准备安装版本 ${VERSION}"
log "备份现有 App -> $backup"
if [[ -d "$TARGET" ]]; then
  cp -a "$TARGET" "$backup"
else
  log "当前没有已安装 App，跳过备份"
fi

log "复制新 App 到同卷暂存目录"
ditto "$NEW_APP" "$staged"
# macOS 自带 xattr 没有递归参数；逐个条目清理 quarantine，缺失属性时忽略。
find "$staged" -exec xattr -d com.apple.quarantine {} + 2>/dev/null || true

log "停止旧 App"
stop_app_processes

log "原子切换 bundle"
if [[ -d "$TARGET" ]]; then
  mv "$TARGET" "$TARGET.previous-$stamp"
fi
mv "$staged" "$TARGET"

log "启动新 App"
start_app
if wait_healthy "$VERSION"; then
  log "安装成功：${TARGET} 版本 ${VERSION}"
  log "旧版本备份：${backup}"
  exit 0
fi

log "新版本未在 ${WAIT_SECONDS}s 内健康启动，自动回滚"
stop_app_processes
if [[ -d "$backup" ]]; then
  mv "$TARGET" "$TARGET.failed-$stamp" 2>/dev/null || true
  mv "$backup" "$TARGET"
  start_app
  if wait_healthy ""; then
    fail "新版本 ${VERSION} 启动失败，已回滚并恢复服务"
  fi
  fail "新版本 ${VERSION} 启动失败，回滚后服务仍未恢复；备份在 ${backup}"
fi
fail "新版本 ${VERSION} 启动失败，且没有可用备份"
