// Package scheduler 生成推理计划：选择节点、计算张量切分比例（-ts）。
package scheduler

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/pocket-cluster/pocket-cluster/master/internal/registry"
)

const (
	// memOverheadFactor 是权重之外的内存冗余系数：模型文件大小 × 1.2 用于覆盖
	// KV cache 与激活值等运行时开销。
	memOverheadFactor = 1.2
	// MinNodeRatio 是每个节点希望获得的最低切分比例（0.10 = 10%）。
	MinNodeRatio = 0.10
	// MaxModelSizeGB 拦截明显的非法输入（0、负数、NaN、荒谬大值）。
	MaxModelSizeGB = 1024.0
	// ratioUnits 把比例换算成"百分之几"的整数单位，保证总和可由整数精确控制。
	ratioUnits = 100
)

// ErrInvalidModelSize 表示 model_size_gb 不可用。
var ErrInvalidModelSize = errors.New("invalid model_size_gb")

// Plan 是一次推理会话的推荐配置。
type Plan struct {
	ModelSizeGB  float64   `json:"model_size_gb"`
	Enough       bool      `json:"enough"`
	RpcEndpoints []string  `json:"rpc_endpoints"`
	Ts           []float64 `json:"ts_ratios"`
	CliArgs      string    `json:"cli_args"`
	// Args 是 CliArgs 的结构化形态（不含模型路径），便于调用方直接传参，
	// 避免把字符串再塞回 shell 展开。
	Args   []string `json:"args,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// BuildPlan 根据在线节点空闲内存生成 --rpc 与 -ts 推荐。
// 切分比例以"百分之几"为单位分配，保证各项之和恒为 1.00；节点数不超过 10 时
// 每个节点至少 10%（否则无法满足，退化为纯比例分配）。
func BuildPlan(nodes []registry.Node, modelSizeGB float64) Plan {
	if math.IsNaN(modelSizeGB) || math.IsInf(modelSizeGB, 0) ||
		modelSizeGB <= 0 || modelSizeGB > MaxModelSizeGB {
		return Plan{
			ModelSizeGB: modelSizeGB,
			Enough:      false,
			Reason:      fmt.Sprintf("%v: must be in (0, %g]", ErrInvalidModelSize, float64(MaxModelSizeGB)),
		}
	}

	eligible := make([]registry.Node, 0, len(nodes))
	for _, n := range nodes {
		if n.Status != registry.StatusOnline {
			continue
		}
		if n.Addr == "" || n.MemFreeMB <= 0 {
			continue
		}
		if !supportsCPU(n.Capabilities) {
			continue
		}
		eligible = append(eligible, n)
	}
	if len(eligible) == 0 {
		return Plan{ModelSizeGB: modelSizeGB, Enough: false, Reason: "no schedulable online nodes"}
	}

	// 空闲内存大的节点优先参与并分配更多层；内存相同再比 CPU 核数，最后按 ID
	// 兜底，保证同一批节点每次得到完全一致的计划。
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.MemFreeMB != b.MemFreeMB {
			return a.MemFreeMB > b.MemFreeMB
		}
		if a.CPUs != b.CPUs {
			return a.CPUs > b.CPUs
		}
		return a.ID < b.ID
	})

	var totalFree int64
	for _, n := range eligible {
		totalFree += n.MemFreeMB
	}
	needMB := int64(math.Ceil(modelSizeGB * 1024 * memOverheadFactor))
	if totalFree < needMB {
		return Plan{
			ModelSizeGB: modelSizeGB,
			Enough:      false,
			Reason:      fmt.Sprintf("need ~%dMB free, have %dMB", needMB, totalFree),
		}
	}

	frees := make([]int64, len(eligible))
	for i, n := range eligible {
		frees[i] = n.MemFreeMB
	}
	units := splitUnits(frees)

	eps := make([]string, 0, len(eligible))
	ts := make([]float64, 0, len(eligible))
	args := make([]string, 0, len(eligible)*2+2)
	for i, u := range units {
		if u == 0 {
			// 比例被压到 0 的节点不参与本次切分，避免"连上了却分不到层"。
			continue
		}
		ep := "tcp://" + eligible[i].Addr
		eps = append(eps, ep)
		ts = append(ts, float64(u)/float64(ratioUnits))
		args = append(args, "--rpc", ep)
	}
	args = append(args, "-ts", joinRatios(ts))

	return Plan{
		ModelSizeGB:  modelSizeGB,
		Enough:       true,
		RpcEndpoints: eps,
		Ts:           ts,
		CliArgs:      strings.Join(args, " "),
		Args:         args,
		Reason:       fmt.Sprintf("%d nodes, %dMB free, need ~%dMB", len(eps), totalFree, needMB),
	}
}

// splitUnits 把各节点权重换算成"百分之几"的整数配额，保证总和恰为 ratioUnits。
// 采用"保底 + 最大余额法"：先给每个节点 MinNodeRatio 的保底配额，剩余配额按
// 权重分配，不足一个单位的部分按小数部分从大到小补齐。这样既不会出现
// 归一化后击穿下限，也不会出现总数 0.99 的取整漂移。
func splitUnits(frees []int64) []int {
	n := len(frees)
	out := make([]int, n)
	if n == 0 {
		return out
	}

	var total int64
	for _, f := range frees {
		total += f
	}
	if total <= 0 {
		// 全部节点都报 0 空闲：均分，避免除零。
		base := ratioUnits / n
		for i := range out {
			out[i] = base
		}
		for i := 0; i < ratioUnits-base*n; i++ {
			out[i]++
		}
		return out
	}

	floor := 0
	if float64(n)*MinNodeRatio <= 1 {
		floor = int(math.Round(MinNodeRatio * ratioUnits))
	}
	remaining := ratioUnits - floor*n
	frac := make([]float64, n)
	sum := 0
	for i, f := range frees {
		exact := float64(floor) + float64(remaining)*float64(f)/float64(total)
		whole := math.Floor(exact)
		out[i] = int(whole)
		frac[i] = exact - whole
		sum += out[i]
	}
	// 最大余额法补齐 sum 到 ratioUnits；因为 total 权重分配后小数部分之和
	// 必然等于不足量，循环次数一定小于 n。
	for i := 0; i < ratioUnits-sum; i++ {
		best := -1
		for j := 0; j < n; j++ {
			if frac[j] < 0 {
				continue
			}
			if best < 0 || frac[j] > frac[best] {
				best = j
			}
		}
		if best < 0 {
			break
		}
		out[best]++
		frac[best] = -1
	}
	return out
}

// supportsCPU 判断节点是否具备 CPU 推理能力。未声明 capabilities 的节点视为
// 兼容（保持旧客户端可用），显式声明但不含 cpu 的节点被排除。
func supportsCPU(caps []string) bool {
	if len(caps) == 0 {
		return true
	}
	for _, c := range caps {
		if strings.EqualFold(strings.TrimSpace(c), "cpu") {
			return true
		}
	}
	return false
}

// joinRatios 把比例数组格式化为 llama.cpp 需要的逗号分隔两位小数。
func joinRatios(ts []float64) string {
	parts := make([]string, len(ts))
	for i, v := range ts {
		parts[i] = fmt.Sprintf("%.2f", v)
	}
	return strings.Join(parts, ",")
}
