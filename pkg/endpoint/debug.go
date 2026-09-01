package endpoint

import (
	"fmt"
	"os"
)

// 调试开关（环境变量 P2P_DEBUG_STREAM 非空时启用），用于流端点排障。
var debugStream = os.Getenv("P2P_DEBUG_STREAM") != ""

func streamDebugf(format string, args ...any) {
	if debugStream {
		fmt.Fprintf(os.Stderr, "[STREAM] "+format+"\n", args...)
	}
}
