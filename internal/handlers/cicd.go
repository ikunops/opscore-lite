package handlers

// CI/CD 流水线模块 HTTP 层: 引擎见 internal/cicd, 本文件只做
// 参数校验(白名单正则)/分发/响应封装, 与其他模块写操作安全管线一致。

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"opscore/internal/cicd"
	"opscore/internal/safego"
)

var cicdEngine *cicd.Engine

// InitCicd 注入引擎(main.go 构造后调用)
func InitCicd(e *cicd.Engine) { cicdEngine = e }

// ── 校验白名单 ──────────────────────────────────────────────

var (
	reCicdName   = regexp.MustCompile(`^[^<>{}\r\n]{1,64}$`)
	reCicdID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	reCicdNotify = regexp.MustCompile(`^$|^https?://\S+$`)
)

func cicdValidatePipeline(p *cicd.Pipeline) string {
	if !reCicdName.MatchString(strings.TrimSpace(p.Name)) {
		return "流水线名称无效(1-64 字符, 不含 <>{})"
	}
	if len(p.Description) > 256 {
		return "描述过长(≤256 字符)"
	}
	if p.TimeoutMin < 0 || p.TimeoutMin > 1440 {
		return "整体超时无效(0-1440 分钟)"
	}
	if p.MaxRuns != 0 && (p.MaxRuns < 5 || p.MaxRuns > 500) {
		return "历史保留条数无效(5-500)"
	}
	if !reCicdNotify.MatchString(p.NotifyURL) {
		return "通知 URL 无效(需 http/https 或留空)"
	}
	switch p.NotifyChannel {
	case "", "dingtalk", "feishu", "wecom":
	default:
		return "通知渠道无效(支持 dingtalk/feishu/wecom 或留空)"
	}
	if p.NotifyChannel != "" && p.NotifyURL == "" {
		return "选择通知渠道后需填写通知地址"
	}
	if p.Source.RepoID != "" && !reCicdID.MatchString(p.Source.RepoID) {
		return "代码仓库引用无效"
	}
	if len(p.Source.Branch) > 64 {
		return "分支名过长(≤64 字符)"
	}
	if p.RegistryID != "" && !reCicdID.MatchString(p.RegistryID) {
		return "镜像仓库引用无效"
	}
	if p.KubeCredID != "" && !reCicdID.MatchString(p.KubeCredID) {
		return "kubeconfig 凭据引用无效"
	}
	for _, v := range p.Env {
		if v.Name == "" || strings.ContainsAny(v.Name, " \t\r\n") || len(v.Name) > 64 {
			return "环境变量名无效(非空, 无空白, ≤64 字符)"
		}
		if len(v.Value) > 4096 {
			return fmt.Sprintf("环境变量 %s 值过长(≤4096)", v.Name)
		}
	}
	if len(p.Stages) == 0 || len(p.Stages) > 20 {
		return "阶段数量无效(1-20)"
	}
	for i, st := range p.Stages {
		if !reCicdName.MatchString(strings.TrimSpace(st.Name)) {
			return fmt.Sprintf("阶段名无效: %q", st.Name)
		}
		if st.Host != "" && !reCicdID.MatchString(st.Host) {
			return fmt.Sprintf("阶段 %q 目标主机 ID 无效", st.Name)
		}
		if len(st.Workspace) > 256 {
			return fmt.Sprintf("阶段 %q 工作目录过长", st.Name)
		}
		// 安全护栏: 启用代码源后首阶段必须显式工作目录(防 git 操作落到服务器进程 cwd)
		if i == 0 && p.Source.RepoID != "" && strings.TrimSpace(st.Workspace) == "" {
			return "启用代码源后, 首阶段必须设置工作目录"
		}
		if len(st.Steps) == 0 || len(st.Steps) > 50 {
			return fmt.Sprintf("阶段 %q 步骤数量无效(1-50)", st.Name)
		}
		for _, sp := range st.Steps {
			if !reCicdName.MatchString(strings.TrimSpace(sp.Name)) {
				return fmt.Sprintf("阶段 %q 存在无效步骤名", st.Name)
			}
			if sp.Action == "" { // 动作步骤的命令由引擎运行时从 Action 编译, 无需 Command
				if strings.TrimSpace(sp.Command) == "" {
					return fmt.Sprintf("步骤 %q 命令不能为空", sp.Name)
				}
				if len(sp.Command) > 8192 {
					return fmt.Sprintf("步骤 %q 命令过长(≤8KB)", sp.Name)
				}
			}
			if sp.TimeoutMin < 0 || sp.TimeoutMin > 1440 {
				return fmt.Sprintf("步骤 %q 超时无效", sp.Name)
			}
			if sp.PullArtifact != "" && !cicd.ValidArtifactFile(sp.PullArtifact) {
				return fmt.Sprintf("步骤 %q 拉取制品文件名无效", sp.Name)
			}
			if sp.Action != "" {
				if err := cicd.ValidateActionParams(sp.Action, sp.Params); err != nil {
					return fmt.Sprintf("步骤 %q 动作配置无效: %v", sp.Name, err)
				}
			}
		}
		for _, def := range p.Params {
			if def.Name == "" || strings.ContainsAny(def.Name, " \t\r\n") || len(def.Name) > 64 {
				return "参数名无效(非空, 无空白, ≤64 字符)"
			}
			switch def.Type {
			case "", "text", "textarea", "number", "select":
			default:
				return fmt.Sprintf("参数 %s 类型无效", def.Name)
			}
			if def.Type == "select" && len(def.Options) == 0 {
				return fmt.Sprintf("参数 %s 为下拉类型但未配置选项", def.Name)
			}
		}
	}
	return ""
}

