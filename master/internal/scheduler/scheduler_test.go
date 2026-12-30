package scheduler_test

import (
	"math"
	"strings"
	"testing"

	"github.com/pocket-cluster/pocket-cluster/master/internal/registry"
	"github.com/pocket-cluster/pocket-cluster/master/internal/scheduler"
)

func online(id, addr string, memFree int64) registry.Node {
	return registry.Node{
		ID:         id,
		Addr:       addr,
		MemFreeMB:  memFree,
		Status:     registry.StatusOnline,
		MemTotalMB: memFree,
	}
}

func sum(ts []float64) float64 {
	var s float64
	for _, v := range ts {
		s += v
	}
	return s
}

// TestBuildPlanSortsByFreeMemoryDesc 覆盖按可用内存从大到小排序。
func TestBuildPlanSortsByFreeMemoryDesc(t *testing.T) {
	nodes := []registry.Node{
		online("worker-1", "127.0.0.1:50052", 600),
		online("worker-2", "127.0.0.1:50053", 1400),
		online("worker-3", "127.0.0.1:50054", 900),
	}
	plan := scheduler.BuildPlan(nodes, 1.5)
	if !plan.Enough {
		t.Fatalf("expected enough memory, got reason: %s", plan.Reason)
	}
	want := []string{
		"tcp://127.0.0.1:50053",
		"tcp://127.0.0.1:50054",
		"tcp://127.0.0.1:50052",
	}
	for i := range want {
		if plan.RpcEndpoints[i] != want[i] {
			t.Fatalf("endpoints not sorted by free memory desc: got %v, want %v",
				plan.RpcEndpoints, want)
		}
	}
}

// TestBuildPlanStableForEqualFreeMemory 覆盖相同空闲内存时保持输入顺序（稳定）。
func TestBuildPlanStableForEqualFreeMemory(t *testing.T) {
	nodes := []registry.Node{
		online("worker-a", "127.0.0.1:50052", 1000),
		online("worker-b", "127.0.0.1:50053", 1000),
	}
	plan := scheduler.BuildPlan(nodes, 1.0)
	if !plan.Enough {
		t.Fatalf("expected enough memory, got reason: %s", plan.Reason)
	}
	if plan.RpcEndpoints[0] != "tcp://127.0.0.1:50052" ||
		plan.RpcEndpoints[1] != "tcp://127.0.0.1:50053" {
		t.Fatalf("equal free memory should keep input order, got %v", plan.RpcEndpoints)
	}
}

// TestBuildPlanSkipsOfflineNodes 覆盖离线节点不参与调度。
func TestBuildPlanSkipsOfflineNodes(t *testing.T) {
	nodes := []registry.Node{
		online("worker-1", "127.0.0.1:50052", 1400),
		{
			ID: "worker-2", Addr: "127.0.0.1:50053", MemFreeMB: 99999,
			Status: registry.StatusOffline,
		},
	}
	plan := scheduler.BuildPlan(nodes, 1.0)
	if !plan.Enough {
		t.Fatalf("expected enough memory from online node, got reason: %s", plan.Reason)
	}
	if len(plan.RpcEndpoints) != 1 || plan.RpcEndpoints[0] != "tcp://127.0.0.1:50052" {
		t.Fatalf("offline node should be excluded, got %v", plan.RpcEndpoints)
	}
}

// TestBuildPlanInsufficientMemory 覆盖空闲内存不足时返回不可执行计划。
func TestBuildPlanInsufficientMemory(t *testing.T) {
	nodes := []registry.Node{online("worker-1", "127.0.0.1:50052", 200)}
	plan := scheduler.BuildPlan(nodes, 8.0)
	if plan.Enough {
		t.Fatal("expected plan to be insufficient")
	}
	if plan.Reason == "" {
		t.Fatal("expected non-empty reason for insufficient memory")
	}
	if len(plan.RpcEndpoints) != 0 || len(plan.Ts) != 0 {
		t.Fatalf("insufficient plan should have no endpoints/ratios, got %v / %v",
			plan.RpcEndpoints, plan.Ts)
	}
}

