package registry_test

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pocket-cluster/pocket-cluster/master/internal/registry"
)

// TestRegisterAndHeartbeat 覆盖节点注册与心跳更新。
func TestRegisterAndHeartbeat(t *testing.T) {
	r := registry.New(30 * time.Second)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})

	nodes := r.Online()
	if len(nodes) != 1 || nodes[0].ID != "worker-1" {
		t.Fatalf("expected 1 online node worker-1, got %+v", nodes)
	}
	if nodes[0].Status != registry.StatusOnline {
		t.Fatalf("expected status online, got %q", nodes[0].Status)
	}

	if !r.Heartbeat("worker-1", 900) {
		t.Fatal("heartbeat for existing node should return true")
	}
	if r.Heartbeat("missing", 100) {
		t.Fatal("heartbeat for unknown node should return false")
	}

	nodes = r.Online()
	if len(nodes) != 1 || nodes[0].MemFreeMB != 900 {
		t.Fatalf("expected mem_free updated to 900, got %+v", nodes)
	}
}

// TestHeartbeatTTLEvictsStaleNode 覆盖 TTL 内无心跳的节点被剔除。
func TestHeartbeatTTLEvictsStaleNode(t *testing.T) {
	r := registry.New(100 * time.Millisecond)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})

	if len(r.Online()) != 1 {
		t.Fatal("node should be online right after register")
	}
	time.Sleep(150 * time.Millisecond)
	if len(r.Online()) != 0 {
		t.Fatal("node should be evicted from Online() after TTL without heartbeat")
	}
	// All() 仍保留该节点（离线展示用途）。
	if all := r.All(); len(all) != 1 {
		t.Fatalf("All() should still list the node for display, got %+v", all)
	}
}

// TestAllNormalizesStaleNodeToOffline 覆盖 All() 与 Online() 的新鲜度口径一致：
// 过期节点在展示侧也必须呈现为 offline，避免 Dashboard 显示"假在线"。
func TestAllNormalizesStaleNodeToOffline(t *testing.T) {
	r := registry.New(50 * time.Millisecond)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})
	time.Sleep(80 * time.Millisecond)

	all := r.All()
	if len(all) != 1 {
		t.Fatalf("All() should keep the node, got %+v", all)
	}
	if all[0].Status != registry.StatusOffline {
		t.Fatalf("stale node must be reported offline, got %q", all[0].Status)
	}
}

// TestOnlineAndAllReturnCopies 验证返回值是节点副本，而非内部切片引用。
func TestOnlineAndAllReturnCopies(t *testing.T) {
	r := registry.New(30 * time.Second)
	r.Register(registry.Node{
		ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400,
		Capabilities: []string{"cpu"},
	})

	got := r.Online()
	got[0].MemFreeMB = 1
	got[0].Addr = "mutated"
	got[0].Capabilities[0] = "gpu"

	again := r.Online()
	if again[0].MemFreeMB != 1400 || again[0].Addr != "127.0.0.1:50052" {
		t.Fatalf("Online() should return copies, internal node mutated: %+v", again)
	}
	if len(again[0].Capabilities) != 1 || again[0].Capabilities[0] != "cpu" {
		t.Fatalf("Online() must deep-copy Capabilities, got %+v", again[0].Capabilities)
	}

	all := r.All()
	all[0].MemFreeMB = 1
	all[0].Addr = "mutated"
	again = r.Online()
	if again[0].MemFreeMB != 1400 || again[0].Addr != "127.0.0.1:50052" {
		t.Fatalf("All() should return copies, internal node mutated: %+v", again)
	}
}

// TestConcurrentRegisterHeartbeatAndList 并发读写，配合 -race 验证无 data race。
func TestConcurrentRegisterHeartbeatAndList(t *testing.T) {
	r := registry.New(30 * time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("worker-%d", i)
			r.Register(registry.Node{
				ID:        id,
				Addr:      fmt.Sprintf("127.0.0.1:%d", 50000+i),
				MemFreeMB: int64(100 + i*100),
			})
			for j := 0; j < 50; j++ {
				r.Heartbeat(id, int64(100+j))
				_ = r.Online()
				_ = r.All()
				_, _ = r.Get(id)
			}
		}(i)
	}
	wg.Wait()
	if got := len(r.Online()); got != 8 {
		t.Fatalf("expected 8 online nodes, got %d", got)
	}
}

