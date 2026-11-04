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
# 版本注入与 -s -w 分开：c-shared 产物统一加 -s -w（Windows 上是必须的，
# 见下方 DLL 注释；其它平台是一致性与体积），
# 但它的 --kill-at 等 extldflags 与普通二进制不同，不能整串复用。
VERSION_LDFLAGS="-X p2p/pkg/buildinfo.Version=$VERSION -X p2p/pkg/buildinfo.Commit=$COMMIT -X p2p/pkg/buildinfo.BuildTime=$BUILD_TIME"
LDFLAGS="-s -w $VERSION_LDFLAGS"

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
            go build -buildmode=c-shared -ldflags "-s -w $VERSION_LDFLAGS" -o "$OUT/libp2p-$label.so" ./cgo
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
            go build -buildmode=c-shared -ldflags "-s -w $VERSION_LDFLAGS" -o "$OUT/libp2p-$label.so" ./cgo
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
# 定位可用的 64 位 MinGW gcc。
# 关键是**必须验证目标的 target triple 是 mingw**：在 Linux 上 `command -v gcc`
# 命中的是原生 gcc（x86_64-linux-gnu），拿它编 GOOS=windows 会在
# `#include <windows.h>` 处硬失败，而脚本会因 `set -e` 直接退出——
# 后半段的运行时加载核对根本跑不到（实测在 Debian 上整份构建在 DLL 步骤中断）。
# 本机（Windows）上 gcc 本身就是 mingw，`-dumpmachine` 也返回 mingw triple。
WIN64_CC=""
for cand in /c/msys64/mingw64/bin/gcc.exe x86_64-w64-mingw32-gcc; do
    if command -v "$cand" >/dev/null 2>&1; then
        if "$cand" -dumpmachine 2>/dev/null | grep -qi 'mingw'; then
            WIN64_CC=$cand
            break
        fi
    fi
done
if [ -z "$WIN64_CC" ] && command -v gcc >/dev/null 2>&1; then
    # 只有 target 确实是 mingw 时才用 gcc（Windows 原生环境）
    if gcc -dumpmachine 2>/dev/null | grep -qi 'mingw'; then
        WIN64_CC=$(command -v gcc)
    fi
fi

