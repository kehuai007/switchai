#!/bin/bash
# SwitchAI Build Script
# This script builds the SwitchAI binary for Windows and Linux with embedded web assets
#
# 版本来源优先级：
#   1. VERSION_TAG 环境变量（显式覆盖，如 VERSION_TAG=v1.2.3 bash build.sh）
#   2. HEAD 上直接存在的语义化 tag（vX.Y.Z，多个时取最大）
#   3. CI 环境变量（GITHUB_REF_NAME / CI_COMMIT_TAG / TAG_NAME / BUILD_TAG）
#   4. 最近可达的 tag（HEAD 不在 tag 上时兜底，并给出警告）
# 找不到任何 tag 时默认报错，避免打出 v0.0.0 的包；
# 如需强制构建，使用 ALLOW_UNTAGGED=1 bash build.sh。

set -euo pipefail

echo "========================================"
echo "SwitchAI Build Script"
echo "========================================"
echo ""

# Check if Go is installed
if ! command -v go > /dev/null; then
    echo "ERROR: Go is not installed or not in PATH"
    exit 1
fi

# ---------- 版本 tag 解析 ----------
GIT_TAG=""

# 1) 显式覆盖
if [ -n "${VERSION_TAG:-}" ]; then
    GIT_TAG="${VERSION_TAG}"
    echo "[version] 使用 VERSION_TAG 覆盖: ${GIT_TAG}"

# 2) HEAD 上直接存在的语义化 tag（排序后取最大）
elif git rev-parse --git-dir > /dev/null 2>&1; then
    EXACT_TAGS="$(git tag --points-at HEAD 2>/dev/null \
        | grep -E '^v?[0-9]+\.[0-9]+\.[0-9]+$' \
        | sort -V || true)"
    if [ -n "$EXACT_TAGS" ]; then
        GIT_TAG="$(printf '%s\n' "$EXACT_TAGS" | tail -n 1)"
        echo "[version] HEAD 上的 tag: ${GIT_TAG}"
    fi
fi

# 3) CI 环境兜底：浅克隆常常拿不到 tag，但 CI 会提供 tag 名
if [ -z "$GIT_TAG" ]; then
    for cand in "${GITHUB_REF_NAME:-}" "${CI_COMMIT_TAG:-}" "${TAG_NAME:-}" "${BUILD_TAG:-}"; do
        if [ -n "$cand" ] && printf '%s' "$cand" | grep -qE '^v?[0-9]+\.[0-9]+\.[0-9]+$'; then
            GIT_TAG="$cand"
            echo "[version] 从 CI 环境变量识别 tag: ${GIT_TAG}"
            break
        fi
    done
fi

# 4) 最近可达 tag（HEAD 不在 tag 上）
if [ -z "$GIT_TAG" ]; then
    NEAREST="$(git describe --tags --abbrev=0 2>/dev/null || true)"
    if [ -n "$NEAREST" ]; then
        GIT_TAG="$NEAREST"
        echo "WARNING: HEAD 不在发布 tag 上，使用最近 tag: ${GIT_TAG}（页面版本可能与代码不完全对应）"
    fi
fi

# 5) 仍无 tag
if [ -z "$GIT_TAG" ]; then
    if [ "${ALLOW_UNTAGGED:-0}" = "1" ]; then
        GIT_TAG="v0.0.0"
        echo "WARNING: 未找到版本 tag，按 ALLOW_UNTAGGED=1 以 v0.0.0 构建"
    else
        echo "ERROR: 找不到版本 tag。"
        echo "  请先打 tag（git tag -a vX.Y.Z），或显式指定: VERSION_TAG=vX.Y.Z bash build.sh"
        echo "  确需无 tag 构建: ALLOW_UNTAGGED=1 bash build.sh"
        exit 1
    fi
fi

# 解析 vX.Y.Z
if ! printf '%s' "$GIT_TAG" | grep -qE '^v?[0-9]+\.[0-9]+\.[0-9]+$'; then
    echo "ERROR: 无法解析版本 tag: ${GIT_TAG}（要求 vX.Y.Z）"
    exit 1
