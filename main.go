package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"

	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/mem"

	"opscore/internal/agent"
	"opscore/internal/ansible"
	"opscore/internal/auth"
	"opscore/internal/central"
	"opscore/internal/cicd"
	"opscore/internal/dbmanager"
	"opscore/internal/handlers"
	"opscore/internal/hostkey"
	"opscore/internal/instlock"
	"opscore/internal/kubernetes"
	"opscore/internal/logmonitor"
	"opscore/internal/metrics"
	"opscore/internal/module"
	"opscore/internal/registry"
	"opscore/internal/remote"
	"opscore/internal/safego"
)

const appVersion = "2.6.0"

var startTime = time.Now()

func main() {
	metrics.Start()

	addr := ":8088"
	if env := os.Getenv("OPCORE_ADDR"); env != "" {
		addr = env
	}
	flagAddr := flag.String("addr", "", "监听地址,如 :8088 或 127.0.0.1:8088(默认 :8088,OPCORE_ADDR 可覆盖)")
	flagDist := flag.String("dist", "", "前端静态资源目录(默认二进制同级 web/dist,与数据目录定位一致)")
	flagData := flag.String("data", "", "数据目录(默认二进制同级 data/,用于配置/备份存储)")
	flagDB := flag.String("database", "", "数据库 DSN (默认 sqlite://<dataDir>/opscore.db, postgres://user:pass@host/db 可覆盖)")
	flagAgentAddr := flag.String("agent-addr", ":8089", "Agent WebSocket 监听地址,如 :8089(默认 :8089,OPCORE_AGENT_LISTEN 可覆盖)")
	flagTLSCert := flag.String("tls-cert", "", "TLS 证书路径(设置后启用 HTTPS)")
	flagTLSKey := flag.String("tls-key", "", "TLS 私钥路径(与 -tls-cert 同时设置生效)")
	flag.Parse()
	if *flagAddr != "" {
		addr = *flagAddr
	}

	dataDir := *flagData
	if dataDir == "" {
		exe, _ := os.Executable()
		dataDir = filepath.Join(filepath.Dir(exe), "data")
	}
	os.MkdirAll(dataDir, 0755)
	instLock, err := instlock.Acquire(dataDir)
	if err != nil {
		log.Fatalf("[main] 单实例锁: %v", err)
	}
	defer instLock.Release()
	hostkey.SetDataDir(dataDir)
	applyDefaultMemoryLimit()

	distDir := *flagDist
	if distDir == "" {
		exe, _ := os.Executable()
		distDir = filepath.Join(filepath.Dir(exe), "web", "dist")
	}

	logPath := filepath.Join(dataDir, "opscore.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, logFile))
		startLogRotation(logPath, logFile, 20<<20, 5)
	}

	dbDSN := *flagDB
	if dbDSN == "" {
		dbDSN = os.Getenv("OPSCORE_DATABASE_URL")
	}

	var cs central.CentralStore
	if strings.HasPrefix(dbDSN, "postgres://") || strings.HasPrefix(dbDSN, "postgresql://") {
		cs, err = central.NewPostgres(dbDSN)
		if err != nil {
			log.Fatalf("[main] init postgres store: %v", err)
		}
		log.Println("[main] 数据库: PostgreSQL")
	} else {
		cs, err = central.NewSQLite(dataDir)
		if err != nil {
			log.Fatalf("[main] init sqlite store: %v", err)
		}
		log.Println("[main] 数据库: SQLite (可通过 Web UI 迁移到 PostgreSQL)")
	}
	defer cs.Close()
	auth.Init(cs)
	module.InitPluginStore(cs)

	// K8s 多集群管理: kubeconfig 凭据落盘 data/kubeconfigs/, 元数据经 central 持久化
	k8sMgr := kubernetes.NewManager()
	handlers.InitK8s(k8sMgr, filepath.Join(dataDir, "kubeconfigs"), func() central.CentralStore { return cs })
	handlers.StartK8sMetricsSampler(dataDir)

	ansibleMgr, err := ansible.NewManager(dataDir)
	if err != nil {
		log.Fatalf("[main] init ansible manager: %v", err)
	}
	handlers.InitAnsible(ansibleMgr)
	handlers.InitDiskClean(dataDir)
	sshPool := remote.NewPool()
	handlers.InitPool(sshPool)
	defer sshPool.Close()

	// CI/CD 引擎: 领域层(internal/cicd)与执行通道(handlers.CicdExec)在此缝合
	cicdEngine, err := cicd.NewEngine(dataDir)
	if err != nil {
		log.Fatalf("[main] init cicd engine: %v", err)
	}
	cicdEngine.Exec = handlers.CicdExec
	cicdEngine.ExecDirect = handlers.CicdExecDirect
	cicdEngine.Collect = handlers.CicdCollect
	cicdEngine.Push = handlers.CicdPush
	handlers.InitCicd(cicdEngine)
	defer cicdEngine.Stop()

	agentAddr := os.Getenv("OPCORE_AGENT_LISTEN")
	if agentAddr == "" {
		if *flagAgentAddr != "" {
			agentAddr = *flagAgentAddr
		} else {
			agentAddr = ":8089"
		}
	}
	agentHub := agent.NewHub()
	if env := os.Getenv("OPCORE_AGENT_SERVER"); env != "" {
		agent.AgentServerAddr = env
		agent.AgentServerAddrExplicit = true
	} else {
		agent.AgentServerAddr = resolveAgentAddr(agentAddr)
	}
	if _, apPort, apErr := net.SplitHostPort(agentAddr); apErr == nil && apPort != "" {
		agent.AgentServerPort = apPort
	}
	handlers.InitAgentHub(agentHub)

	existingHosts := ansibleMgr.ListHosts()
	if len(existingHosts) > 0 {
		log.Printf("[agent] 发现 %d 个已有主机, 尝试部署 agent...", len(existingHosts))
		agent.DeployToAll(sshPool, existingHosts)
	}
	agent.StartWakeLoop(agentHub, sshPool, func() []ansible.Host {
		return ansibleMgr.ListHosts()
	})

	muxAgent := http.NewServeMux()
	muxAgent.HandleFunc("/ws/agent", agentHub.ServeWS)
	agentWS := &http.Server{Addr: agentAddr, Handler: muxAgent, ReadHeaderTimeout: 15 * time.Second}
	safego.Go(func() {
		log.Println("[agent] WebSocket 服务启动 -> ws://" + agentAddr)
		if err := agentWS.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[agent] ws server: %v", err)
		}
	})

	reg := registry.New()
	registerCoreModules(reg)

	// DB 管理模块(独立初始化, 需要访问 cs + 加密密钥)
	//
	// 备份要在"数据所在的机器"上跑命令, 但 dbmanager 是模块层、handlers 是 HTTP 层 ——
	// 让模块去 import HTTP 层是层次倒挂。所以把 handlers 的执行能力以接口注入进去。
	dbmanager.SetHostExecutor(hostExecAdapter{})
	dbStore := dbmanager.NewStore(func() central.CentralStore { return cs }, auth.GetToken())
	dbPool := dbmanager.NewDatabasePool(dbStore, 8)
	dbMod := dbmanager.Module(dbStore, dbPool)
	guardPluginRoutes(dbMod, dbmanager.PluginID)
	reg.Register(dbMod)
	defer dbPool.Close()

	// 日志监控模块(独立包, 使用 SQLite 元数据索引 + 分级文件存储)
	logStore, err := logmonitor.RequireStore(filepath.Join(dataDir, "logmeta.db"))
	if err != nil {
		log.Fatalf("[main] init log monitor store: %v", err)
	}
	defer logStore.Close()
	logArchiver, err := logmonitor.NewArchiver(dataDir)
	if err != nil {
		log.Fatalf("[main] init log monitor archiver: %v", err)
	}
	defer logArchiver.Close()
	logSvc := logmonitor.NewService(logStore, logArchiver)
	logSvc.Start(filepath.Join(dataDir, "logs"))
	defer logSvc.Stop()
	lmMod := logmonitor.Module(logStore, logSvc, logArchiver, filepath.Join(dataDir, "logs"))
	logmonitor.SetRemoteRunner(handlers.RunOnTarget) // 容器/pod 发现与预览跟随全局主机上下文(?host=)
	guardPluginRoutes(lmMod, logmonitor.PluginID)
	reg.Register(lmMod)

	// 启动告警评估器（每 30s 评估一次）
	alerter := logmonitor.NewAlerter(logStore)
	safego.Go(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			alerter.Evaluate()
		}
	})

	mux := http.NewServeMux()

	// 认证 API（不受中间件保护）
	mux.HandleFunc("/api/auth/token", auth.HandleToken)

	// Manifest — 从注册中心读取模块; 插件按激活状态实时过滤(接入/停用热生效, 无需重启)
	mux.HandleFunc("/api/manifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		all := reg.Active()
		out := make([]registry.Manifest, 0, len(all))
		for _, m := range all {
			if m.Group == "plugin" && m.ID != "plugins" && !module.IsPluginActive(m.ID) {
				continue
			}
			out = append(out, m)
		}
		json.NewEncoder(w).Encode(out)
	})

	// 模块路由 — 从注册中心自动挂载
	reg.RegisterRoutes(mux)

	// 系统管理 API（硬编码，不属于任何模块）
	mux.HandleFunc("/api/system/migration-status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status, err := central.GetMigrationStatus(cs)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("/api/system/migrate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			DSN string `json:"dsn"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid body"})
			return
		}
		sqliteStore, ok := cs.(*central.SQLiteStore)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "当前数据库不是 SQLite，无需迁移"})
			return
		}
		result, err := central.MigrateFromSQLite(sqliteStore, body.DSN)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(result)
	})

	mux.HandleFunc("/api/system/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"version":   appVersion,
			"goVersion": runtime.Version(),
			"startedAt": startTime.Format(time.RFC3339),
			"uptimeMs":  time.Since(startTime).Milliseconds(),
		})
	})

	// 前端静态资源(SPA)
	fileServer := http.FileServer(http.Dir(distDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		lastSeg := p
		if idx := strings.LastIndex(lastSeg, "/"); idx >= 0 {
			lastSeg = lastSeg[idx+1:]
		}
		isFile := strings.Contains(lastSeg, ".")
		// 非文件路径(含根路径 /) → 一律走 index.html 且不缓存,
		// 保证发版后浏览器总能拿到最新的资源入口引用。
		if !isFile {
			indexPath := distDir + "/index.html"
			if b, err := os.ReadFile(indexPath); err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.Write(b)
				return
			}
		}
		if strings.HasSuffix(p, ".css") {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		} else if strings.HasSuffix(p, ".js") {
			w.Header().Set("Content-Type", "application/javascript")
		} else if strings.HasSuffix(p, ".svg") {
			w.Header().Set("Content-Type", "image/svg+xml")
		} else if strings.HasSuffix(p, ".woff") {
			w.Header().Set("Content-Type", "font/woff")
		} else if strings.HasSuffix(p, ".woff2") {
			w.Header().Set("Content-Type", "font/woff2")
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		fileServer.ServeHTTP(w, r)
	})

	log.Println("[main] " + banner)
	log.Println("[main] OpsCore demo 已启动 -> http://" + addr)
	log.Println("[main] 日志文件: " + filepath.Join(dataDir, "opscore.log"))
	handler := recoverMiddleware(cors(auth.Middleware(mux)))

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	if *flagTLSCert != "" && *flagTLSKey != "" {
		log.Printf("[main] HTTPS 监听 %s (cert=%s)", addr, *flagTLSCert)
		go func() { errCh <- srv.ListenAndServeTLS(*flagTLSCert, *flagTLSKey) }()
	} else {
		if auth.GetToken() == "" {
			log.Printf("[安全警告] 未设置访问 Token 且未启用 TLS, 所有 API 处于无鉴权明文状态; 生产环境请 POST /api/auth/token 设置并配合 -tls-cert/-tls-key 或反向代理使用")
		}
		go func() { errCh <- srv.ListenAndServe() }()
	}

	// 优雅退出: SIGTERM/SIGINT → 停新任务(维护模式) → 等在跑的 CI/CD 排水 → 关 HTTP → defer 收尾。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		log.Fatalf("[main] HTTP 服务退出: %v", err)
	case sig := <-sigCh:
		log.Printf("[shutdown] 收到信号 %v, 开始优雅退出", sig)
	}

	// 1) 排水: 拒绝新的 CI/CD 运行, 等已排队的跑完 (默认最多 30s, OPSCORE_SHUTDOWN_WAIT 可调, 如 2m)
	cicdEngine.SetMaintenance(true)
	wait := 30 * time.Second
	if v := strings.TrimSpace(os.Getenv("OPSCORE_SHUTDOWN_WAIT")); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil && d >= 0 {
			wait = d
		}
	}
	if n := cicdEngine.ActiveRuns(); n > 0 {
		log.Printf("[shutdown] 等待 %d 个在跑的 CI/CD 运行结束 (最多 %s)...", n, wait)
	}
	deadline := time.Now().Add(wait)
	for cicdEngine.ActiveRuns() > 0 && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if n := cicdEngine.ActiveRuns(); n > 0 {
		log.Printf("[shutdown] 仍有 %d 个 CI/CD 运行未结束, 继续退出 (重启后会被标记 failed)", n)
	}

	// 2) 关 HTTP: 不再接新连接, 等在途请求结束 (SSE/WS 会被取消)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = agentWS.Shutdown(shutdownCtx)
	log.Println("[shutdown] 已停止监听, 执行收尾...")
}

// recoverMiddleware 兜住 HTTP handler 里的 panic: 记堆栈 + 回 500, 不让整个进程退出。
// 注意不包裹 ResponseWriter (SSE 的 http.Flusher 断言必须保持原样)。
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[panic] %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal server error"}`))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// applyDefaultMemoryLimit 未显式设置 GOMEMLIMIT 时, 给 Go 运行时一个默认软上限(总内存 75%)。
// 单进程里 dbmanager/cicd/k8s 采样共用同一个堆, 不设上限时 GC 会等到堆翻倍才动, 容易顶到系统 OOM。
func applyDefaultMemoryLimit() {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	if v, err := mem.VirtualMemory(); err == nil && v.Total > 0 {
		lim := int64(v.Total) * 3 / 4
		debug.SetMemoryLimit(lim)
		log.Printf("[runtime] GOMEMLIMIT 默认 %d MiB (总内存 75%%)", lim>>20)
	}
}