// ── 执行回调(main.go 注入 engine.Exec) ─────────────────────

// CicdExec 在目标主机上执行步骤命令: 本机逐行流式; 远程 SSH 单会话(完成后整块回传)。
// 命令语义为 POSIX shell(sh -c); 远程参数经 Shq 单引号转义防注入。
// CicdExecDirect 控制面直连执行(nginx 探测/配置应用): 不走流式通道, 合并输出直接返回。
// 本机经 sh -c; 远程经 SSH 单会话。命令为控制面命令, 与步骤命令(用户 shell)信任级一致。
func CicdExecDirect(hostID, command string) (string, int, error) {
	if IsLocalTarget(hostID) {
		sh, err := findLocalSh()
		if err != nil {
			return "", -1, err
		}
		cmd := exec.Command(sh, "-c", command)
		out, err := cmd.CombinedOutput()
		rc := 0
		if err != nil {
			rc = -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				rc = ee.ExitCode()
			}
		}
		return string(out), rc, nil
	}
	h := resolveAnsibleHost(hostID)
	if h == nil {
		return "", -1, fmt.Errorf("目标主机不存在: %s", hostID)
	}
	if remotePool == nil {
		return "", -1, errors.New("远程执行池未初始化")
	}
	rm := resolveRemoteHost(*h)
	return remotePool.ExecLine(rm, ArgsToLine([]string{"sh", "-c", command}))
}

func CicdExec(ctx context.Context, hostID, workspace, command string, env []cicd.Var, onLine func(string)) (int, error) {
	if IsLocalTarget(hostID) {
		return cicdExecLocal(ctx, workspace, command, env, onLine)
	}
	return cicdExecRemote(ctx, hostID, workspace, command, env, onLine)
}

func cicdExecLocal(ctx context.Context, workspace, command string, env []cicd.Var, onLine func(string)) (int, error) {
	sh, err := findLocalSh()
	if err != nil {
		return -1, err
	}
	cmd := exec.CommandContext(ctx, sh, "-c", command)
	if workspace != "" {
		cmd.Dir = workspace
	}
	cmd.Env = cicdLocalEnv(env)
	// 用 lineWriter 而不是 StdoutPipe: os/exec 会为 Writer 起拷贝 goroutine, cmd.Wait
	// 等它们收完(不截断输出); 且 WaitDelay 到点会强制关管 —— 子进程 `&` 起的后台进程
	// 若继承了 stdout/stderr, 管道永不 EOF 也不会把这一步永远挂住。
	ow := &lineWriter{fn: onLine}
	ew := &lineWriter{fn: onLine}
	cmd.Stdout = ow
	cmd.Stderr = ew
	cmd.WaitDelay = 5 * time.Second
	waitErr := cmd.Run()
	ow.Flush()
	ew.Flush()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if waitErr == nil || errors.Is(waitErr, exec.ErrWaitDelay) {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, waitErr
}

// lineWriter 把 io.Writer 的字节流切成行回调给 onLine(替代 bufio.Scanner 的读端)。
// 两个 goroutine(stdout/stderr) 可能并发 Write, 所以各持一把锁, 行内缓冲不共享。
type lineWriter struct {
	mu  sync.Mutex
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:i]), "\r")
		w.buf = w.buf[i+1:]
		if w.fn != nil {
			w.fn(line)
		}
	}
	return len(p), nil
}

