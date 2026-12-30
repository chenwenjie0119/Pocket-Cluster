// Package config 解析 pocketd 的启动配置。
package config

import (
	"flag"
	"log"
	"os"
	"path/filepath"
)

// Config 是 pocketd 的启动配置，全部来自命令行 flag（token 也可用环境变量）。
type Config struct {
	Listen    string // HTTP 监听地址，默认仅本机回环
	NodeTTL   int    // 节点心跳过期秒数
	MaxMemPct int    // 宿主机内存红线百分比（供 health 接口返回参考）
	APIToken  string // 控制面共享 token，空表示不鉴权
	StateFile string // 注册表快照路径，空表示关闭持久化
}

// DefaultStateFile 返回默认注册表快照路径（用户配置目录下的 pocket-cluster/registry.json）。
func DefaultStateFile() string {
	base, err := os.UserConfigDir()
	if err != nil {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "pocket-cluster", "registry.json")
}

// Parse 解析命令行参数并返回配置。
// 非法数值会被纠正为安全默认值并打印告警：例如 --node-ttl 0 会让所有节点
// 永远离线，静默生效极难排查。
func Parse() Config {
	c := Config{}
	flag.StringVar(&c.Listen, "listen", "127.0.0.1:8080",
		"HTTP listen address (loopback only by default; use 0.0.0.0:8080 to expose on LAN)")
	flag.IntVar(&c.NodeTTL, "node-ttl", 30, "node heartbeat TTL in seconds")
	flag.IntVar(&c.MaxMemPct, "max-mem-pct", 90, "host memory red line percent")
	flag.StringVar(&c.APIToken, "api-token", "",
		"shared token required on write endpoints (empty = no auth; env POCKET_TOKEN also accepted)")
	flag.StringVar(&c.StateFile, "state-file", DefaultStateFile(),
		"registry snapshot path (empty = disable persistence)")
	flag.Parse()

	if c.APIToken == "" {
		c.APIToken = os.Getenv("POCKET_TOKEN")
	}
	if c.NodeTTL <= 0 {
		log.Printf("warn: invalid --node-ttl=%d, fallback to 30s", c.NodeTTL)
		c.NodeTTL = 30
	}
	if c.MaxMemPct <= 0 || c.MaxMemPct > 100 {
		log.Printf("warn: invalid --max-mem-pct=%d, fallback to 90", c.MaxMemPct)
		c.MaxMemPct = 90
	}
	if c.Listen == "" {
		log.Printf("warn: empty --listen, fallback to 127.0.0.1:8080")
		c.Listen = "127.0.0.1:8080"
	}
	return c
}
