// Package hoststate 保存宿主机内存红线状态（由看门狗脚本上报），
// 供 /api/v1/health 与 /api/v1/host/state 对外暴露。
//
// 为什么要单独一个包：内存红线的执行者是宿主机侧的 watchdog（Python / PowerShell），
// Master 自己只"看见"节点，看不见宿主机内存。watchdog 把降级/恢复状态上报给 Master，
// 才能让 Dashboard、health 探针和运维脚本用同一个源判断"当前是否处于降级态"。
package hoststate

import (
	"strings"
	"sync"
	"time"
)

// 内存红线档位。
const (
	// LevelNormal 表示未超过任何阈值（含已恢复）。
	LevelNormal = "normal"
	// LevelHigh 表示超过一级阈值，已停掉部分 worker。
	LevelHigh = "high"
	// LevelCritical 表示超过二级阈值，已停掉全部 worker。
	LevelCritical = "critical"
)

// maxStoppedItems 限制上报里"被暂停服务"的数量，避免超长列表污染响应。
const maxStoppedItems = 16

// maxFieldLen 限制自由文本长度，防止上报方写入异常大的字符串。
const maxFieldLen = 200

// State 是宿主机侧的一次上报快照。
type State struct {
	Level     string    `json:"level"`              // normal / high / critical
	Throttled bool      `json:"throttled"`          // 是否处于降级态（有服务被停）
	Pct       float64   `json:"pct"`                // 上报时的宿主机内存占用百分比
	Stopped   []string  `json:"stopped,omitempty"`  // 因红线被暂停、待恢复的服务名
	Reason    string    `json:"reason,omitempty"`   // 最近一次动作的原因
	Reporter  string    `json:"reporter,omitempty"` // 上报者标识（如 python-watchdog）
	UpdatedAt time.Time `json:"updated_at"`         // Master 收到上报的时间
	// RecoveredAt 是最近一次"全部恢复完成"的时间；从未恢复过时为 null
	// （用指针，避免零值时间被序列化成 0001-01-01T00:00:00Z）。
	RecoveredAt *time.Time `json:"recovered_at,omitempty"`
}

// View 是对外输出的状态：新鲜度 + 最近一次上报快照。
type View struct {
	// Available 表示是否有过上报且未过期；false 时 State 为 null。
	Available bool `json:"available"`
	// Stale 表示最后上报已超过 TTL（watchdog 可能已退出）。
	Stale bool `json:"stale"`
	// TTLSeconds 是判定过期的时间窗，便于调用方解释 Stale。
	TTLSeconds int `json:"ttl_seconds"`
	// State 是最近一次上报的快照；从未上报时为 null。
	State *State `json:"state,omitempty"`
}

// Tracker 是线程安全的宿主机状态记录器。
type Tracker struct {
	mu   sync.RWMutex
	st   State
	seen bool
	ttl  time.Duration
}

// New 创建记录器。ttl 为上报过期时间：超过该时间未上报则视为未知。
func New(ttl time.Duration) *Tracker {
	if ttl <= 0 {
		ttl = 3 * time.Minute
	}
	return &Tracker{ttl: ttl}
}

// Update 记录一次上报，返回归一化后的状态。
// 空 level 会按 throttled 推断，pct 会被夹紧到 0..100，超长/重复/超量的 stopped 会被裁剪。
func (t *Tracker) Update(s State) State {
	s.Level = normalizeLevel(s.Level, s.Throttled)
	if s.Pct < 0 {
		s.Pct = 0
	}
	if s.Pct > 100 {
		s.Pct = 100
	}
	s.Stopped = sanitizeList(s.Stopped)
	s.Reason = truncate(strings.TrimSpace(s.Reason), maxFieldLen)
	s.Reporter = truncate(strings.TrimSpace(s.Reporter), 64)
	s.UpdatedAt = time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()
	t.st = s
	t.seen = true
	return copyState(s)
}

// View 返回当前状态与新鲜度。从未上报时 Available=false 且 State 为 nil。
func (t *Tracker) View() View {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v := View{
		Available:  t.seen,
		TTLSeconds: int(t.ttl / time.Second),
	}
	if !t.seen {
		return v
	}
	snapshot := copyState(t.st)
	v.State = &snapshot
	v.Stale = time.Since(t.st.UpdatedAt) > t.ttl
	return v
}

// normalizeLevel 把上报的 level 收敛到三个合法值。
func normalizeLevel(level string, throttled bool) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case LevelNormal:
		return LevelNormal
	case LevelHigh:
		return LevelHigh
	case LevelCritical:
		return LevelCritical
	case "":
		if throttled {
			return LevelHigh
		}
		return LevelNormal
	default:
		if throttled {
			return LevelHigh
		}
		return LevelNormal
	}
}

// sanitizeList 去空白、去重、限量，保持上报顺序。
func sanitizeList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		name := truncate(strings.TrimSpace(raw), 64)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
		if len(out) >= maxStoppedItems {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// truncate 按 rune 截断，避免把多字节字符切坏。
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// copyState 深拷贝切片与时间指针，避免调用方修改内部状态。
func copyState(s State) State {
	if s.Stopped != nil {
		s.Stopped = append([]string(nil), s.Stopped...)
	}
	if s.RecoveredAt != nil {
		t := *s.RecoveredAt
		s.RecoveredAt = &t
	}
	return s
}