// Flush 吐出最后一行没有换行结尾的残留内容。
func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		line := strings.TrimRight(string(w.buf), "\r\n")
		w.buf = nil
		if w.fn != nil {
			w.fn(line)
		}
	}
}

// cicdLocalEnv 组装本机执行环境。
//
// 背景(2026-10-01 真机): OpsCore 以 systemd 服务运行, 而服务环境里**没有 HOME**,
// PATH 也只有 /usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin。后果是模板流水线全线崩:
//   - `go build` 报 "GOCACHE is not defined and neither $XDG_CACHE_HOME nor $HOME are defined"
//     (Go 要靠 HOME 定位构建缓存) —— 装好了 go 也用不了;
//   - 用户级工具链一律找不到: nvm 装的 node/npm、~/.local/bin 的 pip 工具、~/go/bin 等
//     → "npm: command not found"(可 npm 明明装着)。
//
// 这里做两件事: 补上 HOME; 把**确实存在**的常见用户级工具链目录追加进 PATH。
// 流水线自己的环境变量优先级最高(最后合并, 可覆盖 PATH/HOME), 所以用户仍能自行指定。
func cicdLocalEnv(extra []cicd.Var) []string {
	merged := map[string]string{}
	order := []string{}
	set := func(k, v string) {
		if _, ok := merged[k]; !ok {
			order = append(order, k)
		}
		merged[k] = v
	}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			set(kv[:i], kv[i+1:])
		}
	}
	home := merged["HOME"]
	if home == "" {
		// 注意: os.UserHomeDir() 在 Linux 上**就是读 $HOME**, 服务里没有它照样返回空 ——
		// 第一版回退用它, 结果真机上一点没变(实测 go build 仍报 GOCACHE 未定义)。
		// os/user 走 /etc/passwd(getpwuid, 纯 Go 实现不依赖环境变量), 才是真正能兜住的回退。
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			home = h
		} else if u, uerr := user.Current(); uerr == nil && u.HomeDir != "" {
			home = u.HomeDir
		}
		if home != "" {
			set("HOME", home)
		}
	}
	if home != "" {
		// 只加存在的目录, 不制造悬空 PATH 项; nvm 取版本号最大(通常最新)的一个
		// 用 filepath.Join 而不是硬拼 "/": 分隔符跟平台走(上测试在 Windows 上暴露过这个混斜杠问题)
		cands := []string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, "go", "bin"),
			"/usr/local/go/bin",
		}
		// Windows 默认 PATH 只有 Git\cmd 没有 sh; 把 Git Bash 的 usr\bin/bin 也补进子进程 PATH
		cands = append(cands, gitBashDirs()...)
		if vers, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin")); err == nil && len(vers) > 0 {
			sort.Strings(vers)
			cands = append(cands, vers[len(vers)-1])
		}
		sep := string(os.PathListSeparator) // 分隔符跟随平台: Linux ":", Windows ";"
		path := merged["PATH"]
		if path == "" {
			path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
		}
		has := func(dir string) bool {
			for _, p := range filepath.SplitList(path) {
				if p == dir {
					return true
				}
			}
			return false
		}
		for _, d := range cands {
			if st, err := os.Stat(d); err == nil && st.IsDir() && !has(d) {
				path += sep + d
			}
		}
		set("PATH", path)
	}
	for _, v := range extra {
		if v.Name != "" {
			set(v.Name, v.Value)
		}
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func cicdExecRemote(ctx context.Context, hostID, workspace, command string, env []cicd.Var, onLine func(string)) (int, error) {
	h := resolveAnsibleHost(hostID)
	if h == nil {
		return -1, fmt.Errorf("目标主机不存在: %s", hostID)
	}
	if remotePool == nil {
		return -1, errors.New("远程执行池未初始化")
	}
	rm := resolveRemoteHost(*h)
	script := cicdRemoteScript(workspace, command, env)
	// 流式回传(参照 Jenkins progressiveText): 输出重定向到远端临时文件, 主会话只等退出码;
	// 轮询会话按字节偏移增量 tail 回传 —— 长任务期间页面不再是黑盒。
	logFile := "/tmp/.opscore-cicd-" + stepLogTag(workspace, command) + ".log"
	line := ArgsToLine([]string{"sh", "-c", "{ " + script + "; } > " + Shq(logFile) + " 2>&1"})

	var mu sync.Mutex
	off := 0   // 已回传字节数
	rest := "" // 未收尾的行尾段(避免切断掩码边界)
	emit := func(chunk string) {
		mu.Lock()
		defer mu.Unlock()
		rest += chunk
		for {
			idx := strings.Index(rest, "\n")
			if idx < 0 {
				break
			}
			if onLine != nil {
				onLine(strings.TrimRight(rest[:idx], "\r"))
			}
			rest = rest[idx+1:]
		}
		off += len(chunk)
	}
	drain := func() { // 末次清底: 连尾部未收尾行一起回传
		mu.Lock()
		o := off
		mu.Unlock()
		out, _, err := remotePool.ExecLine(rm, "tail -c +"+strconv.Itoa(o+1)+" "+Shq(logFile)+" 2>/dev/null; rm -f "+Shq(logFile))
		if err == nil && out != "" {
			emit(out)
		}
		mu.Lock()
		r := rest
		rest = ""
		mu.Unlock()
		if onLine != nil && r != "" {
			onLine(strings.TrimRight(r, "\r"))
		}
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	safego.Go(func() {
		defer close(done)
		ticker := time.NewTicker(1500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				mu.Lock()
				o := off
				mu.Unlock()
				out, _, err := remotePool.ExecLine(rm, "tail -c +"+strconv.Itoa(o+1)+" "+Shq(logFile)+" 2>/dev/null")
				if err == nil && out != "" {
					emit(out)
				}
			}
		}
	})

	type execResult struct {
		out string
		rc  int
		err error
	}
	ch := make(chan execResult, 1)
	safego.Go(func() {
		out, rc, err := remotePool.ExecLine(rm, line)
		ch <- execResult{out, rc, err}
	})
	var res execResult
	select {
	case res = <-ch:
	case <-ctx.Done():
		// SSH 会话无法安全终止, 放弃等待; 停轮询并尽力清底(临时文件留给远端自生自灭)
		close(stop)
		<-done
		return -1, ctx.Err()
	}
	close(stop)
	<-done
	drain()
	if res.err != nil {
		onLine("[error] " + res.err.Error())
		onLine("[error] 下发命令(掩码后): " + line) // 传输/语法故障时回显实发命令, 便于定位
		return -1, res.err
	}
	return res.rc, nil
}

// stepLogTag 远程步骤临时日志文件名(同主机并发步骤互不覆盖; 内容哈希定路径, 轮询会话无需握手)
func stepLogTag(workspace, command string) string {
	sum := sha1.Sum([]byte(workspace + "\x00" + command))
	return hex.EncodeToString(sum[:6])
}

// cicdRemoteScript 拼装远程脚本: env export(转义) + cd 工作目录 + 命令本体
func cicdRemoteScript(workspace, command string, env []cicd.Var) string {
	var b strings.Builder
	for _, v := range env {
		if v.Name != "" {
			b.WriteString("export " + v.Name + "=" + Shq(v.Value) + "; ")
		}
	}
	if workspace != "" {
		b.WriteString("cd " + Shq(workspace) + " || exit 64; ")
	}
	b.WriteString(command)
	return b.String()
}

// ── 流水线 CRUD ────────────────────────────────────────────

// CicdPipelines 流水线列表(含最近一次运行摘要)
func CicdPipelines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pipes := cicdEngine.ListPipelines()
	// 每个流水线各取最新一条(不能用 ListRuns 的默认 limit: 全局运行超过 50 条后,
	// 更早跑过的流水线会匹配不到运行, 列表误显示"从未运行")
	lastByPipe := cicdEngine.LatestRunByPipeline()
	type pipeView struct {
		cicd.Pipeline
		StageCount int        `json:"stageCount"`
		LastRun    *cicd.Run  `json:"lastRun,omitempty"`
		NextCron   *time.Time `json:"nextCron,omitempty"`
	}
	out := make([]pipeView, 0, len(pipes))
	for _, p := range pipes {
		v := pipeView{Pipeline: p, StageCount: len(p.Stages)}
		if lr, ok := lastByPipe[p.ID]; ok {
			v.LastRun = &lr
		}
		if p.Trigger.Cron != "" {
			if t := cicdEngine.NextCronFire(p.ID); !t.IsZero() {
				v.NextCron = &t
			}
		}
		out = append(out, v)
	}
	WriteJSON(w, out)
}

