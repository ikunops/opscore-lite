package cicd

// ── nginx 流量分发可视化: 基于 `nginx -T` 全量转储的结构化探测 + upstream 块改写应用 ──
// 转储由 nginx 自身解析 include 链(比自研递归抓文件更准), 本文件只做分段与结构化。
// 应用: 引擎侧改写 upstream 块文本 → base64 推远端临时文件 → nginx -t 通过才原子替换+reload, 失败自动回滚。

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

// NginxUpstreamServer upstream 内单个 server 行的结构化视图
type NginxUpstreamServer struct {
	Addr    string `json:"addr"`   // 127.0.0.1:9001
	Weight  int    `json:"weight"` // 0 = 未写 weight(nginx 默认 1, 展示按 1)
	Down    bool   `json:"down"`
	Backup  bool   `json:"backup"`
	RawArgs string `json:"rawArgs"` // 原始参数串(保底展示)
}

// NginxUpstream 一个 upstream 块
type NginxUpstream struct {
	Name    string               `json:"name"`
	LB      string               `json:"lb"` // 轮询="" / least_conn / ip_hash / random / hash …
	File    string               `json:"file"`
	Servers []NginxUpstreamServer `json:"servers"`
	Raw     string               `json:"raw"` // 原始块文本(应用时按此定位替换)
}

// NginxServerBlock server 块(只读展示: 监听与转发目标)
type NginxServerBlock struct {
	Listen     string   `json:"listen"`
	ServerName string   `json:"serverName"`
	ProxyPass  []string `json:"proxyPass"`
	File       string   `json:"file"`
}

// NginxConfFile 一个配置文件及其解析结果
type NginxConfFile struct {
	Path      string             `json:"path"`
	Upstreams []NginxUpstream    `json:"upstreams"`
	Servers   []NginxServerBlock `json:"servers"`
}

// NginxProbe 探测结果
type NginxProbe struct {
	Host        string          `json:"host"`
	MainConf    string          `json:"mainConf"`
	NginxActive bool            `json:"nginxActive"` // systemd is-active == active
	Files       []NginxConfFile `json:"files"`
}

// NginxApplyEdit 单个文件的改写: 原 upstream 块文本 → 新块文本
type NginxApplyEdit struct {
	File string `json:"file"`
	Orig string `json:"orig"`
	New  string `json:"new"`
}

// NginxApplyRequest 应用请求
type NginxApplyRequest struct {
	Host     string           `json:"host"`
	MainConf string           `json:"mainConf"`
	Edits    []NginxApplyEdit `json:"edits"`
}

// ── 极简 nginx 词法: 剥注释, 按 ; / { / } 切分 ──

type nxStmt struct {
	args     []string
	children []nxStmt
	hasBlock bool
}

