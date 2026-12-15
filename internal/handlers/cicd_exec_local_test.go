package handlers

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestCicdExecLocal_OutputNotTruncated cicdExecLocal 必须收全子进程 stdout/stderr,
// 不能因先 cmd.Wait() 关闭管道而截断尾部输出(10-01 真机回归)。
func TestCicdExecLocal_OutputNotTruncated(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("无 sh, 跳过")
	}
	var lines []string
	rc, err := cicdExecLocal(context.Background(), "", "for i in 1 2 3 4 5; do echo out-$i; echo err-$i >&2; done", nil, func(l string) { lines = append(lines, l) })
	if err != nil || rc != 0 {
		t.Fatalf("rc=%d err=%v", rc, err)
	}
	got := strings.Join(lines, "\n")
	for i := 1; i <= 5; i++ {
		if !strings.Contains(got, "out-"+string(rune('0'+i))) || !strings.Contains(got, "err-"+string(rune('0'+i))) {
			t.Fatalf("输出被截断, 缺 out/err-%d: %q", i, got)
		}
	}
}

// TestCicdExecLocal_BackgroundChildDoesNotHang 步骤里 `&` 起的后台进程继承 stdout 时,
// wg.Wait() 不能永远挂住(WaitDelay 兜底)。
func TestCicdExecLocal_BackgroundChildDoesNotHang(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("无 sh, 跳过")
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		_, _ = cicdExecLocal(context.Background(), "", "echo hi; sleep 30 & echo done", nil, func(string) {})
		close(done)
	}()
	select {
	case <-done:
		if d := time.Since(start); d > 20*time.Second {
			t.Fatalf("耗时过长: %v", d)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("后台子进程继承了 stdout, cicdExecLocal 挂死")
	}
}