// CicdPipelineGet 流水线详情(编辑用, 含真实 secret)
func CicdPipelineGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if !reCicdID.MatchString(id) {
		writeErr(w, "无效的流水线 ID", http.StatusBadRequest)
		return
	}
	p, ok := cicdEngine.GetPipeline(id)
	if !ok {
		writeErr(w, "流水线不存在", http.StatusNotFound)
		return
	}
	WriteJSON(w, p)
}

// CicdPipelineSave 新建/更新流水线
func CicdPipelineSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p cicd.Pipeline
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if msg := cicdValidatePipeline(&p); msg != "" {
		writeErr(w, msg, http.StatusBadRequest)
		return
	}
	if err := cicdEngine.SavePipeline(&p); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "id": p.ID})
}

// CicdPipelineDelete 删除流水线(运行中拒绝)
func CicdPipelineDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if !reCicdID.MatchString(body.ID) {
		writeErr(w, "无效的流水线 ID", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeletePipeline(body.ID); err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// ── 触发/取消 ──────────────────────────────────────────────

// CicdPipelineRun 手动触发
func CicdPipelineRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID     string            `json:"id"`
		Branch string            `json:"branch"`
		Commit string            `json:"commit"` // 非空=回滚到该提交
		Params map[string]string `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if !reCicdID.MatchString(body.ID) {
		writeErr(w, "无效的流水线 ID", http.StatusBadRequest)
		return
	}
	p, ok := cicdEngine.GetPipeline(body.ID)
	if !ok {
		writeErr(w, "流水线不存在", http.StatusNotFound)
		return
	}
	if !p.Trigger.Manual {
		writeErr(w, "该流水线未启用手动触发", http.StatusForbidden)
		return
	}
	run, err := cicdEngine.TriggerCommit(body.ID, cicd.TriggerManual, strings.TrimSpace(body.Branch), strings.TrimSpace(body.Commit), body.Params)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "run": *run})
}

// CicdRunCancel 取消运行
func CicdRunCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.Cancel(body.RunID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// CicdRunApprove 审批等待中的阶段(approve=true 放行, false 拒绝)
func CicdRunApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		RunID   string `json:"runId"`
		Approve bool   `json:"approve"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.Approve(body.RunID, body.Approve); err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// CicdRunDelete 删除单条历史运行(含日志与制品; 进行中须先取消)
func CicdRunDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeleteRun(body.RunID); err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// ── 运行历史/详情/日志 ─────────────────────────────────────

// CicdRuns 运行历史
func CicdRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		fmt.Sscanf(v, "%d", &limit)
		if limit <= 0 || limit > 500 {
			limit = 50
		}
	}
	WriteJSON(w, cicdEngine.ListRuns(r.URL.Query().Get("pipeline"), limit))
}

