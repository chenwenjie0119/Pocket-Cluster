// pocketd 是 Pocket-Cluster 的 Master 调度端。
// 仅使用 Go 标准库，零第三方依赖，编译后约 10MB、运行内存约 20MB。
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pocket-cluster/pocket-cluster/master/internal/config"
	"github.com/pocket-cluster/pocket-cluster/master/internal/dashboard"
	"github.com/pocket-cluster/pocket-cluster/master/internal/hoststate"
	"github.com/pocket-cluster/pocket-cluster/master/internal/registry"
	"github.com/pocket-cluster/pocket-cluster/master/internal/scheduler"
)

// maxBodyBytes 限制控制面请求体大小，避免单个巨大 body 打满内存。
const maxBodyBytes = 64 << 10

// hostStateTTL 是宿主机内存状态上报的过期时间。
// 看门狗默认 5s 上报一次，留 3 分钟宽限：看门狗退出后状态不会永久"卡"在降级态，
// 但短暂卡顿（如 docker stop 阻塞）又不会立刻把状态判成未知。
const hostStateTTL = 3 * time.Minute

func main() {
	cfg := config.Parse()
	reg := registry.New(time.Duration(cfg.NodeTTL) * time.Second)
	host := hoststate.New(hostStateTTL)

	// 重启恢复：曾在线节点按 TTL 宽限处理，真实存活的靠心跳续期。
	if cfg.StateFile != "" {
		restored, err := reg.LoadFrom(cfg.StateFile)
		switch {
		case err == nil:
			if restored > 0 {
				log.Printf("restored %d node(s) from %s (TTL grace %ds)", restored, cfg.StateFile, cfg.NodeTTL)
			}
		case errors.Is(err, fs.ErrNotExist):
			log.Printf("no registry snapshot at %s (first run)", cfg.StateFile)
		default:
			log.Printf("warn: load registry snapshot: %v", err)
		}
	}

	// persist 只在节点状态发生实质变化时落盘；心跳不落盘，避免高频写盘。
	persist := func(action string) {
		if cfg.StateFile == "" {
			return
		}
		if err := reg.SaveTo(cfg.StateFile); err != nil {
			log.Printf("warn: persist registry after %s: %v", action, err)
		}
	}

	mux := http.NewServeMux()

	// GET / 与 /dashboard 极简 Web UI 仪表盘
	mux.HandleFunc("/", dashboard.Handler(reg))
	mux.HandleFunc("/dashboard", dashboard.Handler(reg))

	// GET /api/v1/health 集群健康摘要（探针用，保持免鉴权）
	mux.HandleFunc("/api/v1/health", requireMethod(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		online := reg.Online()
		status := "ok"
		if len(online) == 0 {
			status = "degraded"
		}
		// host 字段反映宿主机侧内存红线状态：看门狗上报 high/critical 时，
		// "集群在线节点为 0" 是主动降级而不是故障，运维看 health 就能区分。
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      status,
			"nodes":       len(online),
			"max_mem_pct": cfg.MaxMemPct,
			"host":        host.View(),
		})
	}))

	// GET /api/v1/host/state 宿主机内存红线状态（看门狗上报后的只读视图）
	mux.HandleFunc("/api/v1/host/state", requireMethod(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, host.View())
	}))

	// POST /api/v1/host/state/report 看门狗上报宿主机内存状态（降级 / 恢复动作后各报一次）
	// 单独挂在 /report 子路径：GET 与 POST 语义分开，避免同一路径 GET 被误当成写入。
	mux.HandleFunc("/api/v1/host/state/report", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var req hoststate.State
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		saved := host.Update(req)
		log.Printf("host state: level=%s throttled=%v pct=%.1f stopped=%v reporter=%s",
			saved.Level, saved.Throttled, saved.Pct, saved.Stopped, saved.Reporter)
		writeJSON(w, http.StatusOK, host.View())
	}))

	// POST /api/v1/nodes/register 节点注册
	mux.HandleFunc("/api/v1/nodes/register", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			registry.Node
			Force bool `json:"force"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		n := body.Node
		if msg := validateNode(&n); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		remote := clientIP(r)
		if prev, ok := reg.Get(n.ID); ok {
			takeover := prev.Addr != n.Addr && prev.OwnerIP != "" && prev.OwnerIP != remote
			if takeover && !body.Force && cfg.APIToken == "" {
				http.Error(w,
					`node id already registered from another host; resend with "force": true to take over`,
					http.StatusConflict)
				return
			}
			if takeover {
				log.Printf("warn: node %s addr changed %s -> %s (from %s)", n.ID, prev.Addr, n.Addr, remote)
			}
		}
		n.OwnerIP = remote
		reg.Register(n)
		persist("register")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": n.ID})
	}))

	// POST /api/v1/nodes/heartbeat 节点心跳
	mux.HandleFunc("/api/v1/nodes/heartbeat", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var hb struct {
			ID      string `json:"id"`
			MemFree int64  `json:"mem_free"`
		}
		if err := decodeJSON(w, r, &hb); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hb.ID = strings.TrimSpace(hb.ID)
		if hb.ID == "" {
			http.Error(w, "id is required", http.StatusBadRequest)
			return
		}
		if hb.MemFree < 0 {
			http.Error(w, "mem_free must not be negative", http.StatusBadRequest)
			return
		}
		if !reg.Heartbeat(hb.ID, hb.MemFree) {
			// 404 是节点"自愈"的信号：客户端应重新注册（见 examples/pocket_api.py）。
			http.Error(w, "unknown node: "+hb.ID, http.StatusNotFound)
			return
		}
		if node, ok := reg.Get(hb.ID); ok && node.Status == registry.StatusFailed {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":     true,
				"status": registry.StatusFailed,
				"reason": node.FailedReason,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	// GET /api/v1/nodes 全部节点
	mux.HandleFunc("/api/v1/nodes", requireMethod(http.MethodGet, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"nodes": reg.All()})
	}))

	// POST /api/v1/nodes/fail 标记节点失败（置离线并记录原因）
	mux.HandleFunc("/api/v1/nodes/fail", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.ID = strings.TrimSpace(req.ID)
		if req.ID == "" {
			http.Error(w, "id is required", http.StatusBadRequest)
			return
		}
		if !reg.MarkFailed(req.ID, req.Reason) {
			http.Error(w, "unknown node: "+req.ID, http.StatusNotFound)
			return
		}
		persist("mark-failed")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": req.ID, "status": registry.StatusFailed})
	}))

	// POST /api/v1/nodes/recover 清除失败标记并恢复在线
	mux.HandleFunc("/api/v1/nodes/recover", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.ID = strings.TrimSpace(req.ID)
		if req.ID == "" {
			http.Error(w, "id is required", http.StatusBadRequest)
			return
		}
		if !reg.ClearFailed(req.ID) {
			http.Error(w, "unknown node: "+req.ID, http.StatusNotFound)
			return
		}
		persist("recover")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": req.ID, "status": registry.StatusOnline})
	}))

	// POST /api/v1/plan 生成推理计划
	mux.HandleFunc("/api/v1/plan", requireMethod(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ModelSizeGB float64 `json:"model_size_gb"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if math.IsNaN(req.ModelSizeGB) || math.IsInf(req.ModelSizeGB, 0) ||
			req.ModelSizeGB <= 0 || req.ModelSizeGB > scheduler.MaxModelSizeGB {
			http.Error(w,
				`model_size_gb must be a number in (0, 1024]`,
				http.StatusBadRequest)
			return
		}
		plan := scheduler.BuildPlan(reg.Online(), req.ModelSizeGB)
		writeJSON(w, http.StatusOK, plan)
	}))

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           withAuth(cfg.APIToken, mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("warn: graceful shutdown: %v", err)
		}
	}()

	if cfg.APIToken == "" {
		log.Printf("warn: no --api-token set, control plane accepts unauthenticated writes")
	}
	if strings.HasPrefix(cfg.Listen, "0.0.0.0") || strings.HasPrefix(cfg.Listen, ":") {
		log.Printf("warn: listening on %s exposes the control plane to the LAN", cfg.Listen)
	}
	log.Printf("pocketd listening on %s (state file: %q)", cfg.Listen, cfg.StateFile)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("pocketd exited: %v", err)
	}
	log.Printf("pocketd stopped")
}

