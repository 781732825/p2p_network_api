#!/bin/bash
# 交叉编译全部平台的 p2pserver / p2pnode
# 产物输出到 dist/ 目录，文件名带平台后缀。
set -e
cd "$(dirname "$0")/.."

OUT=dist
rm -rf "$OUT"
mkdir -p "$OUT"
# 版本信息注入（`-version` 与 /healthz 展示）。优先用 git 描述，无 git 时退化为日期。
VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
COMMIT="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || echo '')}"
BUILD_TIME="${BUILD_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -X p2p/pkg/buildinfo.Version=$VERSION -X p2p/pkg/buildinfo.Commit=$COMMIT -X p2p/pkg/buildinfo.BuildTime=$BUILD_TIME"

# ABI contract check: wrapper names are public p2p_* names; *_impl names are
# internal cgo entry points and must never appear in the maintained header.
PYTHON_BIN=""
if command -v python3 >/dev/null 2>&1; then
    PYTHON_BIN=$(command -v python3)
elif command -v python >/dev/null 2>&1; then
    PYTHON_BIN=$(command -v python)
fi
if [ -n "$PYTHON_BIN" ]; then
    "$PYTHON_BIN" scripts/check-abi.py
else
    echo "警告：未找到 Python，跳过静态 ABI 检查"
fi

# 参数: GOOS GOARCH 输出后缀 文件扩展名 附加环境(如 GOARM=7)
build() {
    local goos=$1 goarch=$2 label=$3 ext=$4 extra=${5:-}
    echo "==> $goos/$goarch ${extra}"
    if [ -n "$extra" ]; then
        env $extra GOOS=$goos GOARCH=$goarch CGO_ENABLED=0 \
            go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/p2pserver-$label$ext" ./cmd/p2pserver
        env $extra GOOS=$goos GOARCH=$goarch CGO_ENABLED=0 \
            go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/p2pnode-$label$ext" ./cmd/p2pnode
    else
        env GOOS=$goos GOARCH=$goarch CGO_ENABLED=0 \
            go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/p2pserver-$label$ext" ./cmd/p2pserver
        env GOOS=$goos GOARCH=$goarch CGO_ENABLED=0 \
            go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/p2pnode-$label$ext" ./cmd/p2pnode
    fi
}

# Windows
build windows amd64 windows-amd64 .exe
build windows 386   windows-386   .exe
build windows arm64 windows-arm64 .exe

# Linux（arm 为 32 位 ARMv7，兼容树莓派 2+ 等常见板子；arm64 为 64 位）
build linux amd64 linux-amd64 ""
build linux 386   linux-386   ""
build linux arm   linux-arm   "" "GOARM=7"
build linux arm64 linux-arm64 ""