// resolveAgentAddr returns the WebSocket URL for remote agents to connect back.
// Priority: OPCORE_AGENT_SERVER env > auto-detect non-loopback IP > 127.0.0.1 (warning)
func resolveAgentAddr(listenAddr string) string {
	if env := os.Getenv("OPCORE_AGENT_SERVER"); env != "" {
		log.Printf("[agent] 使用环境变量 OPCORE_AGENT_SERVER=%s", env)
		return env
	}
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		port = listenAddr
	}
	portPart := ":" + port

	// isRFC1918 判断是否为内网私有地址（优先选择）
	isRFC1918 := func(ip net.IP) bool {
		if ip[0] == 10 {
			return true
		}
		if ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31 {
			return true
		}
		if ip[0] == 192 && ip[1] == 168 {
			return true
		}
		return false
	}

	var best, fallback string
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.IsLoopback() || ipnet.IP.To4() == nil {
				continue
			}
			url := fmt.Sprintf("ws://%s%s/ws/agent", ipnet.IP.String(), portPart)
			if isRFC1918(ipnet.IP) && best == "" {
				best = url
			} else if fallback == "" {
				fallback = url
			}
		}
	}
	chosen := best
	if chosen == "" {
		chosen = fallback
	}
	if chosen != "" {
		log.Printf("[agent] Agent 服务地址: %s", chosen)
		if best == "" {
			log.Printf("[agent] 注意: 未检测到内网 IP, 可能无法从远端主机连接, 请设置 OPCORE_AGENT_SERVER")
		}
		return chosen
	}
	log.Println("[agent] 警告: 无法检测本机 IP, 请设置 OPCORE_AGENT_SERVER 环境变量")
	return fmt.Sprintf("ws://127.0.0.1%s/ws/agent", portPart)
}

