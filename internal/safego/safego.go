// Package safego 提供带 panic 兜底的 goroutine 启动器。
//
// 背景: 单进程部署下, 任何一个后台 goroutine 的 panic 都会让整个进程退出
// (监控/CI-CD/数据库管理/日志监控一起挂)。net/http 只会兜住 handler 自己
// 所在 goroutine 的 panic; handler 里 `go func(){...}()` 出去的那些不受保护。
// 用 safego.Go 包一层, panic 只记日志+堆栈, 不影响进程。
package safego

import (
	"log"
	"runtime/debug"
)

// Go 启动一个受保护的 goroutine: 发生 panic 时记录堆栈并吞掉。
func Go(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[panic] goroutine recovered: %v\n%s", r, debug.Stack())
			}
		}()
		fn()
	}()
}