// CicdRunGet 运行详情
func CicdRunGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	run, ok := cicdEngine.GetRun(r.URL.Query().Get("id"))
	if !ok {
		writeErr(w, "运行记录不存在", http.StatusNotFound)
		return
	}
	WriteJSON(w, run)
}

// CicdRunLog 全量/增量日志回填(SSE 断线恢复用)
func CicdRunLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	var offset int64
	if v := r.URL.Query().Get("offset"); v != "" {
		fmt.Sscanf(v, "%d", &offset)
	}
	content, newOffset, err := cicdEngine.ReadLog(id, offset)
	if err != nil {
		writeErr(w, "读取日志失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	WriteJSON(w, map[string]any{"content": content, "offset": newOffset})
}

// CicdRunLogDownload 导出运行日志为 txt(GET ?id=, 支持 ?token=)
func CicdRunLogDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	runID := r.URL.Query().Get("id")
	run, ok := cicdEngine.GetRun(runID)
	if !ok {
		writeErr(w, "运行记录不存在", http.StatusNotFound)
		return
	}
	path := filepath.Join("cicd", "logs", runID+".log")
	content, err := os.ReadFile(filepath.Join("data", path))
	if err != nil {
		writeErr(w, "日志文件不存在(可能已被清理)", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+run.Pipeline+`-`+runID+`.log.txt"`)
	w.Write(content)
}

// CicdRunStream SSE: 日志增量 + 状态推送, 终态后补发一帧并结束
func CicdRunStream(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID string `json:"runId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RunID == "" {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if _, ok := cicdEngine.GetRun(body.RunID); !ok {
		writeErr(w, "运行记录不存在", http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, "SSE not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	emit := func(evtType string, payload any) {
		data, _ := json.Marshal(map[string]any{"type": evtType, "payload": payload})
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	var offset int64
	var lastStatus string
	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			run, ok := cicdEngine.GetRun(body.RunID)
			if !ok {
				emit("error", "运行记录不存在")
				emit("done", nil)
				return
			}
			if content, newOffset, err := cicdEngine.ReadLog(body.RunID, offset); err == nil && content != "" {
				offset = newOffset
				for _, line := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
					emit("log", line)
				}
			}
			if sj, _ := json.Marshal(run); string(sj) != lastStatus {
				lastStatus = string(sj)
				emit("status", run)
			}
			switch run.Status {
			case cicd.StatusSuccess, cicd.StatusFailed, cicd.StatusCanceled:
				emit("done", nil)
				return
			}
		}
	}
}

// ── Webhook(唯一无 Bearer 端点, 自身凭证保障) ─────────────

// CicdWebhook POST /api/cicd/webhook/{pipelineId}
// 凭证: header X-Opscore-Token / ?token= / body.secret 任一; 兼容任意 JSON body。
func CicdWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/cicd/webhook/")
	if !reCicdID.MatchString(id) {
		writeErr(w, "无效的流水线 ID", http.StatusNotFound)
		return
	}
	p, ok := cicdEngine.GetPipeline(id)
	if !ok {
		writeErr(w, "流水线不存在", http.StatusNotFound)
		return
	}
	if !p.Trigger.Webhook || p.Trigger.Secret == "" {
		writeErr(w, "流水线未启用 Webhook", http.StatusForbidden)
		return
	}
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	token := r.Header.Get("X-Opscore-Token")
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		var body struct {
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(raw, &body); err == nil {
			token = body.Secret
		}
	}
	if token == "" {
		writeErr(w, "缺少 Webhook 凭证", http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(p.Trigger.Secret)) != 1 {
		writeErr(w, "Webhook 凭证错误", http.StatusForbidden)
		return
	}
	// 解析 Git 平台 push 事件(GitHub/Gitea/GitLab 同构): 分支与 commit 关联到本次运行
	branch, commit := parsePushEvent(raw)
	run, err := cicdEngine.TriggerCommit(id, cicd.TriggerWebhook, branch, commit, nil)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "runId": run.ID, "branch": branch, "commit": commit})
}

// parsePushEvent 从 webhook payload 提取 push 分支与 commit。
// GitHub/Gitea/GitLab 的 push 事件同构: {ref:"refs/heads/x", after:"<40位sha>"}。
// 规则: 非 refs/heads/*(tag/release 等)不覆盖; after 非 40 位十六进制或全零(删分支)不钉 commit。
func parsePushEvent(raw []byte) (branch, commit string) {
	var ev struct {
		Ref   string `json:"ref"`
		After string `json:"after"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return "", ""
	}
	const heads = "refs/heads/"
	if !strings.HasPrefix(ev.Ref, heads) {
		return "", ""
	}
	branch = strings.TrimPrefix(ev.Ref, heads)
	c := strings.ToLower(strings.TrimSpace(ev.After))
	if len(c) != 40 {
		return branch, ""
	}
	for _, ch := range c {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return branch, ""
		}
	}
	if c == strings.Repeat("0", 40) {
		return branch, ""
	}
	return branch, c
}