# Linux 共享库 libp2p-<label>.so（cgo c-shared）。
# CGO 交叉编译 Linux so 需要对应目标平台的 C 交叉工具链
#（amd64: x86_64-linux-gnu-gcc / musl-gcc；arm64: aarch64-linux-gnu-gcc），
# Windows 上通常没有，脚本检测不到时跳过；在 Linux 原生环境运行本脚本
# 会自动产出 libp2p-linux-<本机架构>.so（也可用 examples/linux/Makefile）。
linux_so() {
    local goarch=$1 cc=$2 label=$3
    if command -v "$cc" >/dev/null 2>&1; then
        echo "==> linux/$goarch so (c-shared, CC=$cc)"
        CC="$cc" GOOS=linux GOARCH=$goarch CGO_ENABLED=1 \
            go build -buildmode=c-shared -o "$OUT/libp2p-$label.so" ./cgo
        mv "$OUT/libp2p-$label.h" "$OUT/libp2p-$label.generated.h"
        cp cgo/p2p.h "$OUT/libp2p-$label.h"
        return
    fi
    # 本机架构回退：在 Linux 原生环境（apt install golang gcc 即可）直接用系统 gcc。
    # 仅当本机就是目标架构时才回退——本机 gcc 无法为其他架构产出 Linux so。
    local native_label=""
    case "$(go env GOOS 2>/dev/null)$( [ "$(go env GOARCH 2>/dev/null)" = "$goarch" ] && echo /native )" in
        linux/native)
            case "$goarch" in
                amd64) native_label=linux-amd64 ;;
                arm64) native_label=linux-arm64 ;;
            esac
            ;;
    esac
    if [ -n "$native_label" ] && [ "$native_label" = "$label" ] && command -v gcc >/dev/null 2>&1; then
        echo "==> linux/$goarch so (c-shared, CC=系统 gcc 本机构建)"
        CC=gcc GOOS=linux GOARCH=$goarch CGO_ENABLED=1 \
            go build -buildmode=c-shared -o "$OUT/libp2p-$label.so" ./cgo
        mv "$OUT/libp2p-$label.h" "$OUT/libp2p-$label.generated.h"
        cp cgo/p2p.h "$OUT/libp2p-$label.h"
    else
        echo "跳过 linux/$goarch so：未找到交叉工具链 $cc（Linux 原生或装交叉 gcc 后自动产出）"
    fi
}
linux_so amd64 x86_64-linux-gnu-gcc linux-amd64
linux_so amd64 musl-gcc linux-amd64-musl
linux_so arm64 aarch64-linux-gnu-gcc linux-arm64

# Windows DLL（需要 PATH 中有 MinGW-w64 gcc；缺失则跳过）
# 注意：必须把 C:\msys64\mingw64\bin 放到 PATH 最前——否则 Git 自带的
# Git\mingw64\bin 中的旧版运行时 DLL 会被 cc1.exe 误加载，触发
# STATUS_ENTRYPOINT_NOT_FOUND 静默失败（表现为 "cgo.exe: exit status 2"）。
if command -v gcc >/dev/null 2>&1; then
    echo "==> windows/amd64 DLL (c-shared)"
    PATH="/c/msys64/mingw64/bin:$PATH" CC=/c/msys64/mingw64/bin/gcc.exe \
        GOOS=windows GOARCH=amd64 CGO_ENABLED=1 \
        go build -buildmode=c-shared -o "$OUT/p2p-windows-amd64.dll" ./cgo
    mv "$OUT/p2p-windows-amd64.h" "$OUT/p2p-windows-amd64.generated.h"
    cp cgo/p2p.h "$OUT/p2p-windows-amd64.h"
else
    echo "跳过 DLL：未找到 gcc（MinGW-w64）"
fi

# 32 位 DLL（易语言等 32 位宿主用；需要 C:\msys64\mingw32 的 i686 gcc）
# 导出为 __stdcall（见 cgo/exports_stdcall.c）；-Wl,--kill-at 去掉 @N 装饰，
# 易语言按 "p2p_xxx" 名称加载。
if [ -x /c/msys64/mingw32/bin/gcc.exe ]; then
    echo "==> windows/386 DLL (c-shared, 32 位 stdcall，易语言用)"
    PATH="/c/msys64/mingw32/bin:$PATH" CC=/c/msys64/mingw32/bin/gcc.exe \
        GOOS=windows GOARCH=386 CGO_ENABLED=1 \
        go build -ldflags '-extldflags "-Wl,--kill-at"' \
        -buildmode=c-shared -o "$OUT/p2p-windows-386.dll" ./cgo
    mv "$OUT/p2p-windows-386.h" "$OUT/p2p-windows-386.generated.h"
    cp cgo/p2p.h "$OUT/p2p-windows-386.h"
else
    echo "跳过 32 位 DLL：未找到 C:\\msys64\\mingw32\\bin\\gcc.exe（pacman -S mingw-w64-i686-gcc 安装）"
fi

echo
echo "产物列表:"
ls -lh "$OUT" | awk '{printf "%-36s %s\n", $9, $5}'
