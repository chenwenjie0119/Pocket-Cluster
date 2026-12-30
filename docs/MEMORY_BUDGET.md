# 内存预算（16GB 宿主机 · 红线 90%）

## 硬性指标

- 物理内存：16GB（实际可用约 15.9GB）
- 红线：90% ≈ **14.4GB**（超过即可能卡死）
- 推荐目标：**13.5GB（86%）**，留 1GB 安全余量

## 预算表

| 组件 | 预算上限 | 说明 |
|---|---|---|
| Windows 基线（系统/桌面/驱动/输入法） | 4.0 GB | 不可压缩；启动集群前建议关闭浏览器多标签 |
| WSL2 总额（.wslconfig memory=5GB） | 5.0 GB | 双保险：配额 + 容器 mem_limit |
| └ Docker daemon | 0.4 GB | 由 WSL2 配额覆盖 |
| └ worker-1 (mem_limit 1536m) | 1.5 GB | 模型层权重 + KV cache |
| └ worker-2 (mem_limit 1536m) | 1.5 GB | 同上 |
| └ master 容器（可选） | 0.3 GB | 推荐改为 Windows 原生，更省 |
| MuMu 模拟器 | 2.0 GB | 设置 RAM=2048MB |
| └ Android 系统 + rpc-server | ~1.2 GB | MuMu 进程整体 |
| 监控 + 杂项 | 0.5 GB | watchdog / health_check / curl |
| **合计** | **13.5 GB（86%）** | 低于红线 4 个百分点 |

## 三层限制落地

| 层 | 手段 | 位置 |
|---|---|---|
| WSL2 | memory=5GB | wsl/.wslconfig |
| 容器 | mem_limit=1536m + memswap_limit=1536m | docker/docker-compose.yml |
| 宿主机 | 88%/93% 自动降级 + 85% 自动恢复 | scripts/monitor/memory_watchdog.ps1（.py 同逻辑） |

## 自动降级与自动恢复策略（watchdog 实现）

| 内存占用 | 动作 |
|---|---|
| >= 88%（连续 2 次采样确认） | 记录日志 + 桌面通知；`docker stop pocket-worker-2`；若 >= 91% 再停 MuMu worker |
| >= 93%（连续 2 次采样确认） | 强降级：停 MuMu worker + `docker stop` worker-2、worker-1 + 通知 |
| 85% ~ 88%（死区） | **不动作**：既不降级也不恢复，两边计数器清零，必须真正跨过边界才继续累计 |
| <= 85%（连续 2 次采样确认） | **自动恢复**：逆序 `docker start` 启回被停的 worker，重新拉起 MuMu 内的 rpc-server；全部成功才退出降级态 |

> 降级顺序设计：先停"可快速重启"的 Docker worker-2（恢复成本最低），最后才动 MuMu（启动慢）。恢复按相反顺序进行，先启回最后被停的。

### 防抖（避免阈值附近反复启停）

| 机制 | 默认值 | 作用 |
|---|---|---|
| 连续采样确认（confirm） | 2 次 | 单次瞬时抖动不触发动作 |
| 死区（85%~88%） | 3 个百分点 | 区间内抖动直接清零计数器，必须真正跨边界连续确认 |
| 动作冷却（action cooldown） | 30 秒 | 任意降级 / 恢复动作之间的最小间隔 |
| 恢复冷却（recover cooldown） | 120 秒 | 两次恢复动作之间的最小间隔，防止"降级→刚回落→立刻恢复→又超阈值"震荡 |
| 幂等 | — | 已在停机列表里的服务不会被重复停 / 重复启；恢复失败的服务保留在待恢复列表，下轮重试 |

### 阈值与冷却可配置

PowerShell 版（参数）：