// ── 状态徽章(公开只读端点, 无鉴权: 仅暴露流水线名与最近运行状态) ──

// CicdBadge GET /api/cicd/badge/{pipelineId}.svg
func CicdBadge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/cicd/badge/"), ".svg")
	if !reCicdID.MatchString(id) {
		writeErr(w, "无效的流水线 ID", http.StatusNotFound)
		return
	}
	name, status, ok := cicdEngine.Badge(id)
	if !ok {
		writeErr(w, "流水线不存在", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(badgeSVG(name, status))
}

// badgeBadgeText 状态中文与配色(扁平风格, 与前端主题状态色对齐)
var badgeStatus = map[string]struct {
	text  string
	color string
}{
	"success":  {"成功", "#2da44e"},
	"failed":   {"失败", "#cf222e"},
	"running":  {"运行中", "#bf8700"},
	"queued":   {"排队中", "#8250df"},
	"waiting":  {"待审批", "#bf8700"},
	"canceled": {"已取消", "#6e7781"},
	"unknown":  {"从未运行", "#6e7781"},
}

func badgeSVG(name, status string) []byte {
	st, ok := badgeStatus[status]
	if !ok {
		st = badgeStatus["unknown"]
	}
	text := fmt.Sprintf("%s | %s", name, st.text)
	w := 8*len([]rune(name)) + 8*len([]rune(st.text)) + 58
	// 文本居中偏移(近似)
	nameW := 8*len([]rune(name)) + 16
	return []byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s">`+
			`<linearGradient id="s" x2="0" y2="100%%"><stop offset="0" stop-color="#bbb" stop-opacity=".1"/><stop offset="1" stop-opacity=".3"/></linearGradient>`+
			`<clipPath id="r"><rect width="%d" height="20" rx="3" fill="#fff"/></clipPath>`+
			`<g clip-path="url(#r)"><rect width="%d" height="20" fill="#555"/><rect x="%d" width="%d" height="20" fill="%s"/><rect width="%d" height="20" fill="url(#s)"/></g>`+
			`<g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" font-size="11">`+
			`<text x="%d" y="14">%s</text><text x="%d" y="14">%s</text></g></svg>`,
		w, text, w, nameW, nameW, w-nameW, st.color, w,
		nameW/2+1, name, nameW+(w-nameW)/2, st.text,
	))
}