if [ -n "$WIN64_CC" ]; then
    echo "==> windows/amd64 DLL (c-shared, CC=$WIN64_CC)"
    # -s -w 在 Windows 上是**必须**的（PE 特有：不剥离时 cgo 产物里
    # DWARF 调试段的虚拟地址会被算到远超 SizeOfImage 的范围
    #（实测 section VA=0x56640000 vs SizeOfImage=0x279000），
    # Windows 判定 ERROR_BAD_EXE_FORMAT(193) 直接拒绝 LoadLibrary。
    # 症状极具迷惑性：静态 ABI 检查通过、导出表正确、文件完整，
    # 但任何宿主都加载不了。scripts/check-abi.py 现在会检查这一点。
    env PATH="$(dirname "$WIN64_CC"):$PATH" CC="$WIN64_CC" \
        GOOS=windows GOARCH=amd64 CGO_ENABLED=1 \
        go build -buildmode=c-shared -ldflags "-s -w $VERSION_LDFLAGS" \
        -o "$OUT/p2p-windows-amd64.dll" ./cgo
    mv "$OUT/p2p-windows-amd64.h" "$OUT/p2p-windows-amd64.generated.h"
    cp cgo/p2p.h "$OUT/p2p-windows-amd64.h"

    # 生成 .def + 导入库：给"用 -lp2p 链接"的宿主（C/C++ 示例、Makefile）。
    #
    # 为什么必须有：MinGW 链接 DLL 需要导入库 .a，没有它 `gcc demo.c -L. -lp2p`
    # 会报 `undefined reference to p2p_last_error`——而示例头注释正是这么写的。
    # 只有走运行时 LoadLibrary/dlopen 的宿主（Python ctypes / Java JNA /
    # C# P/Invoke / 易语言）不需要导入库，所以这个缺口长期没被发现。
    #
    # .def 从 DLL 导出表反推（objdump），再经 dlltool 生成 .a。
    # 用 objdump 而不是手工维护导出清单：清单会随导出增删而腐烂。
    if command -v dlltool >/dev/null 2>&1 && command -v objdump >/dev/null 2>&1; then
        if objdump -p "$OUT/p2p-windows-amd64.dll" 2>/dev/null \
            | grep -oE '\] p2p_[A-Za-z0-9_]+$' \
            | sed 's/^] //' | grep -v '_impl$' > "$OUT/.exports.tmp" 2>/dev/null \
            && [ -s "$OUT/.exports.tmp" ]; then
            {
                echo "LIBRARY p2p.dll"
                echo "EXPORTS"
                cat "$OUT/.exports.tmp"
            } > "$OUT/p2p-windows-amd64.def"
            # 文件名必须是 libp2p.a：GNU ld 的 `-l<name>` 只找 lib<name>.a，
            # 生成 libp2p-windows-amd64.a 时 `gcc demo.c -L. -lp2p` 依然找不到
            # （实测过一次：导入库生成了，链接还是 undefined reference）。
            dlltool -d "$OUT/p2p-windows-amd64.def" \
                    -l "$OUT/libp2p.a" --dllname p2p.dll 2>/dev/null \
                && echo "    导入库：libp2p.a（$(wc -l < "$OUT/.exports.tmp") 个导出）" \
                || echo "    警告：dlltool 生成导入库失败，用 -lp2p 链接的宿主将无法构建"
            # 运行时也按短名找：宿主写的是 "p2p.dll"，带平台后缀的名字加载不到。
            cp -f "$OUT/p2p-windows-amd64.dll" "$OUT/p2p.dll" 2>/dev/null || true
            rm -f "$OUT/.exports.tmp"
        else
            echo "    警告：无法从 DLL 导出表生成 .def"
        fi
    else
        echo "    跳过导入库：未找到 dlltool/objdump（-lp2p 链接将不可用）"
    fi
else
    echo "跳过 DLL：未找到 64 位 gcc（MinGW-w64）"
fi

# 32 位 DLL（易语言等 32 位宿主用；需要 C:\msys64\mingw32 的 i686 gcc）
# 导出为 __stdcall（见 cgo/exports_stdcall.c）；-Wl,--kill-at 去掉 @N 装饰，
# 易语言按 "p2p_xxx" 名称加载。
if [ -x /c/msys64/mingw32/bin/gcc.exe ]; then
    echo "==> windows/386 DLL (c-shared, 32 位 stdcall，易语言用)"
    PATH="/c/msys64/mingw32/bin:$PATH" CC=/c/msys64/mingw32/bin/gcc.exe \
        GOOS=windows GOARCH=386 CGO_ENABLED=1 \
        go build -ldflags "-s -w -extldflags '-Wl,--kill-at' $VERSION_LDFLAGS" \
        -buildmode=c-shared -o "$OUT/p2p-windows-386.dll" ./cgo
    mv "$OUT/p2p-windows-386.h" "$OUT/p2p-windows-386.generated.h"
    cp cgo/p2p.h "$OUT/p2p-windows-386.h"
else
    echo "跳过 32 位 DLL：未找到 C:\\msys64\\mingw32\\bin\\gcc.exe（pacman -S mingw-w64-i686-gcc 安装）"
fi

