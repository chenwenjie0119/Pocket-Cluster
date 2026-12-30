# Pocket-Cluster 架构设计

## 1. 总体架构

Pocket-Cluster 采用"控制面 / 数据面"分离的双平面架构：

- **控制面（Control Plane）**：Master（pocketd，Go 编写）通过 HTTP+JSON 管理节点注册、心跳、健康检查，并输出"推理会话推荐参数"（即应连接哪些 worker、按什么比例切分张量）。
- **数据面（Data Plane）**：llama.cpp 原生 RPC。客户端（llama-cli / llama-server）通过 `--rpc tcp://<host>:50052` 连接多个 `llama-rpc-server`，llama.cpp 内部完成张量（按层）切分与聚合。

为什么不自研通信协议？因为 llama.cpp 的 RPC 已经解决了最难的部分：跨设备张量并行、每层权重分发、激活值聚合、设备回退。自研 gRPC/ZeroMQ 只做控制面属于重复造轮子；控制面用 HTTP+JSON 是因为它跨语言、可 curl 调试、Go 标准库零依赖，内存占用最小。

## 2. 节点角色

| 角色 | 运行位置 | 进程 | 职责 |
|---|---|---|---|
| Master | Windows 原生（推荐）或 WSL2 容器 | pocketd (Go) | 节点注册表、心跳、健康检查、调度建议、内存红线监控 |
| Worker (Linux) | WSL2 内 Docker 容器 ×2 | llama-rpc-server | 提供 CPU 推理后端，监听 :50052 |
| Worker (Android) | MuMu 模拟器内（Termux 或原生进程） | llama-rpc-server | 同上，通过 adb forward 暴露 :50052 |
| 推理客户端 | Windows 原生 | llama-cli / llama-server | 按 Master 建议的 --rpc 参数发起推理 |

## 3. 通信协议

### 3.1 控制面（HTTP + JSON）

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | /api/v1/nodes/register | 节点注册：`{id, addr, arch, mem_total, mem_free, cpus, capabilities}`；同一 `id` 被不同来源 IP 改写 `addr` 时，非 token 模式需带 `"force": true`，否则返回 409 |
| POST | /api/v1/nodes/heartbeat | 节点心跳：`{id, mem_free}`。**请求里的 `status` 字段会被忽略**（心跳不能改节点状态），`mem_free` 为 0/负数时保留旧值；30 秒无心跳自动置为 `offline` |
| POST | /api/v1/nodes/fail | 标记节点失败：`{id, reason}` → 状态 `failed`，并排除出后续 `-ts` 计划；`failed` 不会被心跳自动复活 |
| POST | /api/v1/nodes/recover | 失败节点恢复：`{id}` → 回到 `online` |
| GET | /api/v1/nodes | 列出全部节点及其状态（TTL 过期节点按 `offline` 返回，不再出现"假在线"） |
| GET | /api/v1/health | 集群健康摘要（`ok` / `degraded`），唯一保持匿名可访问的接口，供探针使用；响应含 `host` 字段，即宿主机内存红线状态（见 3.1.1） |
| GET | /api/v1/host/state | 宿主机内存红线状态只读视图：`{available, stale, ttl_seconds, state:{level, throttled, pct, stopped, reason, reporter, updated_at, recovered_at}}` |
| POST | /api/v1/host/state/report | 看门狗上报宿主机状态：`{level, throttled, pct, stopped, reason, reporter, recovered_at}`；`level` 非法值按 `throttled` 推断，`pct` 夹紧到 0~100，`stopped` 去重并限 16 项 |
| POST | /api/v1/plan | 请求推理计划：`{model_size_gb}` → 返回推荐 `--rpc` 参数与切分比例；`model_size_gb` 必须是 `(0, 1024]` 内的有限数，否则 400 |
| GET | / | 节点 Dashboard（HTML） |

（历史上的 `GET /api/v1/plan/default` 从未实现，已从本文档删除，不要再依赖它。）

- **鉴权**：设置 `--api-token`（或环境变量 `POCKET_TOKEN`）后，除 `GET /api/v1/health` 外的所有控制面接口与 Dashboard 都要求 `X-Pocket-Token: <token>` 或 `?token=<token>`，缺失返回 401。
- **监听地址**：默认 `127.0.0.1:8080`（仅本机回环），跨机访问必须显式 `--listen 0.0.0.0:8080`。
- **状态机**：`online` ⇄ `offline`（TTL 过期）→ `failed`（人工/客户端标记）→ `recover` 回 `online`；心跳只刷新 `online` 节点的 `last_seen`。
- **持久化**：注册表快照写入 `--state-file`（默认落在系统用户配置目录），启动时加载，因此 Master 重启后集群可自愈；客户端收到 404 会自动重新注册。
- **方法约束**：写接口仅接受对应方法，其余方法返回 405 + `Allow` 头。

#### 3.1.1 宿主机内存状态（host state）

Master 只看得见节点，看不见宿主机内存；而内存红线的执行者是宿主机侧的看门狗（`scripts/monitor/memory_watchdog.ps1` / `.py`），它停的是 Docker 容器和 MuMu 里的 rpc-server 进程。容器一停，对应节点会因 TTL 过期变成 `offline`，从控制面看和"真故障"完全一样。为了区分，看门狗在每次降级 / 恢复动作后调用 `POST /api/v1/host/state/report` 上报：