// TestBuildPlanTsRatiosTrackNodeCount 覆盖切分比例随节点数正确变化。
func TestBuildPlanTsRatiosTrackNodeCount(t *testing.T) {
	one := scheduler.BuildPlan([]registry.Node{
		online("worker-1", "127.0.0.1:50052", 1400),
	}, 0.5)
	if !one.Enough {
		t.Fatalf("expected enough memory, got reason: %s", one.Reason)
	}
	if len(one.Ts) != 1 || one.Ts[0] != 1.0 {
		t.Fatalf("single node should get ts=1, got %v", one.Ts)
	}

	two := scheduler.BuildPlan([]registry.Node{
		online("worker-1", "127.0.0.1:50052", 700),
		online("worker-2", "127.0.0.1:50053", 700),
	}, 0.5)
	if len(two.Ts) != 2 {
		t.Fatalf("two nodes should get two ratios, got %v", two.Ts)
	}
	if got := sum(two.Ts); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("ratios must sum to exactly 1, got %v (%v)", got, two.Ts)
	}
	if two.Ts[0] != two.Ts[1] {
		t.Fatalf("equal memory nodes should get equal ratios, got %v", two.Ts)
	}

	four := scheduler.BuildPlan([]registry.Node{
		online("worker-1", "127.0.0.1:50052", 500),
		online("worker-2", "127.0.0.1:50053", 500),
		online("worker-3", "127.0.0.1:50054", 500),
		online("worker-4", "127.0.0.1:50055", 500),
	}, 1.0)
	if len(four.Ts) != 4 {
		t.Fatalf("four nodes should get four ratios, got %v", four.Ts)
	}
	for _, v := range four.Ts {
		if v <= 0 {
			t.Fatalf("ratio must be positive, got %v", four.Ts)
		}
	}
	if got := sum(four.Ts); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("ratios must sum to exactly 1, got %v (%v)", got, four.Ts)
	}
}

// TestBuildPlanRatiosSumToExactlyOne 是本次修复的回归用例：
// 旧实现逐项 round2 后三项等分会得到 0.33/0.33/0.33（合计 0.99）。
func TestBuildPlanRatiosSumToExactlyOne(t *testing.T) {
	cases := [][]registry.Node{
		{
			online("worker-1", "127.0.0.1:50052", 700),
			online("worker-2", "127.0.0.1:50053", 700),
			online("worker-3", "127.0.0.1:50054", 700),
		},
		{
			online("worker-1", "127.0.0.1:50052", 1400),
			online("worker-2", "127.0.0.1:50053", 900),
		},
		{
			online("worker-1", "127.0.0.1:50052", 1234),
			online("worker-2", "127.0.0.1:50053", 567),
			online("worker-3", "127.0.0.1:50054", 89),
		},
	}
	for i, nodes := range cases {
		plan := scheduler.BuildPlan(nodes, 0.5)
		if !plan.Enough {
			t.Fatalf("case %d: expected enough memory, got %s", i, plan.Reason)
		}
		got := sum(plan.Ts)
		if math.Abs(got-1.0) > 1e-9 {
			t.Fatalf("case %d: ratios must sum to exactly 1, got %v (%v)", i, got, plan.Ts)
		}
		for _, v := range plan.Ts {
			if math.Abs(v*100-math.Round(v*100)) > 1e-9 {
				t.Fatalf("case %d: ratio must be a 2-decimal value, got %v", i, plan.Ts)
			}
		}
	}
}

// TestBuildPlanMinRatioFloor 覆盖"每节点至少 10%"在归一化后依然成立：
// 旧实现先抬到 0.1 再归一化，大节点 + 多个小节点时小节点会掉到 0.05~0.07。
func TestBuildPlanMinRatioFloor(t *testing.T) {
	nodes := []registry.Node{online("big", "127.0.0.1:50052", 1000)}
	for i := 0; i < 4; i++ {
		nodes = append(nodes, online(
			string(rune('a'+i)), "127.0.0.1:5006"+string(rune('0'+i)), 10))
	}
	plan := scheduler.BuildPlan(nodes, 0.2)
	if !plan.Enough {
		t.Fatalf("expected enough memory, got %s", plan.Reason)
	}
	for _, v := range plan.Ts {
		if v < scheduler.MinNodeRatio-1e-9 {
			t.Fatalf("每节点最低比例失效: got %v", plan.Ts)
		}
	}
	if got := sum(plan.Ts); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("ratios must sum to exactly 1, got %v (%v)", got, plan.Ts)
	}
}

