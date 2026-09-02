# Makefile — 在 Linux 上构建 libp2p.so 并编译/运行各语言示例。
#
# 快速开始（在本目录执行）：
#   make so          # 构建本机架构的 libp2p.so（cgo 需要 gcc）
#   make link        # 软链到 examples/linux/ 供示例加载
#   make c           # 编译并运行 C 示例
#   make cpp         # 编译并运行 C++ 示例
#   make python      # 运行 Python 示例（直接加载 .so，无需编译）
#   make java        # 编译并运行 Java 示例（需 jna.jar）
#
# 前提：已安装 Go 1.23+ 与 gcc（apt install golang gcc / yum install golang gcc）。

GO     ?= go
CC     ?= gcc
CXX    ?= g++
# 服务器地址（按需修改，示例运行参数的第一项）
SERVER ?= 127.0.0.1:9000

# 架构标签：x86_64 → linux-amd64，aarch64 → linux-arm64
ARCH := $(shell uname -m)
ifeq ($(ARCH),x86_64)
  SO_LABEL := linux-amd64
else ifeq ($(ARCH),aarch64)
  SO_LABEL := linux-arm64
else
  SO_LABEL := linux-$(ARCH)
endif
ROOT := $(abspath $(CURDIR)/../..)
SO   := $(ROOT)/dist/libp2p-$(SO_LABEL).so

.PHONY: all so link c cpp python java clean

all: so link

# 在项目根目录构建共享库（cgo 需要 gcc）
so:
	cd "$(ROOT)" && CGO_ENABLED=1 $(GO) build -buildmode=c-shared \
		-o dist/libp2p-$(SO_LABEL).so ./cgo
	@# go 会顺带生成 libp2p-*.h；发布以人工维护的 cgo/p2p.h 为准
	@mv -f "$(ROOT)/dist/libp2p-$(SO_LABEL).h" "$(ROOT)/dist/libp2p-$(SO_LABEL).generated.h" 2>/dev/null || true
	@cp "$(ROOT)/cgo/p2p.h" "$(ROOT)/dist/libp2p-$(SO_LABEL).h"
	@echo "已构建 $(SO)"

# 让动态链接器能找到 libp2p.so：示例目录内放一个 libp2p.so 软链
link:
	ln -sf "$(SO)" libp2p.so
	@echo "已创建 libp2p.so -> $(SO)"

# C 示例：直接链接共享库（-rpath $ORIGIN 使运行时在可执行文件所在目录找 .so）
c: link
	$(CC) demo_linux.c -o demo_c -L. -lp2p -I"$(ROOT)/cgo" -Wl,-rpath,'$$ORIGIN'
	@echo "运行: ./demo_c $(SERVER) <对端ID> <对端KEY>   （先运行 make so 并启动 p2pserver）"

# C++ 示例（C++17：示例用到 static_assert/结构化绑定等特性）
cpp: link
	$(CXX) ../cpp/demo.cpp -o demo_cpp -L. -lp2p -I"$(ROOT)/cgo" -std=c++17 -Wl,-rpath,'$$ORIGIN'
	@echo "运行: ./demo_cpp $(SERVER) <对端ID> <对端KEY>"

# Python 示例：ctypes 直接加载 libp2p.so（无需编译）
python: link
	@echo "运行: LIBP2P_SO=./libp2p.so python3 ../python/dll_demo.py $(SERVER) <对端ID> <对端KEY>"

# Java 示例：需要 jna.jar（https://github.com/java-native-access/jna）
# javac 用 -d . 把 class 生成到当前目录，与运行时 -cp 一致
java: link
	@echo "编译: javac -cp jna.jar -d . ../java/Demo.java"
	@echo "运行: java -cp .:jna.jar -Djna.library.path=. -Djna.encoding=UTF-8 Demo $(SERVER) <对端ID> <对端KEY>"

clean:
	rm -f demo_c demo_cpp libp2p.so
