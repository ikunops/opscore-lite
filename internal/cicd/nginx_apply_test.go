package cicd

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

// TestNginxApplyMultiUpstreamSameFile 同一配置文件里一次改多个 upstream 必须合并到一次应用,
// 而不是报"同一文件不能在一次请求里改多块"(前端 TrafficTab 会把同文件多个 edit 一起提交)。
func TestNginxApplyMultiUpstreamSameFile(t *testing.T) {
	e := newTestEngine(t)

	const orig = "http {\n  upstream app1 {\n    server 10.0.0.1:8080;\n  }\n  upstream app2 {\n    server 10.0.0.2:8080;\n  }\n  server {\n    listen 80;\n    proxy_pass http://app1;\n  }\n}\n"
	const file = "/etc/nginx/conf.d/site.conf"

	var scripts []string
	e.Exec = func(ctx context.Context, hostID, workspace, command string, env []Var, onLine func(string)) (int, error) {
		if strings.Contains(command, "base64 < ") {
			onLine(base64.StdEncoding.EncodeToString([]byte(orig)))
			return 0, nil
		}
		scripts = append(scripts, command)
		onLine("APPLY_OK")
		return 0, nil
	}

	err := e.NginxApply("", &NginxApplyRequest{
		Host: "",
		Edits: []NginxApplyEdit{
			{File: file, Orig: "upstream app1 { ... }", New: "upstream app1 {\n    server 10.0.0.9:8080;\n}"},
			{File: file, Orig: "upstream app2 { ... }", New: "upstream app2 {\n    server 10.0.0.8:8080;\n}"},
		},
	})
	if err != nil {
		t.Fatalf("NginxApply 多 upstream 同文件应成功, 得到: %v", err)
	}
	if len(scripts) != 1 {
		t.Fatalf("应只下发一次应用脚本, 实际 %d 次", len(scripts))
	}
	// 脚本里必须两个新块都在, 且原 server 块被保留(经 base64 解码后校验)
	if strings.Count(scripts[0], "base64 -d > ") != 1 {
		t.Fatalf("同文件应只写一个临时文件, 脚本:\n%s", scripts[0])
	}
	decoded := decodeAllBase64(scripts[0])
	if !strings.Contains(decoded, "10.0.0.9:8080") || !strings.Contains(decoded, "10.0.0.8:8080") {
		t.Fatalf("两个 upstream 的新 server 都应写入, 实际解码内容:\n%s", decoded)
	}
	if !strings.Contains(decoded, "listen 80") || !strings.Contains(decoded, "proxy_pass http://app1") {
		t.Fatalf("server 块必须保留, 实际:\n%s", decoded)
	}
}

func decodeAllBase64(script string) string {
	var out []string
	// 脚本里 base64 参数用单引号包着(见 shq), 按单引号取段
	parts := strings.Split(script, "'")
	for _, f := range parts {
		if len(f) < 100 {
			continue
		}
		if b, err := base64.StdEncoding.DecodeString(f); err == nil {
			out = append(out, string(b))
		}
	}
	return strings.Join(out, "\n")
}