# 运行时加载核对：静态检查（check-abi.py）只比对文本，看不出"能编译但
# 加载不了"。这里真的 dlopen/LoadLibrary 一次，逐个核对 33 个导出。
#
# 唯一能抓住这两个陷阱的办法：
#   1. Windows：c-shared 不加 -s -w → DWARF 段 VA 超出 SizeOfImage
#      → ERROR_BAD_EXE_FORMAT(193)，PE 头和导出表却全部正常
#   2. 交叉编译的 .so 依赖宿主机没有的运行时（如 musl 版在 glibc 机器上
#      缺 /lib/ld-musl-*.so），静态 nm/objdump 完全看不出来
#
# 只在两种情况跳过，而且都要说明原因（静默跳过会让人以为“核对过了”）：
#
# 1. 架构不符：32 位产物在 64 位宿主上必然失败
# 2. musl 产物：它的 NEEDED 是 `libc.so`，而 glibc 的
#    /lib/x86_64-linux-gnu/libc.so 是**链接脚本不是 ELF**，默认路径下必然报
#    “invalid ELF header”。这不是产物坏了——把 musl 的库目录加进
#    LD_LIBRARY_PATH 后它能正常加载（已在 Debian 13 实测）。
#    所以对 musl 产物**不能默默跳过**：它只是个容易误判的场景，
#    这里尝试带上 musl 库路径重试，失败才算真问题。
verify_lib() {
    local lib=$1 label=$2 arch=$3
    [ -f "$lib" ] || return 0
    case "$lib" in *.h|*.generated.h) return 0 ;; esac

    local host_goarch lib_goarch
    host_goarch=$(go env GOARCH 2>/dev/null)
    case "$arch" in
        amd64|x86_64) lib_goarch=amd64 ;;
        386|i686|x86) lib_goarch=386 ;;
        arm64|aarch64) lib_goarch=arm64 ;;
        arm|armv7) lib_goarch=arm ;;
        *) lib_goarch=$arch ;;
    esac

    if [ "$lib_goarch" != "$host_goarch" ]; then
        echo "    跳过加载核对：$label（需在 $arch 平台运行）"
        return 0
    fi

    # musl 产物：先按默认路径试，再带上 musl 库目录重试
    local out ok=0
    if out=$("$ABI_CHK" "$lib" 2>&1); then
        ok=1
    else
        case "$label" in
            *musl*)
                local musl_lib
                for musl_lib in /usr/lib/x86_64-linux-musl /usr/lib/musl/lib /lib/musl; do
                    if [ -d "$musl_lib" ]; then
                        if out=$(LD_LIBRARY_PATH="$musl_lib" "$ABI_CHK" "$lib" 2>&1); then
                            ok=1
                            echo "    （musl 产物需 LD_LIBRARY_PATH=$musl_lib，非缺陷）"
                        fi
                        break
                    fi
                done
                ;;
        esac
    fi

    if [ "$ok" != 1 ]; then
        echo "$out" >&2
        echo "    错误：$label 无法加载（见上）" >&2
        return 1
    fi
    echo "$out"
    return 0
}

if command -v gcc >/dev/null 2>&1; then
    ABI_CHK="$OUT/.abi_load_check"
    case "$(go env GOOS 2>/dev/null)" in
        windows) ABI_CHK="$ABI_CHK.exe" ;;
    esac
    if gcc -Wall -Wextra scripts/abi_load_check.c -o "$ABI_CHK" 2>/dev/null; then
        echo
        echo "==> 运行时核对共享库（加载 + 33 个导出）"
        verify_lib "$OUT/p2p-windows-amd64.dll" windows-amd64 amd64 || exit 1
        verify_lib "$OUT/p2p-windows-386.dll"   windows-386   386   || exit 1
        verify_lib "$OUT/libp2p-linux-amd64.so" linux-amd64   amd64 || exit 1
        verify_lib "$OUT/libp2p-linux-386.so"   linux-386     386   || exit 1
        verify_lib "$OUT/libp2p-linux-arm.so"   linux-arm     arm   || exit 1
        verify_lib "$OUT/libp2p-linux-arm64.so" linux-arm64   arm64 || exit 1
        verify_lib "$OUT/libp2p-linux-amd64-musl.so" linux-amd64-musl amd64 || exit 1
        verify_lib "$OUT/libp2p-macos-amd64.dylib" macos-amd64 amd64 || exit 1
        verify_lib "$OUT/libp2p-macos-arm64.dylib" macos-arm64 arm64 || exit 1
        rm -f "$ABI_CHK"
    else
        echo "跳过运行时加载核对：无法编译 scripts/abi_load_check.c"
    fi
else
    echo
    echo "跳过运行时加载核对：未找到 C 编译器"
fi

echo
echo "产物列表:"
ls -lh "$OUT" | awk '{printf "%-36s %s\n", $9, $5}'