// ── nginx 流量分发可视化(探测 + 应用) ──────────────────────

// CicdNginxProbe POST /api/cicd/nginx/probe {host} → 配置结构
func CicdNginxProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Host string `json:"host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	probe, err := cicdEngine.NginxProbe(body.Host)
	if err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, probe)
}

// CicdNginxApply POST /api/cicd/nginx/apply {host, mainConf, edits[]}
func CicdNginxApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req cicd.NginxApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.NginxApply(req.Host, &req); err != nil {
		writeErr(w, err.Error(), http.StatusConflict)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// ── 操作审计 ──────────────────────────────────────────────

// CicdAudit GET /api/cicd/audit —— CI/CD 操作审计链(新→旧)
func CicdAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.ListAudit())
}

// ── 概览 ──────────────────────────────────────────────────

// CicdOverview 概览统计
func CicdOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.Overview())
}

// ── 制品归档 ───────────────────────────────────────────────

// CicdCollect 引擎制品收集回调: 本机直接捕获 stdout 字节; 远程走 base64 文本通道
// (命令由引擎拼好, 已含 cd/量体积/base64 后缀; 此处不重复加工)。
func CicdCollect(ctx context.Context, hostID, workspace, command string) ([]byte, error) {
	_ = workspace // 引擎已在 command 内处理 cd, 此参数保留以对齐回调签名
	if IsLocalTarget(hostID) {
		sh, err := findLocalSh()
		if err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, sh, "-c", command)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return stdout.Bytes(), fmt.Errorf("exit %d: %s", ee.ExitCode(), firstLine(stderr.String()))
			}
			return nil, err
		}
		return stdout.Bytes(), nil
	}
	h := resolveAnsibleHost(hostID)
	if h == nil {
		return nil, fmt.Errorf("目标主机不存在: %s", hostID)
	}
	if remotePool == nil {
		return nil, errors.New("远程执行池未初始化")
	}
	rm := resolveRemoteHost(*h)
	out, rc, err := remotePool.ExecLine(rm, ArgsToLine([]string{"sh", "-c", command}))
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return []byte(out), fmt.Errorf("exit %d: %s", rc, firstLine(out))
	}
	return []byte(out), nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// CicdPush 引擎制品分发回调: 本机直接写文件; 远程经 SSH stdin(cat > 目标路径)
func CicdPush(ctx context.Context, hostID, destPath string, data []byte) error {
	if IsLocalTarget(hostID) {
		return os.WriteFile(destPath, data, 0644)
	}
	h := resolveAnsibleHost(hostID)
	if h == nil {
		return fmt.Errorf("目标主机不存在: %s", hostID)
	}
	if remotePool == nil {
		return errors.New("远程执行池未初始化")
	}
	rm := resolveRemoteHost(*h)
	res := remotePool.ExecWithInput(rm, "cat > "+Shq(destPath), data)
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// CicdArtifactDownload 下载运行制品(GET, 支持 ?token= 认证以配合浏览器直接下载)
func CicdArtifactDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	runID := r.URL.Query().Get("run")
	file := r.URL.Query().Get("file")
	path, err := cicdEngine.ArtifactFile(runID, file)
	if err != nil {
		writeErr(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+file+`"`)
	http.ServeFile(w, r, path)
}

// ── 维护模式 ───────────────────────────────────────────────

// CicdMaintenance 查询/切换维护模式(GET 查询, POST {enabled} 切换)
func CicdMaintenance(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		WriteJSON(w, map[string]any{"enabled": cicdEngine.Maintenance()})
	case http.MethodPost:
		var body struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, "请求格式错误", http.StatusBadRequest)
			return
		}
		cicdEngine.SetMaintenance(body.Enabled)
		WriteJSON(w, map[string]any{"ok": true, "enabled": body.Enabled})
	default:
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── 动作注册表 ─────────────────────────────────────────────

// CicdActions 动作定义列表(前端 ActionPicker 与动态表单的 schema 来源)
func CicdActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicd.Actions())
}