```powershell
powershell -ExecutionPolicy Bypass -File scripts\monitor\memory_watchdog.ps1 `
  -HighPct 88 -CriticalPct 93 -RecoverPct 85 `
  -ConfirmSamples 2 -ActionCooldownSec 30 -RecoverCooldownSec 120 `
  -MasterUrl http://127.0.0.1:8080
```

Python 版（环境变量）：

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `POCKET_WATCHDOG_HIGH` | 88 | 一级阈值（%） |
| `POCKET_WATCHDOG_CRITICAL` | 93 | 二级阈值（%） |
| `POCKET_WATCHDOG_RECOVER` | 85 | 自动恢复阈值（%），需低于一级阈值 |
| `POCKET_WATCHDOG_CONFIRM` | 2 | 触发动作需要的连续采样次数 |
| `POCKET_WATCHDOG_ACTION_COOLDOWN` | 30 | 动作最小间隔（秒） |
| `POCKET_WATCHDOG_RECOVER_COOLDOWN` | 120 | 恢复动作最小间隔（秒） |
| `POCKET_MASTER_URL` | `http://127.0.0.1:8080` | Master 控制面地址（上报状态用） |
| `POCKET_TOKEN` / `POCKET_MASTER_TOKEN` | 空 | 控制面 token；设了 token 就必须配，否则上报被 401 |

### 状态可见性

- **状态文件**：`%USERPROFILE%\.pocket-cluster\watchdog-state.json`，记录 `level / throttled / stopped / reason / recovered_at / thresholds`。看门狗重启后会读回该文件，因此"哪些服务是我停的"不会丢——否则重启后就再也不会自动恢复。
- **接口可见**：看门狗在每次降级 / 恢复后 `POST /api/v1/host/state/report` 上报，Master 侧：

```bash
curl -s http://127.0.0.1:8080/api/v1/health          # 含 host 字段（免鉴权，探针可用）
curl -s -H "X-Pocket-Token: <token>" http://127.0.0.1:8080/api/v1/host/state
```

返回 `{"available":true,"stale":false,"ttl_seconds":180,"state":{"level":"normal","throttled":false,"pct":72,"recovered_at":"..."}}`。

- `nodes=0` + `throttled=true` → 主动降级，等内存回落；
- `stale=true`（180 秒无上报）→ 看门狗自己可能已退出，查 `memory.log`。

> 看门狗两处健壮性修复（已生效）：外部命令统一 `CMD_TIMEOUT`（Python 20 秒 / PowerShell 检查 `$LASTEXITCODE`），`docker stop` / `adb` 卡住不再让采样循环永久阻塞；PowerShell 版桌面通知改为后台作业 + 5 分钟冷却，不再因 MessageBox 模态窗口堵住监控循环。日志超过 5MB 自动轮转。

### 手动兜底（自动恢复不生效时）

```powershell
# 1) 先确认看门狗认定的待恢复服务
Get-Content "$env:USERPROFILE\.pocket-cluster\watchdog-state.json"

# 2) 手动启回（也可以用 scripts/demo/start_cluster.ps1 重建）
docker start pocket-worker-2
adb shell 'B=/data/local/tmp/ggml-rpc-server; [ -f $B ] || B=/data/local/tmp/llama-rpc-server; nohup $B --host 0.0.0.0 --port 50052 >/dev/null 2>&1 &'

# 3) 若该节点曾被标记 failed，还要清失败标记
curl -X POST http://127.0.0.1:8080/api/v1/nodes/recover -H "X-Pocket-Token: <token>" -d '{"id":"android-1"}'
```


## 如何验证

```powershell
# Windows 总内存
Get-CimInstance Win32_OperatingSystem | Select TotalVisibleMemorySize, FreePhysicalMemory
# WSL2 内存
wsl.exe -- sh -c "free -m"
# Docker 容器内存
docker stats --no-stream
# MuMu 进程内存
Get-Process | Where-Object {$_.ProcessName -match 'MuMu|Nemu'} | Measure-Object WorkingSet64 -Sum
```