fi
VERSION_NUM="${GIT_TAG#v}"
VERSION_MAJOR="$(printf '%s' "$VERSION_NUM" | cut -d. -f1)"
VERSION_MINOR="$(printf '%s' "$VERSION_NUM" | cut -d. -f2)"
VERSION_PATCH="$(printf '%s' "$VERSION_NUM" | cut -d. -f3)"
VERSION="v${VERSION_MAJOR}.${VERSION_MINOR}.${VERSION_PATCH}"

# commit：短 hash；工作区有未提交改动时加 -dirty，避免版本信息误导
GIT_COMMIT="$(git rev-parse --short=7 HEAD 2>/dev/null || echo "unknown")"
if git rev-parse --git-dir > /dev/null 2>&1 && [ -n "$(git status --porcelain 2>/dev/null || true)" ]; then
    GIT_COMMIT="${GIT_COMMIT}-dirty"
    echo "WARNING: 工作区有未提交改动，commit 标记为 ${GIT_COMMIT}"
fi

echo "Version: ${VERSION} (tag: ${GIT_TAG})"
echo "Commit:  ${GIT_COMMIT}"
echo ""

# Build ldflags
LDFLAGS="-s -w -X main.versionMajor=${VERSION_MAJOR} -X main.versionMinor=${VERSION_MINOR} -X main.versionPatch=${VERSION_PATCH} -X main.gitCommit=${GIT_COMMIT}"

# Create dist directory
mkdir -p dist

echo "[1/2] Building for Windows (amd64)..."
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="${LDFLAGS}" -o dist/switchai-windows-amd64.exe
echo "Windows build completed: dist/switchai-windows-amd64.exe"

echo ""
echo "[2/2] Building for Linux (amd64)..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="${LDFLAGS}" -o dist/switchai-linux-amd64
echo "Linux build completed: dist/switchai-linux-amd64"

chmod +x dist/switchai-linux-amd64 2>/dev/null || true

# ---------- 构建后校验：版本/dev commit 是否真的注入 ----------
echo ""
echo "[verify] 校验二进制内嵌版本..."
if [ "$(uname -s)" = "Linux" ] && [ -x dist/switchai-linux-amd64 ]; then
    BUILT_INFO="$(./dist/switchai-linux-amd64 -version)"
    echo "    ${BUILT_INFO}"
    if ! printf '%s' "$BUILT_INFO" | grep -q "${VERSION}"; then
        echo "ERROR: 版本校验失败：期望 ${VERSION}，实际: ${BUILT_INFO}"
        exit 1
    fi
    if ! printf '%s' "$BUILT_INFO" | grep -q "${GIT_COMMIT}"; then
        echo "ERROR: commit 校验失败：期望 ${GIT_COMMIT}，实际: ${BUILT_INFO}"
        exit 1
    fi
    echo "    ✓ version=${VERSION}, commit=${GIT_COMMIT}"
else
    echo "    跳过执行校验（当前环境无法运行 Linux 二进制）"
fi

# 构建信息落盘，便于发布/排查
cat > dist/build-info.txt <<EOF
version=${VERSION}
tag=${GIT_TAG}
commit=${GIT_COMMIT}
built_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
go_version=$(go version)
EOF

echo ""
echo "========================================"
echo "Build completed successfully!"
echo "========================================"
echo ""
echo "Output files:"
echo "  - dist/switchai-windows-amd64.exe (web assets embedded)"
echo "  - dist/switchai-linux-amd64 (web assets embedded)"
echo "  - dist/build-info.txt (version/tag/commit)"
echo ""
echo "Usage:"
echo "  Windows: switchai-windows-amd64.exe -p 7777"
echo "  Linux:   ./switchai-linux-amd64 -p 7777"
echo "  Version: ./switchai-linux-amd64 -version"
echo ""
echo "Service management:"
echo "  Install:   switchai-windows-amd64.exe -install"
echo "  Uninstall: switchai-windows-amd64.exe -uninstall"
echo ""
