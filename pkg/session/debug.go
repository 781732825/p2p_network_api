package session

import (
	"fmt"
	"os"
)

// 调试开关（环境变量 P2P_DEBUG_HS 非空时启用），用于握手流程排障。
var debugHS = os.Getenv("P2P_DEBUG_HS") != ""

func hsDebugf(format string, args ...any) {
	if debugHS {
		fmt.Fprintf(os.Stderr, "[HS] "+format+"\n", args...)
	}
}