func nxStripComments(text string) string {
	var b strings.Builder
	inS, inD := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' && (inS || inD) && i+1 < len(text) {
			b.WriteByte(c)
			i++
			b.WriteByte(text[i])
			continue
		}
		if !inD && c == '\'' {
			inS = !inS
		} else if !inS && c == '"' {
			inD = !inD
		} else if !inS && !inD && c == '#' {
			for i < len(text) && text[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// nxParse 切分一层语句; block 内容递归解析
func nxParse(text string) []nxStmt {
	text = nxStripComments(text)
	var out []nxStmt
	i := 0
	for i < len(text) {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
			i++
		}
		if i >= len(text) {
			break
		}
		start := i
		for i < len(text) && text[i] != ';' && text[i] != '{' && text[i] != '}' {
			i++
		}
		tok := strings.TrimSpace(text[start:i])
		if i < len(text) && text[i] == '}' {
			if tok != "" {
				out = append(out, nxStmt{args: strings.Fields(tok)})
			}
			i++
			return out
		}
		if i >= len(text) {
			break
		}
		if text[i] == ';' {
			i++
			if tok != "" {
				out = append(out, nxStmt{args: strings.Fields(tok)})
			}
			continue
		}
		depth := 1
		i++
		bodyStart := i
		for i < len(text) && depth > 0 {
			switch text[i] {
			case '{':
				depth++
			case '}':
				depth--
			case '\'':
				i++
				for i < len(text) && text[i] != '\'' {
					i++
				}
			case '"':
				i++
				for i < len(text) && text[i] != '"' {
					i++
				}
			}
			i++
		}
		body := text[bodyStart:min(i, len(text))]
		st := nxStmt{hasBlock: true}
		if tok != "" {
			st.args = strings.Fields(tok)
		}
		st.children = nxParse(body)
		out = append(out, st)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// nxExtractFile 从单文件文本提取 upstream/server 块(含嵌套块遍历)
func nxExtractFile(filePath, text string) NginxConfFile {
	file := NginxConfFile{Path: filePath, Upstreams: []NginxUpstream{}, Servers: []NginxServerBlock{}}
	var walk func(stmts []nxStmt)
	walk = func(stmts []nxStmt) {
		for i := range stmts {
			st := &stmts[i]
			if len(st.args) == 0 {
				if st.hasBlock {
					walk(st.children)
				}
				continue
			}
			switch st.args[0] {
			case "upstream":
				if len(st.args) < 2 {
					continue
				}
				up := NginxUpstream{Name: st.args[1], File: filePath}
				var raw strings.Builder
				raw.WriteString("upstream " + st.args[1] + " {")
				for _, c := range st.children {
					if len(c.args) == 0 {
						continue
					}
					if c.args[0] == "server" && len(c.args) >= 2 {
						sv := NginxUpstreamServer{Addr: c.args[1], RawArgs: strings.Join(c.args[2:], " ")}
						for _, a := range c.args[2:] {
							switch {
							case a == "down":
								sv.Down = true
							case a == "backup":
								sv.Backup = true
							case strings.HasPrefix(a, "weight="):
								fmt.Sscanf(a, "weight=%d", &sv.Weight)
							}
						}
						if sv.Weight == 0 && !sv.Down {
							sv.Weight = 1
						}
						up.Servers = append(up.Servers, sv)
						raw.WriteString("\n    server " + c.args[1] + " " + strings.Join(c.args[2:], " ") + ";")
					} else if c.args[0] != "server" {
						up.LB = c.args[0]
						raw.WriteString("\n    " + strings.Join(c.args, " ") + ";")
					}
				}
				raw.WriteString("\n}")
				up.Raw = raw.String()
				file.Upstreams = append(file.Upstreams, up)
			case "server":
				sv := NginxServerBlock{File: filePath, ProxyPass: []string{}}
				for _, c := range st.children {
					if len(c.args) == 0 {
						continue
					}
					switch c.args[0] {
					case "listen":
						if len(c.args) >= 2 {
							sv.Listen = c.args[1]
						}
					case "server_name":
						if len(c.args) >= 2 {
							sv.ServerName = strings.Join(c.args[1:], " ")
						}
					case "location":
						for _, g := range c.children {
							if len(g.args) >= 2 && g.args[0] == "proxy_pass" {
								sv.ProxyPass = append(sv.ProxyPass, g.args[1])
							}
						}
					}
				}
				if sv.Listen != "" {
					file.Servers = append(file.Servers, sv)
				}
			}
			if st.hasBlock {
				walk(st.children)
			}
		}
	}
	walk(nxParse(text))
	return file
}

// splitNginxTDump 按 `# configuration file <path>:` 标记切分 nginx -T 转储
func splitNginxTDump(dump string) []NginxConfFile {
	const marker = "# configuration file "
	files := []NginxConfFile{}
	var cur *NginxConfFile
	var buf []string
	flush := func() {
		if cur == nil {
			return
		}
		f := nxExtractFile(cur.Path, strings.Join(buf, "\n"))
		files = append(files, f)
	}
	for _, line := range strings.Split(dump, "\n") {
		if strings.HasPrefix(line, marker) {
			flush()
			// nginx -T 的标记行形如 `# configuration file /etc/nginx/x.conf:`(尾部带冒号),
			// 必须一并剥离, 否则该路径会被 NginxApply 直接拿去 cp 而报 No such file or directory。
			// 同样的写法见 internal/handlers/apps.go:437。
			cur = &NginxConfFile{Path: strings.Trim(strings.TrimPrefix(line, marker), " :")}
			buf = nil
			continue
		}
		if cur != nil {
			buf = append(buf, line)
		}
	}
	flush()
	return files
}

// NginxProbe 探测目标主机 nginx: 运行状态 + nginx -T 全量转储结构化
func (e *Engine) NginxProbe(hostID string) (*NginxProbe, error) {
	// 运行状态双信号: systemd is-active 或 pidof(裸 nginx 启动的进程 systemd 看不到)
	out, _, err := e.ExecLineOutput(hostID, "systemctl is-active nginx 2>/dev/null || true; pidof nginx 2>/dev/null; echo ---CONF-DUMP---; nginx -T 2>&1")
	if err != nil {
		return nil, err
	}
	state, dump := out, ""
	if idx := strings.Index(out, "---CONF-DUMP---"); idx >= 0 {
		state = strings.TrimSpace(out[:idx])
		dump = out[idx+len("---CONF-DUMP---"):]
	}
	// 运行双信号: systemd active 或 pidof 有输出(裸 nginx 启动的进程 systemd 看不到)
	lines := strings.Split(strings.TrimSpace(state), "\n")
	sysdActive := len(lines) > 0 && strings.TrimSpace(lines[0]) == "active"
	pidofHit := false
	for _, l := range lines[1:] {
		if t := strings.TrimSpace(l); t != "" {
			pidofHit = true
		}
	}
	nginxActive := sysdActive || pidofHit
	probe := &NginxProbe{Host: hostID, MainConf: "/etc/nginx/nginx.conf", NginxActive: nginxActive, Files: []NginxConfFile{}}
	if strings.Contains(dump, "nginx: [emerg]") || strings.Contains(dump, "command not found") || strings.TrimSpace(dump) == "" {
		return probe, nil // nginx 未安装/配置不可读: 返回空结构(前端给出明确提示)
	}
	probe.Files = splitNginxTDump(dump)
	return probe, nil
}

// upstreamBlockName 从新块文本里取出 upstream 名(用于在文件中定位目标块)。
func upstreamBlockName(newBlock string) (string, error) {
	fields := strings.Fields(newBlock)
	if len(fields) < 2 || fields[0] != "upstream" {
		return "", fmt.Errorf("新块不是 upstream 定义")
	}
	name := strings.TrimSuffix(fields[1], "{")
	if name == "" || strings.ContainsAny(name, "{};'\"") {
		return "", fmt.Errorf("upstream 名非法: %q", fields[1])
	}
	return name, nil
}

// replaceUpstreamBlock 在 content 中定位 `upstream <name> { ... }` 整块并替换为 newBlock。
// 不依赖原始块的缩进/空白(前端解析出的 raw 与文件原文缩进可能不一致)。
// upstream 块内部不会出现嵌套花括号, 所以只需平铺扫描花括号配对。
func replaceUpstreamBlock(content, name, newBlock string) (string, error) {
	const needle = "upstream"
	from := 0
	for {
		idx := strings.Index(content[from:], needle)
		if idx < 0 {
			return "", fmt.Errorf("未找到 upstream %s", name)
		}
		idx += from
		from = idx + len(needle)
		// 关键字边界: 前一字符不能是名字符(避开 myupstream)
		if idx > 0 {
			if c := content[idx-1]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				continue
			}
		}
		// 后面必须是空白 + 目标名 + 空白/{
		rest := content[from:]
		trimmed := strings.TrimLeft(rest, " \t\r\n")
		if trimmed == "" || !strings.HasPrefix(trimmed, name) {
			continue
		}
		after := trimmed[len(name):]
		if after == "" {
			continue
		}
		switch after[0] {
		case ' ', '\t', '\r', '\n', '{':
		default:
			continue
		}
		braceRel := strings.IndexByte(trimmed, '{')
		if braceRel < 0 {
			return "", fmt.Errorf("upstream %s 缺少 {", name)
		}
		openAbs := from + (len(rest) - len(trimmed)) + braceRel
		depth := 0
		closeAbs := -1
		for j := openAbs; j < len(content); j++ {
			switch content[j] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					closeAbs = j
				}
			}
			if closeAbs >= 0 {
				break
			}
		}
		if closeAbs < 0 {
			return "", fmt.Errorf("upstream %s 缺少匹配的 }", name)
		}
		return content[:idx] + newBlock + content[closeAbs+1:], nil
	}
}