// withAuth 在配置了 token 时校验控制面请求。健康检查保持开放以便探针使用；
// 浏览器访问 Dashboard 时可用 ?token=xxx 传入。
func withAuth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-Pocket-Token")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `PocketToken realm="pocketd"`)
			http.Error(w, "invalid or missing token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireMethod 统一处理"方法不允许"，避免 GET 端点接受任意方法。
func requireMethod(method string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	}
}

// validateNode 校验并规范化注册请求，返回空串表示通过。
func validateNode(n *registry.Node) string {
	n.ID = strings.TrimSpace(n.ID)
	n.Addr = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(n.Addr), "tcp://"))
	switch {
	case n.ID == "":
		return "id is required"
	case len(n.ID) > 64:
		return "id too long (max 64 chars)"
	case n.Addr == "":
		return "addr is required (host:port of the llama.cpp RPC endpoint)"
	case len(n.Addr) > 255:
		return "addr too long (max 255 chars)"
	case n.MemTotalMB < 0 || n.MemFreeMB < 0:
		return "mem_total / mem_free must not be negative"
	case n.CPUs < 0:
		return "cpus must not be negative"
	}
	return ""
}

// decodeJSON 解码请求体，限制体积并统一错误文案。
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errors.New("request body too large")
		}
		return errors.New("bad json: " + err.Error())
	}
	return nil
}

// clientIP 提取调用方 IP，用于注册归属校验。
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// writeJSON 先序列化再写响应：编码失败时返回 500，而不是 200 + 空 body。
func writeJSON(w http.ResponseWriter, status int, v any) {
	buf, err := json.Marshal(v)
	if err != nil {
		log.Printf("encode json response: %v", err)
		http.Error(w, "internal encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(append(buf, '\n')); err != nil {
		log.Printf("write json response: %v", err)
	}
}