// TestBuildPlanRejectsInvalidModelSize 覆盖 0 / 负数 / NaN / 过大输入，
// 这些输入在旧实现里会触发除零得到 NaN 并返回 200 + 空 body。
func TestBuildPlanRejectsInvalidModelSize(t *testing.T) {
	nodes := []registry.Node{online("worker-1", "127.0.0.1:50052", 1400)}
	for _, size := range []float64{0, -1, math.NaN(), math.Inf(1), 2048} {
		plan := scheduler.BuildPlan(nodes, size)
		if plan.Enough {
			t.Fatalf("size %v should be rejected, got plan %+v", size, plan)
		}
		if plan.Reason == "" {
			t.Fatalf("size %v should carry a reason", size)
		}
		if len(plan.Ts) != 0 || len(plan.RpcEndpoints) != 0 {
			t.Fatalf("size %v must not produce endpoints/ratios: %v / %v", size, plan.RpcEndpoints, plan.Ts)
		}
		for _, v := range plan.Ts {
			if math.IsNaN(v) {
				t.Fatalf("size %v produced NaN ratio", size)
			}
		}
	}
}

// TestBuildPlanSkipsZeroFreeMemory 覆盖节点上报 0 空闲内存时不产生 NaN。
func TestBuildPlanSkipsZeroFreeMemory(t *testing.T) {
	nodes := []registry.Node{
		online("worker-1", "127.0.0.1:50052", 0),
		online("worker-2", "127.0.0.1:50053", 0),
	}
	plan := scheduler.BuildPlan(nodes, 0.5)
	if plan.Enough {
		t.Fatalf("zero free memory should not be enough, got %+v", plan)
	}
	for _, v := range plan.Ts {
		if math.IsNaN(v) {
			t.Fatal("plan must not contain NaN ratios")
		}
	}
}

// TestBuildPlanHonorsCapabilities 覆盖 capabilities 从"死数据"变为有效过滤条件：
// 显式声明但不含 cpu 的节点不参与，未声明（旧客户端）视为兼容。
func TestBuildPlanHonorsCapabilities(t *testing.T) {
	nodes := []registry.Node{
		{ID: "gpu-only", Addr: "127.0.0.1:50052", MemFreeMB: 5000,
			Status: registry.StatusOnline, Capabilities: []string{"gpu"}},
		{ID: "legacy", Addr: "127.0.0.1:50053", MemFreeMB: 1400,
			Status: registry.StatusOnline},
	}
	plan := scheduler.BuildPlan(nodes, 0.5)
	if !plan.Enough {
		t.Fatalf("expected enough memory, got %s", plan.Reason)
	}
	if len(plan.RpcEndpoints) != 1 || plan.RpcEndpoints[0] != "tcp://127.0.0.1:50053" {
		t.Fatalf("gpu-only node should be filtered out, got %v", plan.RpcEndpoints)
	}
}

// TestBuildPlanArgsMatchCliArgs 覆盖结构化参数与字符串参数一致，
// 避免调用方把 cli_args 塞回 shell 展开。
func TestBuildPlanArgsMatchCliArgs(t *testing.T) {
	nodes := []registry.Node{
		online("worker-1", "127.0.0.1:50052", 700),
		online("worker-2", "127.0.0.1:50053", 700),
	}
	plan := scheduler.BuildPlan(nodes, 0.5)
	if len(plan.Args) == 0 {
		t.Fatal("Args should not be empty")
	}
	if got := strings.Join(plan.Args, " "); got != plan.CliArgs {
		t.Fatalf("Args (%q) should match CliArgs (%q)", got, plan.CliArgs)
	}
	if len(plan.Args) != 2*len(plan.RpcEndpoints)+2 {
		t.Fatalf("unexpected args layout: %v", plan.Args)
	}
	if !strings.Contains(plan.CliArgs, "-ts 0.50,0.50") {
		t.Fatalf("cli args should carry two-decimal ratios, got %q", plan.CliArgs)
	}
}