// CicdActionPreview 按参数合成动作命令(前端"转 Shell"用)
func CicdActionPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Action string            `json:"action"`
		Params map[string]string `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	cmd, err := cicd.CompileAction(body.Action, body.Params)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"command": cmd})
}

// ── 导入/导出 ─────────────────────────────────────────────

// CicdPipelineExport 导出流水线(JSON 数组; ?id= 单条, 空=全部)。触发凭证不导出。
func CicdPipelineExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	var out []cicd.Pipeline
	for _, p := range cicdEngine.ListPipelines() {
		if id != "" && p.ID != id {
			continue
		}
		p.Trigger.Secret = "" // 凭证永不导出
		out = append(out, p)
	}
	if out == nil {
		out = []cicd.Pipeline{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=opscore-cicd-pipelines.json")
	json.NewEncoder(w).Encode(out)
}

// CicdPipelineImport 导入流水线(JSON 数组; 重置 ID 与凭证, 名称冲突自动加后缀)
func CicdPipelineImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var list []cicd.Pipeline
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&list); err != nil {
		writeErr(w, "请求格式错误(需流水线 JSON 数组): "+err.Error(), http.StatusBadRequest)
		return
	}
	imported, skipped, err := cicdEngine.ImportPipeline(list)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "imported": imported, "skipped": skipped})
}

// CicdNextFire 流水线 cron 下次触发时间(?id=)
func CicdNextFire(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t := cicdEngine.NextCronFire(r.URL.Query().Get("id"))
	if t.IsZero() {
		WriteJSON(w, map[string]any{"next": nil})
		return
	}
	WriteJSON(w, map[string]any{"next": t})
}

// ── 凭据中心 ───────────────────────────────────────────────

// CicdCredentials 凭据列表(密文永不回传, 仅 hasData 标记)
func CicdCredentials(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.ListCredentials())
}

// CicdCredentialSave 新建/更新凭据(编辑时 data 留空=保持原值)
func CicdCredentialSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var c cicd.Credential
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&c); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.SaveCredential(&c); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "id": c.ID})
}

// CicdCredentialDelete 删除凭据
func CicdCredentialDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeleteCredential(body.ID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// ── 代码仓库 ───────────────────────────────────────────────

// CicdRepos 代码仓库列表
func CicdRepos(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.ListRepos())
}

// CicdRepoSave 新建/更新代码仓库
func CicdRepoSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var v cicd.Repo
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&v); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.SaveRepo(&v); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "id": v.ID})
}

// CicdRepoDelete 删除代码仓库
func CicdRepoDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeleteRepo(body.ID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// CicdRepoBranches 列出仓库远端分支(GET ?id=, 运行时可自由选择分支)
func CicdRepoBranches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, "缺少参数: id", http.StatusBadRequest)
		return
	}
	branches, err := cicdEngine.RepoBranches(id)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadGateway)
		return
	}
	if branches == nil {
		branches = []string{}
	}
	WriteJSON(w, branches)
}

// CicdRepoTest 连通性测试(服务端 git ls-remote)
func CicdRepoTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	output, err := cicdEngine.TestRepo(body.ID)
	if err != nil {
		WriteJSON(w, map[string]any{"ok": false, "error": err.Error(), "output": output})
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "output": output})
}

// ── 镜像仓库 ───────────────────────────────────────────────

// CicdRegistries 镜像仓库列表
func CicdRegistries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.ListRegistries())
}

// CicdRegistrySave 新建/更新镜像仓库
func CicdRegistrySave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var v cicd.Registry
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&v); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.SaveRegistry(&v); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "id": v.ID})
}

// CicdRegistryDelete 删除镜像仓库
func CicdRegistryDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeleteRegistry(body.ID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}

// CicdRegistryTest 探活(GET /v2/, 200/401 均视为存活)
func CicdRegistryTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	output, err := cicdEngine.TestRegistry(body.ID)
	if err != nil {
		WriteJSON(w, map[string]any{"ok": false, "error": err.Error(), "output": output})
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "output": output})
}

// ── 脚本库 ─────────────────────────────────────────────────

// CicdScripts 脚本库列表
func CicdScripts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	WriteJSON(w, cicdEngine.ListScripts())
}

// CicdScriptSave 新建/更新脚本
func CicdScriptSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var s cicd.Script
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&s); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.SaveScript(&s); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true, "id": s.ID})
}

// CicdScriptDelete 删除脚本
func CicdScriptDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if err := cicdEngine.DeleteScript(body.ID); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	WriteJSON(w, map[string]any{"ok": true})
}