func registerCoreModules(r *registry.Registry) {
	man := func(id, name, icon, routePath, group, desc string) registry.Manifest {
		return registry.Manifest{ID: id, Name: name, Icon: icon, RoutePath: routePath, Group: group, Description: desc}
	}
	// manHS 标记"功能跟随全局主机上下文"的模块(前端外壳据此呈现主机切换语义)
	manHS := func(id, name, icon, routePath, group, desc string) registry.Manifest {
		m := man(id, name, icon, routePath, group, desc)
		m.HostSensitive = true
		return m
	}

	type modCfg struct {
		m      registry.Manifest
		routes []registry.Route
	}

	modules := []modCfg{
		{man("resources", "系统资源", "cpu", "/resources", "core", "CPU / 内存 / 磁盘 / 网络 实时多图式可视化"), []registry.Route{
			{Path: "/api/core/resources", Handler: handlers.Resources},
			{Path: "/api/core/resources/overview", Handler: handlers.MultiOverview},
			{Path: "/api/core/disk/children", Handler: handlers.DiskChildren},
		}},
		{man("services", "服务发现", "server", "/services", "core", "运行服务启停 / 重启,查看单元文件与日志位置,容器与站点检测"), []registry.Route{
			{Path: "/api/core/services", Handler: handlers.ServicesList},
			{Path: "/api/core/services/action", Handler: handlers.ServiceAction},
			{Path: "/api/core/services/logs", Handler: handlers.ServiceLogsHandler},
			{Path: "/api/core/apps", Handler: handlers.AppsHandler},
			{Path: "/api/core/apps/containers/detail", Handler: handlers.AppContainerDetailHandler},
			{Path: "/api/core/apps/sites/stats", Handler: handlers.AppSiteStatsHandler},
		}},
		{man("network", "防火墙和网络", "network", "/network", "core", "网络接口 / 监听端口 / 防火墙状态与规则(高危,需确认+审计)"), []registry.Route{
			{Path: "/api/core/network", Handler: handlers.Network},
			{Path: "/api/core/network/config", Handler: handlers.NetConfigHandler},
			{Path: "/api/core/network/topology", Handler: handlers.TopologyHandler},
			{Path: "/api/core/netconfig/connections", Handler: handlers.NetConnections},
			{Path: "/api/core/netconfig/connection", Handler: handlers.NetConnectionAction},
			{Path: "/api/core/firewall", Handler: handlers.FirewallStatusHandler},
			{Path: "/api/core/firewall/rules", Handler: handlers.FirewallRules},
			{Path: "/api/core/firewall/action", Handler: handlers.FirewallAction},
			{Path: "/api/core/firewall/audit", Handler: handlers.FirewallAudit},
			{Path: "/api/core/firewall/zones", Handler: handlers.FirewallZones},
			{Path: "/api/core/firewall/rich-rules", Handler: handlers.FirewallRichRules},
			{Path: "/api/core/firewall/forward-ports", Handler: handlers.FirewallForwardPorts},
			{Path: "/api/core/lldp", Handler: handlers.LldpHandler},
		}},
		{man("diagnostics", "系统诊断", "activity", "/diagnostics", "core", "网络诊断 / 登录审计 / 系统更新"), []registry.Route{
			{Path: "/api/core/diagnostics", Handler: handlers.DiagnosticsInfo},
			{Path: "/api/core/diagnostics/network", Handler: handlers.NetworkDiagHandler},
			{Path: "/api/core/diagnostics/login-audit", Handler: handlers.LoginAuditHandler},
			{Path: "/api/core/diagnostics/updates", Handler: handlers.UpdatesHandler},
			{Path: "/api/core/diagnostics/updates/install", Handler: handlers.UpdatesInstallHandler},
		}},
		{man("tasks", "任务与存储", "clipboard", "/tasks", "core", "定时任务 / 磁盘挂载 / LVM 管理 / SMART 健康"), []registry.Route{
			{Path: "/api/core/tasks/crontab", Handler: handlers.CrontabHandler},
			{Path: "/api/core/tasks/disks", Handler: handlers.DisksHandler},
			{Path: "/api/core/tasks/disks/action", Handler: handlers.DiskActionHandler},
			{Path: "/api/core/lvm", Handler: handlers.LvmHandler},
			{Path: "/api/core/disk-clean/rules", Handler: handlers.DiskCleanRulesHandler},
			{Path: "/api/core/disk-clean/schedules", Handler: handlers.DiskCleanSchedulesHandler},
			{Path: "/api/core/disk-clean/run", Handler: handlers.DiskCleanRunHandler},
			{Path: "/api/core/disk-clean/logs", Handler: handlers.DiskCleanLogsHandler},
			{Path: "/api/core/platform/inventory", Handler: handlers.PlatformInventoryHandler},
			{Path: "/api/core/platform/profile", Handler: handlers.PlatformProfileHandler},
		}},
		{man("ansible", "Ansible 多机管理", "terminal", "/ansible", "core", "批量主机管理 / 库存清单 / Playbook / Ad-hoc"), []registry.Route{
			{Path: "/api/ansible/hosts", Handler: handlers.AnsibleHostsList},
			{Path: "/api/ansible/hosts/add", Handler: handlers.AnsibleHostsAdd},
			{Path: "/api/ansible/hosts/batch-add", Handler: handlers.AnsibleHostsBatchAdd},
			{Path: "/api/ansible/hosts/remove", Handler: handlers.AnsibleHostsRemove},
			{Path: "/api/ansible/hosts/update", Handler: handlers.AnsibleHostsUpdate},
			{Path: "/api/ansible/hosts/test", Handler: handlers.AnsibleHostsTest},
			{Path: "/api/ansible/hosts/status", Handler: handlers.HostsStatus},
			{Path: "/api/ansible/ping", Handler: handlers.AnsiblePing},
			{Path: "/api/ansible/adhoc", Handler: handlers.AnsibleAdhoc},
			{Path: "/api/ansible/playbook/exec", Handler: handlers.AnsiblePlaybookExec},
			{Path: "/api/ansible/sse/ping", Handler: handlers.AnsibleSSEPing},
			{Path: "/api/ansible/sse/adhoc", Handler: handlers.AnsibleSSEAdhoc},
			{Path: "/api/ansible/sse/playbook", Handler: handlers.AnsibleSSEPlaybookExec},
			{Path: "/api/ansible/inventories", Handler: handlers.AnsibleInventoriesList},
			{Path: "/api/ansible/inventory/get", Handler: handlers.AnsibleInventoryGet},
			{Path: "/api/ansible/inventory/create", Handler: handlers.AnsibleInventoryCreate},
			{Path: "/api/ansible/inventory/delete", Handler: handlers.AnsibleInventoryDelete},
			{Path: "/api/ansible/inventory/render", Handler: handlers.AnsibleInventoryRender},
			{Path: "/api/ansible/inventory/import-hosts", Handler: handlers.AnsibleInventoryImportHosts},
			{Path: "/api/ansible/inventory/save", Handler: handlers.AnsibleInventorySave},
			{Path: "/api/ansible/inventory/host-add", Handler: handlers.AnsibleInventoryHostAdd},
			{Path: "/api/ansible/inventory/host-remove", Handler: handlers.AnsibleInventoryHostRemove},
			{Path: "/api/ansible/inventory/host-groups", Handler: handlers.AnsibleHostGroups},
			{Path: "/api/ansible/host-groups", Handler: handlers.HostGroupsHandler},
			{Path: "/api/ansible/playbooks", Handler: handlers.AnsiblePlaybooksList},
			{Path: "/api/ansible/playbook/get", Handler: handlers.AnsiblePlaybookGet},
			{Path: "/api/ansible/playbook/save", Handler: handlers.AnsiblePlaybookSave},
			{Path: "/api/ansible/playbook/delete", Handler: handlers.AnsiblePlaybookDelete},
			{Path: "/api/ansible/history", Handler: handlers.AnsibleHistory},
			{Path: "/api/ansible/history/clear", Handler: handlers.AnsibleHistoryClear},
			{Path: "/api/ansible/history/rerun", Handler: handlers.AnsibleHistoryRerun},
			{Path: "/api/ansible/templates", Handler: handlers.AnsibleTemplatesList},
			{Path: "/api/ansible/template/create", Handler: handlers.AnsibleTemplateCreate},
			{Path: "/api/ansible/ssh/keys", Handler: handlers.SSHCmdListKeys},
			{Path: "/api/ansible/ssh/generate", Handler: handlers.SSHCmdGenerate},
			{Path: "/api/ansible/ssh/delete", Handler: handlers.SSHCmdDeleteKey},
			{Path: "/api/ansible/ssh/deploy", Handler: handlers.SSHCmdDeploy},
			{Path: "/api/ansible/ssh/test", Handler: handlers.SSHCmdTest},
			{Path: "/api/ansible/ssh/bind", Handler: handlers.SSHCmdBind},
		}},
		{man("cicd", "CI/CD 流水线", "cicd", "/cicd", "core", "流水线编排 / 多主机构建部署 / Webhook·定时·手动触发 / 实时日志"), []registry.Route{
			{Path: "/api/cicd/pipelines", Handler: handlers.CicdPipelines},
			{Path: "/api/cicd/pipeline/get", Handler: handlers.CicdPipelineGet},
			{Path: "/api/cicd/pipeline/save", Handler: handlers.CicdPipelineSave},
			{Path: "/api/cicd/pipeline/delete", Handler: handlers.CicdPipelineDelete},
			{Path: "/api/cicd/pipeline/run", Handler: handlers.CicdPipelineRun},
			{Path: "/api/cicd/run/cancel", Handler: handlers.CicdRunCancel},
			{Path: "/api/cicd/run/approve", Handler: handlers.CicdRunApprove},
			{Path: "/api/cicd/run/delete", Handler: handlers.CicdRunDelete},
			{Path: "/api/cicd/maintenance", Handler: handlers.CicdMaintenance},
			{Path: "/api/cicd/artifact/download", Handler: handlers.CicdArtifactDownload},
			{Path: "/api/cicd/actions", Handler: handlers.CicdActions},
			{Path: "/api/cicd/actions/preview", Handler: handlers.CicdActionPreview},
			{Path: "/api/cicd/run/log/download", Handler: handlers.CicdRunLogDownload},
			{Path: "/api/cicd/pipeline/export", Handler: handlers.CicdPipelineExport},
			{Path: "/api/cicd/pipeline/import", Handler: handlers.CicdPipelineImport},
			{Path: "/api/cicd/pipeline/nextfire", Handler: handlers.CicdNextFire},
			{Path: "/api/cicd/runs", Handler: handlers.CicdRuns},
			{Path: "/api/cicd/run/get", Handler: handlers.CicdRunGet},
			{Path: "/api/cicd/run/log", Handler: handlers.CicdRunLog},
			{Path: "/api/cicd/run/stream", Handler: handlers.CicdRunStream},
			{Path: "/api/cicd/webhook/", Handler: handlers.CicdWebhook},
			{Path: "/api/cicd/badge/", Handler: handlers.CicdBadge},
			{Path: "/api/cicd/audit", Handler: handlers.CicdAudit},
			{Path: "/api/cicd/nginx/probe", Handler: handlers.CicdNginxProbe},
			{Path: "/api/cicd/nginx/apply", Handler: handlers.CicdNginxApply},
			{Path: "/api/cicd/overview", Handler: handlers.CicdOverview},
			{Path: "/api/cicd/credentials", Handler: handlers.CicdCredentials},
			{Path: "/api/cicd/credential/save", Handler: handlers.CicdCredentialSave},
			{Path: "/api/cicd/credential/delete", Handler: handlers.CicdCredentialDelete},
			{Path: "/api/cicd/repos", Handler: handlers.CicdRepos},
			{Path: "/api/cicd/repo/save", Handler: handlers.CicdRepoSave},
			{Path: "/api/cicd/repo/delete", Handler: handlers.CicdRepoDelete},
			{Path: "/api/cicd/repo/test", Handler: handlers.CicdRepoTest},
			{Path: "/api/cicd/repo/branches", Handler: handlers.CicdRepoBranches},
			{Path: "/api/cicd/registries", Handler: handlers.CicdRegistries},
			{Path: "/api/cicd/registry/save", Handler: handlers.CicdRegistrySave},
			{Path: "/api/cicd/registry/delete", Handler: handlers.CicdRegistryDelete},
			{Path: "/api/cicd/registry/test", Handler: handlers.CicdRegistryTest},
			{Path: "/api/cicd/scripts", Handler: handlers.CicdScripts},
			{Path: "/api/cicd/script/save", Handler: handlers.CicdScriptSave},
			{Path: "/api/cicd/script/delete", Handler: handlers.CicdScriptDelete},
		}},
		{man("plugins", "插件中心", "puzzle", "/plugins", "plugin", "可插拔模块管理"), []registry.Route{
			{Path: "/api/plugins", Handler: handlers.PluginList},
			{Path: "/api/plugins/", Handler: handlers.PluginAction},
		}},
		{manHS("containers", "容器管理", "box", "/containers", "plugin", "Docker 管理(启停/删除/日志/镜像/连接走向/策略修改) + Kubernetes 多集群管理(只读)"), []registry.Route{
			{Path: "/api/plugins/containers/list", Handler: handlers.ContainerListHandler},
			{Path: "/api/plugins/containers/detail", Handler: handlers.ContainerDetailHandler},
			{Path: "/api/plugins/containers/action", Handler: handlers.ContainerActionHandler},
			{Path: "/api/plugins/containers/images", Handler: handlers.ContainerImagesHandler},
			{Path: "/api/plugins/containers/logs", Handler: handlers.ContainerLogsHandler},
			{Path: "/api/plugins/containers/flows", Handler: handlers.ContainerFlowsHandler},
			{Path: "/api/plugins/containers/docker/image/action", Handler: handlers.DockerImageActionHandler},
			{Path: "/api/plugins/containers/docker/tool/action", Handler: handlers.DockerToolActionHandler},
			{Path: "/api/plugins/containers/docker/registries", Handler: handlers.DockerRegistriesHandler},
			{Path: "/api/plugins/containers/docker/build", Handler: handlers.DockerBuildHandler},
			{Path: "/api/plugins/containers/docker/pull/async", Handler: handlers.DockerPullAsyncHandler},
			{Path: "/api/plugins/containers/docker/pull/progress", Handler: handlers.DockerPullProgressHandler},
			{Path: "/api/plugins/containers/docker/compose", Handler: handlers.DockerComposeHandler},
			{Path: "/api/plugins/containers/docker/swarm", Handler: handlers.DockerSwarmHandler},
			{Path: "/api/plugins/containers/docker/swarm/action", Handler: handlers.DockerSwarmActionHandler},
			{Path: "/api/plugins/containers/docker/exec", Handler: handlers.DockerExecHandler},
			{Path: "/api/plugins/containers/docker/container/run", Handler: handlers.DockerContainerRunHandler},
			{Path: "/api/plugins/containers/docker/container/config", Handler: handlers.DockerContainerConfigHandler},
			{Path: "/api/plugins/containers/docker/volumes", Handler: handlers.DockerVolumesHandler},
			{Path: "/api/plugins/containers/docker/volumes/action", Handler: handlers.DockerVolumesActionHandler},
			{Path: "/api/plugins/containers/docker/networks", Handler: handlers.DockerNetworksHandler},
			{Path: "/api/plugins/containers/docker/networks/action", Handler: handlers.DockerNetworksActionHandler},
			{Path: "/api/plugins/containers/docker/image/tag", Handler: handlers.DockerImageTagHandler},
			{Path: "/api/plugins/containers/docker/image/push", Handler: handlers.DockerImagePushHandler},
			{Path: "/api/plugins/containers/docker/container/stats", Handler: handlers.DockerContainerStatsHandler},
			{Path: "/api/plugins/containers/docker/image/history", Handler: handlers.DockerImageHistoryHandler},
			{Path: "/api/plugins/containers/k8s/clusters", Handler: handlers.K8sClustersHandler},
			{Path: "/api/plugins/containers/k8s/certs/inspect", Handler: handlers.K8sCertsInspectHandler},
			{Path: "/api/plugins/containers/k8s/certs/renew", Handler: handlers.K8sCertsRenewHandler},
			{Path: "/api/plugins/containers/k8s/certs/binary/plan", Handler: handlers.K8sBinaryPlanHandler},
			{Path: "/api/plugins/containers/k8s/certs/binary/renew", Handler: handlers.K8sBinaryRenewHandler},
			{Path: "/api/plugins/containers/k8s/certs/binary/rollback", Handler: handlers.K8sBinaryRollbackHandler},
			{Path: "/api/plugins/containers/k8s/kubeconfig/default", Handler: handlers.K8sDefaultKubeconfigHandler},
			{Path: "/api/plugins/containers/k8s/kubeconfig/remote", Handler: handlers.K8sKubeconfigFromHostHandler},
			{Path: "/api/plugins/containers/k8s/cluster/action", Handler: handlers.K8sClusterActionHandler},
			{Path: "/api/plugins/containers/k8s/apply", Handler: handlers.K8sApplyHandler},
			{Path: "/api/plugins/containers/k8s/overview", Handler: handlers.K8sOverviewHandler},
			{Path: "/api/plugins/containers/k8s/pod/detail", Handler: handlers.K8sPodDetailHandler},
			{Path: "/api/plugins/containers/k8s/pod/related", Handler: handlers.K8sPodRelatedHandler},
			{Path: "/api/plugins/containers/k8s/pod/log", Handler: handlers.K8sPodLogHandler},
			{Path: "/api/plugins/containers/k8s/pod/exec", Handler: handlers.K8sPodExecHandler},
			{Path: "/api/plugins/containers/k8s/yaml", Handler: handlers.K8sYamlHandler},
			{Path: "/api/plugins/containers/k8s/describe", Handler: handlers.K8sDescribeHandler},
			{Path: "/api/plugins/containers/k8s/events/aggregate", Handler: handlers.K8sEventsAggregateHandler},
			{Path: "/api/plugins/containers/k8s/events/by-object", Handler: handlers.K8sObjectEventsHandler},
			{Path: "/api/plugins/containers/k8s/helm/releases", Handler: handlers.K8sHelmReleasesHandler},
			{Path: "/api/plugins/containers/k8s/helm/history", Handler: handlers.K8sHelmHistoryHandler},
			{Path: "/api/plugins/containers/k8s/helm/values", Handler: handlers.K8sHelmValuesHandler},
			{Path: "/api/plugins/containers/k8s/helm/install", Handler: handlers.K8sHelmInstallHandler},
			{Path: "/api/plugins/containers/k8s/helm/rollback", Handler: handlers.K8sHelmRollbackHandler},
			{Path: "/api/plugins/containers/k8s/helm/uninstall", Handler: handlers.K8sHelmUninstallHandler},
			{Path: "/api/plugins/containers/k8s/helm/search", Handler: handlers.K8sHelmSearchHandler},
			{Path: "/api/plugins/containers/k8s/resource/action", Handler: handlers.K8sResourceActionHandler},
			{Path: "/api/plugins/containers/k8s/resources/action", Handler: handlers.K8sBatchActionHandler},
			{Path: "/api/plugins/containers/k8s/replicas", Handler: handlers.K8sReplicasHandler},
			{Path: "/api/plugins/containers/k8s/rollout/history", Handler: handlers.K8sRolloutHistoryHandler},
			{Path: "/api/plugins/containers/k8s/yaml/save", Handler: handlers.K8sYamlSaveHandler},
			{Path: "/api/plugins/containers/k8s/metrics/nodes", Handler: handlers.K8sNodeMetricsHandler},
			{Path: "/api/plugins/containers/k8s/etcd", Handler: handlers.K8sEtcdHandler},
			{Path: "/api/plugins/containers/k8s/etcd-apply/preview", Handler: handlers.K8sEtcdApplyPreviewHandler},
			{Path: "/api/plugins/containers/k8s/etcd-apply", Handler: handlers.K8sEtcdApplyHandler},
			{Path: "/api/plugins/containers/k8s/metrics/pods", Handler: handlers.K8sPodMetricsHandler},
			{Path: "/api/plugins/containers/k8s/metrics/history", Handler: handlers.K8sMetricsHistoryHandler},
			{Path: "/api/plugins/containers/k8s/resources", Handler: handlers.K8sResourcesHandler},
			// 资源 × 操作 通用化(action catalog)
			{Path: "/api/plugins/containers/k8s/action-catalog", Handler: handlers.K8sActionCatalogHandler},
			{Path: "/api/plugins/containers/k8s/action-preview", Handler: handlers.K8sActionPreviewHandler},
			{Path: "/api/plugins/containers/k8s/action", Handler: handlers.K8sActionHandler},
			{Path: "/api/plugins/containers/k8s/node-join-command", Handler: handlers.K8sNodeJoinCommandHandler},
			{Path: "/api/plugins/containers/k8s/feature-flags", Handler: handlers.K8sFeatureFlagsHandler},
			{Path: "/api/plugins/containers/k8s/crds", Handler: handlers.K8sCRDsHandler},
			// WS 通道
			{Path: "/api/plugins/containers/k8s/pod/exec/ws", Handler: handlers.K8sPodExecWSHandler},
			{Path: "/api/plugins/containers/k8s/pod/logs/stream", Handler: handlers.K8sPodLogsStreamWSHandler},
			{Path: "/api/plugins/containers/k8s/port-forward/ws", Handler: handlers.K8sPortForwardWSHandler},
			{Path: "/api/plugins/containers/k8s/cp/ws", Handler: handlers.K8sCpWSHandler},
		}},
	}

	// 全量注册路由(含未激活插件): 侧栏由 /api/manifest 实时过滤,
	// 插件 API 由 handler 内 pluginGuard 守卫 —— 接入/停用即时生效, 不再依赖重启
	for _, m := range modules {
		r.Register(&registry.Module{Manifest: m.m, Routes: m.routes})
	}
}

func cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if isLocalOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func isLocalOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

const banner = `
  ============================================

 ██████╗ ██████╗ ███████╗ ██████╗ ██████╗ ██████╗ ███████╗
██╔═══██╗██╔══██╗██╔════╝██╔════╝██╔═══██╗██╔══██╗██╔════╝
██║   ██║██████╔╝███████╗██║     ██║   ██║██████╔╝█████╗  
██║   ██║██╔═══╝ ╚════██║██║     ██║   ██║██╔══██╗██╔══╝  
╚██████╔╝██║     ███████║╚██████╗╚██████╔╝██║  ██║███████╗
 ╚═════╝ ╚═╝     ╚══════╝ ╚═════╝ ╚═════╝ ╚═╝  ╚═╝╚══════╝
                                                       
        opscore starting...

      :::        ::::::::::: ::::::::::: :::::::::: 
     :+:            :+:         :+:     :+:         
    +:+            +:+         +:+     +:+          
   +#+            +#+         +#+     +#++:++#      
  +#+            +#+         +#+     +#+            
 #+#            #+#         #+#     #+#             
########## ###########     ###     ##########       

  ============================================`

// startLogRotation 按大小轮转应用日志(opscore.log → .1 → .2 …, 超出 keep 份的删掉)。
// 为什么需要: 这个文件之前没有上限, 刷屏几天就涨到 95MB; 而 logmonitor 又把它当文件源采着 ——
// 越大的文件, 全量扫描与按 offset 回看正文都越难受。
// Windows 上打开着的文件不能改名, 所以顺序必须是: 关句柄 → 改名 → 重开 → 重新挂 SetOutput。
func startLogRotation(path string, cur *os.File, maxBytes int64, keep int) {
	var mu sync.Mutex
	file := cur
	open := func() (*os.File, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	rename := func(from, to string) error {
		// Windows 上别的进程(采集器按 offset 回读日志)短暂持有句柄时改名会失败, 退避重试几次
		var err error
		for i := 0; i < 5; i++ {
			if err = os.Rename(from, to); err == nil {
				return nil
			}
			time.Sleep(300 * time.Millisecond)
		}
		return err
	}
	check := func() {
		fi, err := os.Stat(path)
		if err != nil || fi.Size() < maxBytes {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fi, err = os.Stat(path)
		if err != nil || fi.Size() < maxBytes {
			return
		}
		_ = file.Close()
		for i := keep - 1; i >= 1; i-- {
			older, newer := logRotated(path, i), logRotated(path, i+1)
			if _, e := os.Stat(older); e == nil {
				_ = rename(older, newer)
			}
		}
		if rerr := rename(path, logRotated(path, 1)); rerr != nil {
			log.Printf("[log] 应用日志轮转失败(%v), 下轮再试", rerr)
		} else {
			log.Printf("[log] 应用日志已轮转(%d 份保留, 每份 %dMB)", keep, maxBytes>>20)
		}
		if f, e := open(); e == nil {
			file = f
			log.SetOutput(io.MultiWriter(os.Stderr, file))
		} else {
			log.SetOutput(os.Stderr)
		}
	}
	safego.Go(func() {
		check() // 启动时先查一次: 文件已经超限就别等到下一个 tick
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for range t.C {
			check()
		}
	})
}

func logRotated(path string, idx int) string {
	return fmt.Sprintf("%s.%d", path, idx)
}

// guardPluginRoutes 给独立注册的插件模块路由统一套上激活守卫。
// containers 的 handler 是逐个手写 pluginGuard 的; dbmanager/logmonitor 的 65+33 条路由
// 在注册处统一包一层, 语义与 handlers.pluginGuard 完全一致: 未激活 → 403 {"error":"插件未激活"}。
func guardPluginRoutes(m *registry.Module, id string) {
	for i := range m.Routes {
		next := m.Routes[i].Handler
		m.Routes[i].Handler = func(w http.ResponseWriter, r *http.Request) {
			if !module.IsPluginActive(id) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"插件未激活"}`))
				return
			}
			next(w, r)
		}
	}
}

// hostExecAdapter 把 handlers 的目标机执行能力适配成 dbmanager.HostExecutor。
// 放在 main.go 里是为了让"模块层不依赖 HTTP 层"这条边界保持干净 —— 接线在装配处做。
type hostExecAdapter struct{}

func (hostExecAdapter) RunOnHost(hostID string, argv []string) (string, error) {
	return handlers.RunOnTarget(hostID, argv)
}

func (hostExecAdapter) IsLocal(hostID string) bool {
	return handlers.IsLocalTarget(hostID)
}

func (hostExecAdapter) ExecWithInput(hostID string, cmd string, input []byte) error {
	return handlers.ExecWithInputOnTarget(hostID, cmd, input)
}

func (hostExecAdapter) RunOnHostWithEnv(hostID string, env map[string]string, argv []string) (string, error) {
	return handlers.RunOnTargetWithEnv(hostID, env, argv)
}