// NginxApply 应用 upstream 改写: 读原文 → 按名替换 upstream 块(保留同文件其余内容)
// → 备份原文 → 换入新文件 → 对新配置跑 nginx -t → 通过则 reload, 失败则回滚。
//
// 历史缺陷(已修):
//  1. 旧实现直接 `base64 -d > file`, 把 ed.New(仅 upstream 块文本)当成整个配置文件写入,
//     会把同文件里的 server 块全部截断丢失(站点直接 502/拒连)。
//  2. `nginx -t` 写在换文件之前, 校验的是旧配置, 新配置语法错误也能"通过"。
//  3. 临时文件名固定, 并发 apply 在同一临时文件/读窗口上互相踩踏(实测 8 并发仅 8/40 成功)。
func (e *Engine) NginxApply(hostID string, req *NginxApplyRequest) error {
	if len(req.Edits) == 0 {
		return fmt.Errorf("没有需要应用的修改")
	}
	// 串行化: 并发 apply 会在固定临时文件名与读窗口上互相踩踏
	e.nginxApplyMu.Lock()
	defer e.nginxApplyMu.Unlock()

	// 每次调用用唯一后缀, 避免与残留临时文件/并发调用冲突
	suffix := fmt.Sprintf(".%d", time.Now().UnixNano())
	type plan struct {
		file    string
		content string
	}
	// 按文件分组: 前端会把同一配置文件里改过的多个 upstream 一起提交(edits 里 file 重复),
	// 必须依次在**同一份原文**上替换多块, 不能把同文件多块当非法请求拒掉。
	order := make([]string, 0, len(req.Edits))
	byFile := map[string][]NginxApplyEdit{}
	for _, ed := range req.Edits {
		if !strings.HasPrefix(ed.File, "/") || strings.ContainsAny(ed.File, "'\n\r") {
			return fmt.Errorf("文件路径非法: %s", ed.File)
		}
		if _, ok := byFile[ed.File]; !ok {
			order = append(order, ed.File)
		}
		byFile[ed.File] = append(byFile[ed.File], ed)
	}
	plans := make([]plan, 0, len(order))
	for _, f := range order {
		// 读原文(base64 避开任何转义问题)
		raw, rc, err := e.ExecLineOutput(hostID, "base64 < "+shq(f)+" | tr -d '\n'")
		if err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return fmt.Errorf("读取配置文件失败(退出码 %d, 输出为空): %s", rc, f)
		}
		cur, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return fmt.Errorf("解码配置文件失败 %s: %w", f, err)
		}
		content := string(cur)
		for _, ed := range byFile[f] {
			name, err := upstreamBlockName(ed.New)
			if err != nil {
				return err
			}
			next, err := replaceUpstreamBlock(content, name, strings.TrimRight(ed.New, "\n"))
			if err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			content = next
		}
		plans = append(plans, plan{file: f, content: content})
	}

	var b strings.Builder
	b.WriteString("set -e\n")
	for i, pl := range plans {
		tmp := fmt.Sprintf("%s.opscore-new-%d-%s", pl.file, i, suffix)
		bak := fmt.Sprintf("%s.opscore-bak-%d-%s", pl.file, i, suffix)
		b.WriteString("printf %s " + shq(base64.StdEncoding.EncodeToString([]byte(pl.content))) + " | base64 -d > " + shq(tmp) + "\n")
		b.WriteString("cp -p " + shq(pl.file) + " " + shq(bak) + "\n")
	}
	// 换入新文件后再校验(校验的必须是新配置)
	for i, pl := range plans {
		tmp := fmt.Sprintf("%s.opscore-new-%d-%s", pl.file, i, suffix)
		b.WriteString("mv " + shq(tmp) + " " + shq(pl.file) + "\n")
	}
	b.WriteString("if nginx -t >/dev/null 2>&1; then\n")
	b.WriteString("  (nginx -s reload 2>/dev/null || nginx) >/dev/null 2>&1 || true\n")
	for i, pl := range plans {
		bak := fmt.Sprintf("%s.opscore-bak-%d-%s", pl.file, i, suffix)
		b.WriteString("  rm -f " + shq(bak) + "\n")
	}
	b.WriteString("  echo APPLY_OK\n")
	b.WriteString("else\n")
	b.WriteString("  nginx -t 2>&1 | tail -5\n")
	for i, pl := range plans {
		bak := fmt.Sprintf("%s.opscore-bak-%d-%s", pl.file, i, suffix)
		b.WriteString("  mv " + shq(bak) + " " + shq(pl.file) + "\n")
	}
	b.WriteString("  echo APPLY_FAIL\n")
	b.WriteString("  exit 1\n")
	b.WriteString("fi\n")

	out, rc, err := e.ExecLineOutput(hostID, b.String())
	if err != nil {
		return err
	}
	if rc != 0 || !strings.Contains(out, "APPLY_OK") {
		detail := strings.TrimSpace(strings.ReplaceAll(out, "APPLY_FAIL", ""))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if detail == "" {
			detail = fmt.Sprintf("退出码 %d", rc)
		}
		return fmt.Errorf("应用失败(已回滚): %s", detail)
	}
	return nil
}