| 字段 | 含义 |
|---|---|
| `level` | `normal` / `high` / `critical`，对应未超阈值 / 超过一级 / 超过二级 |
| `throttled` | 是否处于降级态（有 worker 被主动停掉、尚未恢复） |
| `pct` | 上报时的宿主机内存占用百分比 |
| `stopped` | 因红线被停掉、等待恢复的服务名（容器名或 `mumu`） |
| `reason` | 最近一次动作的原因（含阈值与实测值） |
| `recovered_at` | 最近一次"全部恢复完成"的时间；从未恢复过则为空 |
| `updated_at` | Master 收到上报的时间 |

- **新鲜度**：超过 `hostStateTTL`（180 秒）没有新上报就置 `stale=true`，永不永久卡在降级态；从未上报过时 `available=false` 且 `state` 为 `null`。
- **典型用法**：`nodes=0` 且 `host.state.throttled=true` → 主动降级，等内存回落；`nodes=0` 且 `host.stale=true` → 看门狗自己也可能挂了，去查 `%USERPROFILE%\.pocket-cluster\memory.log`。
- **幂等**：上报只是状态覆盖，不触发任何节点状态变更；节点恢复仍走 `POST /api/v1/nodes/recover`。

#### 3.1.2 注册字段 `cpus` / `capabilities`（保留并启用）

这两个字段**保留并继续参与调度**，不是历史遗留：

| 字段 | 类型 | 语义 |
|---|---|---|
| `cpus` | 数值，`>= 0` | 节点可用 CPU 核数。**不参与容量换算**，只在各节点空闲内存相同时作为 `-ts` 配额的打破平局依据（多者优先，再相同则按 `id` 升序兜底，保证计划稳定可复现） |
| `capabilities` | 字符串数组 | 节点能力标签，当前只识别 `"cpu"`。**缺省或空数组视为兼容**（老节点不填也能进计划）；一旦显式声明却不含 `"cpu"`，该节点会被排除出 `-ts` 计划（例如纯 GPU/专用设备） |

- 缺 `cpus` 时按 0 处理，不会报错；`cpus` 为负数会被注册校验拒绝（400）。
- 未来扩展（如 `gpu`、`android`）只需往数组追加标签，现有"未声明即兼容"的逻辑不受影响。

### 3.2 数据面（llama.cpp RPC，TCP）

- Worker 运行 `llama-rpc-server --host 0.0.0.0 --port 50052`。
- 客户端示例：
  ```bash
  llama-cli -m models/qwen2.5-1.5b-instruct-q4_k_m.gguf \
    --rpc tcp://127.0.0.1:50052 \    # worker-1 (docker 映射端口)
    --rpc tcp://127.0.0.1:50053 \    # worker-2 (docker 映射端口)
    --rpc tcp://127.0.0.1:50054      # worker-3 (MuMu, adb forward)
  ```
- 张量切分：llama.cpp 默认按张量轮流分配；可通过 `-ts` 指定各节点比例（如 `-ts 0.3,0.3,0.4`）。Master 的 /api/v1/plan 会根据各节点空闲内存自动生成 `-ts`，并且**保证各项之和精确等于 1.00**（以 0.01 为最小单位做保底 + 最大余额分配，不产生 0.33+0.33+0.33=0.99 这类被 llama.cpp 拒绝的比例）；节点数 ≤10 时每个节点至少保留 10% 配额，避免某节点被算成 0 后从计划里消失。
- 端口暴露范围：容器内 `llama-rpc-server` 监听 `0.0.0.0:50052`（容器内网），但 `docker/docker-compose.yml` 只把宿主端口映射到 `127.0.0.1`，所以 RPC 端口默认也不对局域网开放；跨机共享算力时才改成 `0.0.0.0:<port>:50052`。

## 4. 为什么"流水线/张量并行"而不是"数据并行"

- **数据并行**需要每节点一份完整模型副本，16GB 机器根本放不下几个节点；且单用户交互式推理没有高吞吐需求，数据并行收益低。
- **张量并行（按层切分）**：llama.cpp RPC 按层分发权重，每节点只需持有部分层，网络只传输激活值（每层输出），对带宽要求远低于权重全量传输。局域网 100Mbps 即可流畅跑 1.5B-3B 模型。
- **结论（MVP）**：张量并行 + Master 端做路由（把不同推理请求分发给不同的 rpc 组合）。带宽敏感时把切分比例调向"同机 worker"（Docker 两个容器走 WSL2 内部网络，几乎零延迟）。

## 5. 内存安全设计（三层限制）

1. **WSL2 层**：`wsl/.wslconfig` 设置 `memory=5GB`，从根源封死 WSL2 侧内存。
2. **容器层**：docker-compose 中每个 worker `mem_limit: 1536m` + `memswap_limit: 1536m`（禁止 swap 逃逸）。
3. **宿主机层**：`scripts/monitor/memory_watchdog.ps1` 实时监控，超过 88% 自动降级（先停 worker-2），超过 93% 强停 MuMu worker 并桌面通知。

## 6. 目录职责

```text
master/      控制面实现（Go）
docker/      worker/master 镜像与编排
wsl/         WSL2 内存配置
android/     Android worker 部署与保活
scripts/     宿主机运维（监控/启停/健康检查）
examples/    客户端调用示例
docs/        架构/指南/预算/排障
```
