# examples/linux — Linux 平台 libp2p.so 使用指南

本目录提供在 **Linux** 上构建和使用 `libp2p.so` 共享库的完整流程与示例入口。

## 1. 构建共享库

前置条件：Go 1.23+、gcc（`apt install golang gcc` 或对应发行版等价命令）。

```bash
# 方式一：项目根目录的统一构建脚本（在 Linux 原生运行时自动产出 so）
bash scripts/build-all.sh        # 产出 dist/libp2p-linux-amd64.so（按本机架构）

# 方式二：本目录 Makefile（推荐，含后续链接与示例编译）
cd examples/linux
make so        # 构建 dist/libp2p-linux-<arch>.so（arch: amd64/arm64/…）
make link      # 创建 libp2p.so -> dist 产物的软链，供动态链接器/ctypes/JNA 使用
```

构建产物：
- `dist/libp2p-linux-amd64.so`（x86_64）或 `dist/libp2p-linux-arm64.so`（aarch64）
- `dist/libp2p-*.generated.h`：go 自动生成头（仅核对用）
- `dist/libp2p-*.h`：稳定 public header（与 `cgo/p2p.h` 一致）

> 交叉编译：Windows/Mac 上无法直接用本机 gcc 交叉出 Linux so（CGO 需要 Linux C 工具链）。
> 有交叉工具链时（`x86_64-linux-gnu-gcc` / `aarch64-linux-gnu-gcc`）`build-all.sh` 会自动产出；
> 或 `zig cc` 方案：`CC="zig cc -target x86_64-linux-gnu" GOOS=linux GOARCH=amd64 CGO_ENABLED=1 go build -buildmode=c-shared ...`。

## 2. 各语言加载方式

### C / C++（动态链接）

```bash
make c     # 编译 demo_c（源码 demo_linux.c，链接 -lp2p）
./demo_c 127.0.0.1:9000   # 仅注册/上线/收事件；主动连接见 ../c/demo.c
```

或运行时手动指定库路径（不创建软链时）：

```bash
LD_LIBRARY_PATH=../../dist ./demo_c ...
```

### Python（ctypes，无需编译）

```bash
make python
# 等价于：
LIBP2P_SO=./libp2p.so python3 ../python/dll_demo.py 127.0.0.1:9000 <对端ID> <对端KEY>
```

`dll_demo.py` 默认按平台找 `p2p.dll`/`libp2p.so`；设置 `LIBP2P_SO` 环境变量可指向任意路径的 so。

### Java（JNA）

```bash
make java
# 编译：
javac -cp jna.jar -d . ../java/Demo.java   # -d . 把 class 生成到当前目录，与运行 -cp 一致
# 运行（jna.library.path 指向 so 所在目录）：
java -cp .:jna.jar -Djna.library.path=. -Djna.encoding=UTF-8 Demo 127.0.0.1:9000 <对端ID> <对端KEY>
```

### Go（可直接 import 源码，无需 so）

Go 使用方不需要共享库——直接引用本仓库 `pkg/api`（见 `examples/go/demo.go`）。

## 3. 运行时注意事项

- **防火墙**：允许 UDP 端口（默认 9000）入站，否则打洞/信令不通。
- **ldconfig（可选）**：把 so 目录加入 `/etc/ld.so.conf.d/` 并 `ldconfig` 后，无需 `LD_LIBRARY_PATH`。
- **架构匹配**：加载的 so 必须与宿主程序位数一致（x86_64 程序加载 amd64 so，ARM64 程序加载 arm64 so）。
- **调试加载问题**：`ldd demo_c` 查看依赖解析；`nm -D libp2p.so | grep p2p_` 确认导出符号。

## 4. 事件结构 ABI（与 Windows DLL 相同）

`p2p_event` 在 Linux 64 位下布局为：`num3@72 num4@80`，总长 88 字节（32 位为 64/72/80，一般不适用于 Linux）。
C 示例中的 `_Static_assert` 会在编译期校验。
