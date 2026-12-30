# 故障转移与任务重试（Failover & Retry）

Master（pocketd）在调度层只依赖**在线节点**，任何节点离线（心跳超时或被主动标记失败）都会自动从推理计划中排除。本文档说明三层故障处理机制与客户端重试策略。

## 1. 心跳 TTL 自动剔除（被动发现）

- Worker 每 `HEARTBEAT_SEC`（默认 10 秒）上报一次心跳，Master 用 `LastSeen` 记录最近一次心跳时间。
- `registry.Online()` 只返回 `now - LastSeen < TTL`（Master 默认 `--node-ttl 30 秒`）的节点；超过 TTL 未心跳的节点自动从在线列表消失，调度器不会再把它写入 `--rpc` 参数。
- 节点只是被过滤，`registry.All()` 仍保留它；`All()` 会把 TTL 已过期的节点状态归一化成 `offline` 再返回，所以 Dashboard 显示的状态与调度器判断口径一致，不会再出现"心跳早断了但页面还是绿色在线"。
- 示例：一个 Worker 断网 40 秒，第 41 秒请求 `GET /api/v1/plan` 时该节点已不在 `rpc_endpoints` 中。

## 2. MarkFailed 主动标记（主动发现）

心跳超时依赖"节点彻底断联"才能被发现，若 RPC 端口可达但推理失败（连接被拒、张量传输中断、OOM），应由 **Master 侧**在检测到错误后主动调用：

```go
registry.MarkFailed(nodeID, "rpc connect timeout") // 节点立即 failed，并记录失败原因
registry.ClearFailed(nodeID)                        // 节点恢复后重新标记 online
```

- `MarkFailed(id, reason) bool`：节点不存在返回 `false`；存在则置 `Status="failed"`、写入 `FailedReason`、清零心跳时间，使 `Online()` 与调度器即刻剔除。
- `ClearFailed(id) bool`：节点不存在返回 `false`；存在则恢复 `Status="online"`、清空 `FailedReason`、重置心跳时间。
- **心跳不再复活失败节点**：`Heartbeat()` 遇到 `Status=="failed"` 的节点只刷新 `LastSeen`（用于存活判断与 Dashboard 时间显示），不改状态、不清 `FailedReason`。因此"标记失败后被持续心跳撤销"的老问题已修复——要恢复只能显式 `recover`（或重新 `register`）。
- 设计取舍：**被动 TTL + 主动 MarkFailed 双通道**。TTL 兜底断联场景，MarkFailed 覆盖"连接仍在但已不可用"场景。

## 2.1 进程崩溃后的自愈

- **Master 重启**：注册表快照持久化到 `--state-file`（默认在系统用户配置目录，可用空字符串关闭）。重启时加载快照：原 `failed` 节点仍是 `failed`，原 `online` 节点获得一个 TTL 的宽限期等待首次心跳；快照用临时文件 + 原子 rename 落盘，权限 0600。
- **Worker 客户端重启 / Master 数据丢失**：`examples/pocket_api.py` 的统一封装在收到 404 时会自动重新注册，`mock_worker.py` 因此在 Master 重启后自动归队，不需要人工干预。


## 3. 客户端重试策略

llama.cpp 客户端拿到 `BuildPlan` 的 `--rpc` 端点列表后开始张量切分推理，若中间某个 RPC 端点失败（连接拒绝/超时/中断），请按以下流程重试：

1. 捕获失败：记录失败节点地址（`tcp://host:port`）与错误原因。
2. 上报 Master：通过 `POST /api/v1/nodes/register` 携带该节点信息，或调用 Master 侧标记接口将节点置为失败（实现中对应 `registry.MarkFailed`）。
3. 重新请求计划：再次 `POST /api/v1/plan`，此时失败节点已被排除，返回的新 `rpc_endpoints` 只含健康节点。
4. 用新计划重试推理：llama.cpp 重新按新 `-ts` 切分；若失败节点此前已切走部分层，本次会在剩余节点间重新分配。
5. 幂等与退避：重试上限建议 3 次，间隔 1s / 2s / 4s 指数退避；全部失败后返回明确错误，由上层决定降级（如退回单机模式）。

## 4. 示例 curl 流程

假设集群：`worker-1`（127.0.0.1:50052）、`worker-2`（127.0.0.1:50053），Master 在 `127.0.0.1:8080`。

```bash
# 1) 查看当前计划（两个节点都在）
curl -s -X POST http://127.0.0.1:8080/api/v1/plan \
  -H 'Content-Type: application/json' -d '{"model_size_gb":1.5}'

# 2) 推理时 worker-2 的 RPC 连接失败，Master 将其标记为失败
curl -s -X POST http://127.0.0.1:8080/api/v1/nodes/fail \
  -H 'Content-Type: application/json' -d '{"id":"worker-2","reason":"rpc connect timeout"}'

# 3) 重新请求计划：rpc_endpoints 只剩 worker-1，ts=[1.00]
curl -s -X POST http://127.0.0.1:8080/api/v1/plan \
  -H 'Content-Type: application/json' -d '{"model_size_gb":1.5}'

# 4) worker-2 修复后恢复在线
curl -s -X POST http://127.0.0.1:8080/api/v1/nodes/recover \
  -H 'Content-Type: application/json' -d '{"id":"worker-2"}'
```

> 说明：`POST /api/v1/nodes/fail` 与 `POST /api/v1/nodes/recover` 已由 pocketd 原生暴露，分别对应 `registry.MarkFailed` 与 `registry.ClearFailed` 两条路由。**心跳无法把 `failed` 节点拉回在线池**，必须调用 `recover`（或重新 `register` 并带 `"force": true` 覆盖归属）。
>
> 若 Master 启动了鉴权（`--api-token` 或 `POCKET_TOKEN`），上述所有 curl 需加 `-H "X-Pocket-Token: $POCKET_TOKEN"`，否则返回 401；`GET /api/v1/health` 例外。