// TestMarkFailedExcludesFromOnline 覆盖 MarkFailed 后节点从 Online() 剔除、
// All() 保留且 FailedReason 正确。
func TestMarkFailedExcludesFromOnline(t *testing.T) {
	r := registry.New(30 * time.Second)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})

	if !r.MarkFailed("worker-1", "rpc connect timeout") {
		t.Fatal("MarkFailed should return true for existing node")
	}
	if got := r.Online(); len(got) != 0 {
		t.Fatalf("Online() should exclude failed node, got %+v", got)
	}
	all := r.All()
	if len(all) != 1 {
		t.Fatalf("All() should keep failed node for display, got %+v", all)
	}
	if all[0].Status != registry.StatusFailed || all[0].FailedReason != "rpc connect timeout" {
		t.Fatalf("failed node should carry status/reason, got %+v", all[0])
	}
}

// TestHeartbeatKeepsFailedNodeOffline 是本次修复的关键回归用例：
// 已标记失败的节点即使持续心跳，也不得被自动恢复为在线（旧实现会被 10s 内的心跳撤销，
// 使"失败剔除"形同虚设）。
func TestHeartbeatKeepsFailedNodeOffline(t *testing.T) {
	r := registry.New(30 * time.Second)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})
	r.MarkFailed("worker-1", "inference error")

	for i := 0; i < 3; i++ {
		if !r.Heartbeat("worker-1", 1400) {
			t.Fatal("heartbeat for existing (failed) node should still return true")
		}
	}
	if got := r.Online(); len(got) != 0 {
		t.Fatalf("failed node must stay out of Online() despite heartbeats, got %+v", got)
	}
	n, ok := r.Get("worker-1")
	if !ok {
		t.Fatal("node should still exist")
	}
	if n.Status != registry.StatusFailed || n.FailedReason != "inference error" {
		t.Fatalf("failed state must be preserved, got %+v", n)
	}
}

// TestClearFailedRestoresOnline 覆盖 ClearFailed 后节点恢复在线并清空失败原因。
func TestClearFailedRestoresOnline(t *testing.T) {
	r := registry.New(30 * time.Second)
	r.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400})
	r.MarkFailed("worker-1", "inference error")

	if !r.ClearFailed("worker-1") {
		t.Fatal("ClearFailed should return true for existing node")
	}
	if got := r.Online(); len(got) != 1 {
		t.Fatalf("Online() should include restored node, got %+v", got)
	}
	n := r.All()[0]
	if n.Status != registry.StatusOnline || n.FailedReason != "" {
		t.Fatalf("restored node should be online with empty reason, got %+v", n)
	}
}

// TestMarkFailedClearFailedUnknownNode 覆盖对不存在节点返回 false。
func TestMarkFailedClearFailedUnknownNode(t *testing.T) {
	r := registry.New(30 * time.Second)
	if r.MarkFailed("missing", "x") {
		t.Fatal("MarkFailed on unknown node should return false")
	}
	if r.ClearFailed("missing") {
		t.Fatal("ClearFailed on unknown node should return false")
	}
	if _, ok := r.Get("missing"); ok {
		t.Fatal("Get on unknown node should return false")
	}
}

// TestSaveAndLoadRoundTrip 覆盖 Master 重启后的注册表恢复：
// 在线节点获得 TTL 宽限恢复为在线，失败节点保持失败。
func TestSaveAndLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	src := registry.New(30 * time.Second)
	src.Register(registry.Node{ID: "worker-1", Addr: "127.0.0.1:50052", MemFreeMB: 1400, CPUs: 2, Capabilities: []string{"cpu"}})
	src.Register(registry.Node{ID: "worker-2", Addr: "127.0.0.1:50053", MemFreeMB: 900})
	src.MarkFailed("worker-2", "oom")
	if err := src.SaveTo(path); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}

	dst := registry.New(30 * time.Second)
	n, err := dst.LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 restored nodes, got %d", n)
	}
	online := dst.Online()
	if len(online) != 1 || online[0].ID != "worker-1" {
		t.Fatalf("only worker-1 should be online after reload, got %+v", online)
	}
	if online[0].MemFreeMB != 1400 || len(online[0].Capabilities) != 1 {
		t.Fatalf("restored node lost fields: %+v", online[0])
	}
	if all := dst.All(); len(all) != 2 {
		t.Fatalf("All() should list both nodes, got %+v", all)
	}
}

// TestLoadFromMissingFile 覆盖首次启动（无快照）的返回。
func TestLoadFromMissingFile(t *testing.T) {
	r := registry.New(30 * time.Second)
	path := filepath.Join(t.TempDir(), "nope.json")
	n, err := r.LoadFrom(path)
	if err == nil {
		t.Fatal("expected error for missing snapshot")
	}
	if n != 0 {
		t.Fatalf("expected 0 restored nodes, got %d", n)
	}
}
