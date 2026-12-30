# 排障指南

## WSL2 / Docker

| 症状 | 原因 | 解决 |
|---|---|---|
| wsl 内存配置不生效 | 未重启 WSL | `wsl --shutdown` 后重新打开 |
| docker stats 显示内存超 1536m | swap 逃逸 | 检查 compose 是否写了 memswap_limit |
| 容器间 ping 不通 | 网络驱动问题 | 确认 compose 里同一个 bridge 网络 |
| Docker Desktop 占用过高 | WSL2 后端吃配置 | 检查 .wslconfig；确认 Settings 里未开"资源占用大"选项 |

## MuMu / Android

| 症状 | 原因 | 解决 |
|---|---|---|
| adb forward 后 curl 不通 | 模拟器内进程没起来 | `adb shell pidof llama-rpc-server`；无则手动拉起 |
| 进程反复被杀 | 系统后台限制 | 执行 android/keepalive 的 adb 豁免命令；MuMu 设置关闭后台清理 |
| MuMu 内存暴涨 | 模拟器分配过大 | 设置里降到 2048MB，分辨率降到 720p |
| `adb shell input` 无响应 | MuMu input 通道不稳定 | 改用 sendevent 或手动点击（已知坑） |
| vmindex 对不上 | MuMu 多开索引是枚举序号 | 用 `mumu-cli info --vmindex all` 核对 adb 端口对应 index 再操作 |

## 推理 / llama.cpp

| 症状 | 原因 | 解决 |
|---|---|---|
| --rpc 连不上 | 端口/防火墙 | Windows 放行 TCP 50052-50054；容器确认 EXPOSE |
| 推理极慢 | MuMu NAT 转发瓶颈 | 把 MuMu 的 -ts 比例调低（如 0.1~0.2）或只跑 Docker 双 worker |
| OOM | 模型超预算 | 换更小量化（Q4→Q3/IQ4）；降低 n_ctx；检查 mem_free 后重新 plan |
| -ts 比例失效 | 语法错误或总和不为 1 | 用 `-ts 0.4,0.4,0.2` 逗号分隔；Master 生成的 `-ts` 现在保证精确等于 1.00（0.01 为单位最大余额分配），若手写请自己核对求和 |
| 某节点在计划里消失 | 该节点空闲内存为 0/负数、或 `capabilities` 里没写 `cpu`、或是 `failed` 状态 | 查 `GET /api/v1/nodes` 的 `status`/`mem_free`；必要时 `recover` |
| 张量切分日志看不到 | 版本过旧 | 升级 llama.cpp（需 >= 2024 年 RPC 支持版本） |

## 控制面 / 接口

| 症状 | 原因 | 解决 |
|---|---|---|
| 所有写接口返回 401 | Master 启用了鉴权 | 请求加 `-H "X-Pocket-Token: <token>"`（或 `?token=<token>`），token 来自 `--api-token` / `POCKET_TOKEN` |
| 启动日志提示安全告警 | 未设 token 或监听 `0.0.0.0` | 本机使用保持默认 `127.0.0.1:8080`；确需跨机再设 `--api-token` |
| 从另一台机器访问 Dashboard 失败 | 默认只绑回环 | Master 用 `--listen 0.0.0.0:8080` 启动，并在防火墙限制来源 |
| 注册返回 409 | 同一 id 被其他来源 IP 占用 | 确认 id 唯一；确需接管时注册体带 `"force": true` |
| Master 重启后节点消失 | 旧版本无持久化 | 现在注册表会写入 `--state-file`；客户端收到 404 会自动重注册，重启后约 10~30 秒自动归队 |
| 接口返回 405 | 方法用错 | 按 `Allow` 响应头改正方法（写接口不接受 GET） |

## PowerShell 脚本

| 症状 | 原因 | 解决 |
|---|---|---|
| 脚本中文全是乱码、或 `Parser` 报奇怪的语法错误 | Windows PowerShell 5.1 按 ANSI 解析无 BOM 的 UTF-8 文件 | 用 `pwsh` 7 运行，或把脚本另存为"UTF-8 带 BOM"；本项目全部 6 个 `.ps1`（含 `android\setup_mumu.ps1`、`scripts\setup\setup_wsl.ps1`）均已统一为 UTF-8 BOM |
| `wsl -e aws` 之类命令报错、内存读不到 | 旧脚本用 `awk '{print $3}'` 经 PowerShell 转义后丢 `$3` | 已改为 `wsl.exe -e free -m` 后在 PowerShell 内解析，不再依赖 awk |

## 内存红线相关

| 症状 | 原因 | 解决 |
|---|---|---|
| watchdog 没有生效 | 未以管理员运行 / 计划任务未配 | 右键管理员运行；或注册计划任务开机自启 |
| 90% 时仍卡死 | 基线内存已高 | 启动集群前关闭 Chrome/Edge 多标签、更新服务 |
| 内存已回落到 85% 以下但 worker 没自动启回 | ① 触发防抖未满足：需连续 `ConfirmSamples`（默认 2）次采样都在 85% 以下；② 恢复冷却未到：距上次动作需 ≥ `ActionCooldownSec`（默认 30s），距上次恢复需 ≥ `RecoverCooldownSec`（默认 120s）；③ 该 worker 不是被看门狗停的（看门狗只恢复自己停的服务，记录在 `%USERPROFILE%\.pocket-cluster\watchdog-state.json` 的 `stopped`） | 看 `memory.log` 里是否有"恢复"行；确认 `watchdog-state.json` 的 `stopped` 非空；必要时按 docs/MEMORY_BUDGET.md 的手动恢复命令启动 |
| 内存 85%~88% 之间反复启停 | 旧版本只有单阈值 | 现版本 85%~88% 为死区（不降级也不恢复），且动作带冷却；若仍抖动，把 `RecoverPct` 再调低 2~3 个百分点 |
| health 里 `host.available=false` | 看门狗从未上报（未启动，或 `POCKET_MASTER_URL` 指向错误） | 看门狗启动后会立即上报一次；确认 Master 地址可达，并用 `GET /api/v1/host/state` 复核 |
| health 里 `host.stale=true` | 超过 180 秒无上报 | 看门狗已退出或卡死，检查 `memory.log`；重启看门狗后状态自动刷新 |
