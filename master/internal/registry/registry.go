// Package registry 维护集群节点注册表、心跳与轻量持久化。
package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// 节点状态取值。Status 是唯一权威状态，LastSeen 只表示最近一次心跳时间。
//
// StatusFailed 表示节点被显式标记失败：心跳不得把它自动改回 online，只能由
// ClearFailed 或重新 Register 恢复。否则"标记失败"会被下一次心跳（默认 10s）
// 立刻撤销，导致端口可达但推理已坏的节点继续被调度。
const (
	StatusOnline  = "online"
	StatusOffline = "offline"
	StatusFailed  = "failed"
)

// Node 描述一个推理 Worker 节点。
type Node struct {
	ID           string   `json:"id"`
	Addr         string   `json:"addr"` // llama.cpp RPC 端点，如 127.0.0.1:50052
	Arch         string   `json:"arch"` // linux-x86_64 / android-x86_64 / darwin-arm64 ...
	MemTotalMB   int64    `json:"mem_total"`
	MemFreeMB    int64    `json:"mem_free"`
	CPUs         int      `json:"cpus"`
	Capabilities []string `json:"capabilities"` // ["cpu"], 未来: ["gpu"], ["mps"]
	Status       string   `json:"status"`       // online / offline / failed
	FailedReason string   `json:"failed_reason,omitempty"`

	// LastSeen 不对外暴露：客户端关心的是 status 与 failed_reason。
	LastSeen time.Time `json:"-"`
	// OwnerIP 记录首次注册来源，用于阻止其他主机冒用同一 ID 覆盖 Addr。
	OwnerIP string `json:"-"`
}

// Registry 是线程安全的节点注册表，TTL 内无心跳视为离线。
type Registry struct {
	mu    sync.RWMutex
	nodes map[string]*Node
	ttl   time.Duration
}

// snapshot 是持久化到磁盘的注册表快照。
type snapshot struct {
	SavedAt time.Time `json:"saved_at"`
	Nodes   []Node    `json:"nodes"`
}

// New 创建注册表。ttl 为心跳过期时间。
func New(ttl time.Duration) *Registry {
	return &Registry{nodes: make(map[string]*Node), ttl: ttl}
}

// Register 注册或更新节点信息，并重置心跳时间。重复注册视为节点重启，清除失败标记。
func (r *Registry) Register(n Node) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n.Status = StatusOnline
	n.FailedReason = ""
	n.LastSeen = time.Now()
	r.nodes[n.ID] = &n
}

// Heartbeat 更新节点心跳与空闲内存。节点不存在时返回 false。
// 已标记失败的节点只刷新存活时间，状态与失败原因保持不变。
func (r *Registry) Heartbeat(id string, memFreeMB int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[id]
	if !ok {
		return false
	}
	n.LastSeen = time.Now()
	if n.Status == StatusFailed {
		return true
	}
	n.MemFreeMB = memFreeMB
	n.Status = StatusOnline
	return true
}

// MarkFailed 将节点标记为失败：置 StatusFailed、记录原因并清零心跳时间，
// 使 Online() 的 TTL 过滤即刻将其剔除。节点不存在时返回 false。
// 典型场景：Master 侧检测到 RPC 连接失败或推理报错。
func (r *Registry) MarkFailed(id string, reason string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[id]
	if !ok {
		return false
	}
	n.Status = StatusFailed
	n.FailedReason = reason
	n.LastSeen = time.Time{}
	return true
}

// ClearFailed 清除失败标记并恢复在线，重置心跳时间。节点不存在时返回 false。
func (r *Registry) ClearFailed(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[id]
	if !ok {
		return false
	}
	n.Status = StatusOnline
	n.FailedReason = ""
	n.LastSeen = time.Now()
	return true
}

// Get 返回节点的副本与是否存在。用于注册归属校验等只读判断。
func (r *Registry) Get(id string) (Node, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.nodes[id]
	if !ok {
		return Node{}, false
	}
	return copyNode(n), true
}

// Online 返回 TTL 内的在线节点列表，按 ID 排序保证调度器输入稳定。
// 判定同时要求 Status 为 online：被标记失败或已过期的节点都不会被调度。
func (r *Registry) Online() []Node {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	out := make([]Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		if n.Status != StatusOnline {
			continue
		}
		if now.Sub(n.LastSeen) < r.ttl {
			out = append(out, copyNode(n))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// All 返回全部节点（含离线，供展示）。
// 超过 TTL 未心跳的节点会在这里归一化为 offline，使 Dashboard 与 Online()
// 使用同一套新鲜度判定，不会出现"调度已剔除但页面仍显示在线"的分裂。
func (r *Registry) All() []Node {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	out := make([]Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		c := copyNode(n)
		if c.Status == StatusOnline && now.Sub(c.LastSeen) >= r.ttl {
			c.Status = StatusOffline
		}
		out = append(out, c)
	}
	return out
}

// SaveTo 把注册表以原子方式写入 path（先写 .tmp 再 rename），供 Master 重启后恢复。
func (r *Registry) SaveTo(path string) error {
	r.mu.RLock()
	snap := snapshot{SavedAt: time.Now().UTC(), Nodes: make([]Node, 0, len(r.nodes))}
	for _, n := range r.nodes {
		c := copyNode(n)
		snap.Nodes = append(snap.Nodes, c)
	}
	r.mu.RUnlock()
	sort.Slice(snap.Nodes, func(i, j int) bool { return snap.Nodes[i].ID < snap.Nodes[j].ID })

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadFrom 从 path 恢复注册表，返回恢复的节点数。
// 曾在线节点会获得一个 TTL 宽限期（LastSeen 置为当前时间）：真实存活的节点
// 靠后续心跳续期，已死亡的节点会在 TTL 后被 Online() 自动剔除。失败节点保持失败态。
func (r *Registry) LoadFrom(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var snap snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	restored := 0
	for _, n := range snap.Nodes {
		if n.ID == "" {
			continue
		}
		c := n
		c.Capabilities = append([]string(nil), n.Capabilities...)
		if c.Status == StatusFailed {
			c.LastSeen = time.Time{}
		} else {
			c.Status = StatusOnline
			c.LastSeen = now
		}
		r.nodes[c.ID] = &c
		restored++
	}
	return restored, nil
}

// copyNode 复制节点，并深拷贝切片字段，避免调用方修改内部状态。
func copyNode(n *Node) Node {
	c := *n
	c.Capabilities = append([]string(nil), n.Capabilities...)
	return c
}
