#!/usr/bin/env python3
"""Pocket-Cluster 宿主机内存监控与自动降级 / 自动恢复（Python 版，逻辑同 memory_watchdog.ps1）

依赖: psutil (pip install psutil)

设计要点（看门狗是三层内存防线的最后一层，它自己不能先倒下）：
- 所有外部命令都带 timeout：docker 卡死时不能把监控主循环永久阻塞；
- 单个进程采样失败（psutil.AccessDenied）不会终止看门狗；
- 日志超过阈值自动轮转，避免 7×24 运行撑满磁盘；
- 降级与恢复都做"连续采样确认 + 动作冷却"双重防抖，避免在阈值附近反复启停。

降级 / 恢复的滞回设计（为什么不是单阈值）：
    超过 HIGH(88%) 连续 CONFIRM 次  -> 降级（停 worker）
    回落到 RECOVER(85%) 以下连续 CONFIRM 次 -> 恢复（启 worker）
    85%~88% 之间是死区（dead band），两边的计数器都会清零，
    所以内存在这个区间抖动不会触发任何动作，必须真正跨过边界才算数；
    另外两次动作之间强制间隔 ACTION_COOLDOWN 秒，恢复动作之间还要求 RECOVER_COOLDOWN 秒，
    防止"降级->刚好回落->立刻恢复->又超阈值"的震荡。

环境变量:
    POCKET_WATCHDOG_INTERVAL          采样间隔秒（默认 5）
    POCKET_WATCHDOG_HIGH              一级阈值百分比（默认 88）
    POCKET_WATCHDOG_CRITICAL          二级阈值百分比（默认 93）
    POCKET_WATCHDOG_RECOVER           自动恢复阈值百分比（默认 85，需低于 HIGH）
    POCKET_WATCHDOG_RECOVER_COOLDOWN  两次恢复动作之间的最小间隔秒（默认 120）
    POCKET_WATCHDOG_ACTION_COOLDOWN   任意降级/恢复动作之间的最小间隔秒（默认 30）
    POCKET_WATCHDOG_CONFIRM           触发动作需要连续命中的采样次数（默认 2）
    POCKET_MASTER_URL                 Master 控制面地址（默认 http://127.0.0.1:8080）
    POCKET_TOKEN / POCKET_MASTER_TOKEN  控制面 token（未配置则不带鉴权头）
"""
import json
import os
import subprocess
import time
import urllib.error
import urllib.request
from datetime import datetime

try:
    import psutil
except ImportError:
    raise SystemExit("缺少 psutil，请先 pip install psutil")

LOG_DIR = os.path.join(os.path.expanduser("~"), ".pocket-cluster")
LOG_FILE = os.path.join(LOG_DIR, "memory.log")
STATE_FILE = os.path.join(LOG_DIR, "watchdog-state.json")
LOG_MAX_BYTES = 5 * 1024 * 1024

INTERVAL = int(os.environ.get("POCKET_WATCHDOG_INTERVAL", "5"))
HIGH_PCT = float(os.environ.get("POCKET_WATCHDOG_HIGH", "88"))
CRITICAL_PCT = float(os.environ.get("POCKET_WATCHDOG_CRITICAL", "93"))
RECOVER_PCT = float(os.environ.get("POCKET_WATCHDOG_RECOVER", "85"))
RECOVER_COOLDOWN = int(os.environ.get("POCKET_WATCHDOG_RECOVER_COOLDOWN", "120"))
ACTION_COOLDOWN = int(os.environ.get("POCKET_WATCHDOG_ACTION_COOLDOWN", "30"))
CONFIRM_SAMPLES = max(1, int(os.environ.get("POCKET_WATCHDOG_CONFIRM", "2")))

MASTER_URL = os.environ.get("POCKET_MASTER_URL", "http://127.0.0.1:8080").rstrip("/")
MASTER_TOKEN = (os.environ.get("POCKET_TOKEN")
                or os.environ.get("POCKET_MASTER_TOKEN")
                or "").strip()

CMD_TIMEOUT = 20  # docker stop / wsl 调用的硬超时（秒）

WORKER1 = "pocket-worker-1"
WORKER2 = "pocket-worker-2"
MUMU = "mumu"  # 伪服务名：代表 MuMu 里的 ggml-rpc-server，恢复时重新拉起

# 运行时状态。stopped 里记录"因红线被本脚本停掉、等内存回落要恢复"的服务，
# 顺序即停机顺序；恢复时逆序启动，先把最后停的启回来。
STATE = {
    "level": "normal",
    "throttled": False,
    "stopped": [],
    "reason": "",
    "last_action": 0.0,   # 最近一次降级动作的时间戳
    "last_recover": 0.0,  # 最近一次恢复动作的时间戳
    "recovered_at": None,  # 最近一次"全部恢复完成"的时间戳
}

# 连续采样计数器（防抖用）
_hits = {"high": 0, "low": 0}


def rotate_log():
    try:
        if os.path.getsize(LOG_FILE) > LOG_MAX_BYTES:
            os.replace(LOG_FILE, LOG_FILE + ".1")
    except OSError:
        pass


def log(msg):
    line = f"[{datetime.now():%Y-%m-%d %H:%M:%S}] {msg}"
    try:
        os.makedirs(LOG_DIR, exist_ok=True)
        rotate_log()
        with open(LOG_FILE, "a", encoding="utf-8") as f:
            f.write(line + "\n")
    except OSError as e:
        print(f"[warn] 写日志失败: {e}", flush=True)
    print(line, flush=True)


def run(cmd, timeout=CMD_TIMEOUT):
    """执行外部命令。永不抛异常，返回 (ok, stdout 或错误描述)。"""
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        return False, f"timeout after {timeout}s"
    except OSError as e:
        return False, str(e)
    if r.returncode != 0:
        detail = (r.stderr or r.stdout or f"exit {r.returncode}").strip()
        return False, detail[:200]
    return True, r.stdout


def mem_pct():
    vm = psutil.virtual_memory()
    return round(vm.percent, 1), round(vm.available / 1024 ** 3, 2)


def wsl_mem_mb():
    ok, out = run(["wsl.exe", "-e", "free", "-m"], timeout=8)
    if not ok:
        return -1
    for line in out.splitlines():
        if line.strip().startswith("Mem:"):
            parts = line.split()
            if len(parts) >= 3 and parts[2].isdigit():
                return int(parts[2])
    return -1


def docker_stats():
    ok, out = run(["docker", "stats", "--no-stream", "--format",
                   "{{.Name}} {{.MemUsage}}"], timeout=20)
    if not ok:
        return []
    return [line for line in out.splitlines() if line.strip()]


def mumu_mb():
    total = 0
    for p in psutil.process_iter(["name"]):
        try:
            name = (p.info.get("name") or "").lower()
            if "mumu" in name or "nemu" in name:
                total += p.memory_info().rss
        except (psutil.NoSuchProcess, psutil.AccessDenied, psutil.ZombieProcess):
            # 受保护进程取不到内存属于正常情况，不能因此中断看门狗。
            continue
    return round(total / 1024 ** 2)


def save_state():
    """把降级/恢复状态落盘，看门狗重启后仍知道"哪些服务是我停的"。"""
    try:
        os.makedirs(LOG_DIR, exist_ok=True)
        payload = dict(STATE)
        payload["updated_at"] = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
        payload["thresholds"] = {
            "high_pct": HIGH_PCT,
            "critical_pct": CRITICAL_PCT,
            "recover_pct": RECOVER_PCT,
            "recover_cooldown_sec": RECOVER_COOLDOWN,
            "action_cooldown_sec": ACTION_COOLDOWN,
            "confirm_samples": CONFIRM_SAMPLES,
        }
        with open(STATE_FILE, "w", encoding="utf-8") as f:
            json.dump(payload, f, ensure_ascii=False, indent=2)
    except OSError as e:
        log(f"[warn] 写状态文件失败: {e}")


def load_state():
    """恢复上次运行状态。文件损坏时按"未降级"处理，不阻塞启动。"""
    try:
        with open(STATE_FILE, "r", encoding="utf-8") as f:
            data = json.load(f)
    except (OSError, ValueError):
        return
    stopped = data.get("stopped")
    if isinstance(stopped, list):
        STATE["stopped"] = [str(x) for x in stopped if str(x).strip()]
    STATE["throttled"] = bool(data.get("throttled")) or bool(STATE["stopped"])
    STATE["level"] = str(data.get("level") or ("high" if STATE["throttled"] else "normal"))
    if STATE["throttled"] and not STATE["stopped"]:
        # 有降级标记却没有待恢复项：视为上一次已恢复完成，纠正状态。
        STATE["throttled"] = False
        STATE["level"] = "normal"
    if STATE["stopped"]:
        log(f"从 {STATE_FILE} 恢复状态：待恢复服务 {STATE['stopped']}")


def report_state(pct=None):
    """把状态上报给 Master，让 /api/v1/health 与 /api/v1/host/state 可见。

    这是尽力而为：Master 没起或网络不通只写一条 warn，绝不影响看门狗自身。
    所以这里直接用 urllib，而不复用 examples/pocket_api.py（运维脚本要能独立部署）。
    """
    body = {
        "level": STATE["level"],
        "throttled": STATE["throttled"],
        "pct": float(pct) if pct is not None else 0.0,
        "stopped": list(STATE["stopped"]),
        "reason": STATE["reason"] or "",
        "reporter": "python-watchdog",
    }
    if STATE["recovered_at"]:
        body["recovered_at"] = STATE["recovered_at"]
    data = json.dumps(body).encode("utf-8")
    req = urllib.request.Request(
        MASTER_URL + "/api/v1/host/state/report",
        data=data,
        method="POST",
        headers={"Content-Type": "application/json"},
    )
    if MASTER_TOKEN:
        # 控制面鉴权头是 X-Pocket-Token（见 master/cmd/pocketd/main.go withAuth），
        # 不是 Authorization: Bearer，写错会被 401 拦掉。
        req.add_header("X-Pocket-Token", MASTER_TOKEN)
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            resp.read()
        return True
    except (urllib.error.URLError, ValueError, OSError) as e:
        log(f"[warn] 上报 Master 失败（忽略）: {e}")
        return False


def stop_service(item):
    """停掉一个服务。返回是否本次真的执行了动作（已停过则跳过）。"""
    if item in STATE["stopped"]:
        return False
    if item == MUMU:
        log("降级: 停止 MuMu Android worker")
        ok, out = run(["adb", "shell", "pkill -f rpc-server"], timeout=15)
        if not ok:
            log(f"降级失败: adb pkill -> {out}")
            return False
    else:
        log(f"降级: 停止容器 {item}")
        ok, out = run(["docker", "stop", item], timeout=CMD_TIMEOUT)
        if not ok:
            log(f"降级失败: docker stop {item} -> {out}")
            return False
    STATE["stopped"].append(item)
    return True


def start_service(item):
    """恢复一个服务。成功才把它从待恢复列表里移除，失败保留以便下轮重试。"""
    if item == MUMU:
        log("恢复: 重新拉起 MuMu Android worker")
        # 先找 ggml-rpc-server（新版二进制名），不存在则回退 llama-rpc-server，
        # 这样不依赖用户安装的是哪个版本的 rpc server。
        cmd = (
            "B=/data/local/tmp/ggml-rpc-server; "
            "[ -f $B ] || B=/data/local/tmp/llama-rpc-server; "
            "[ -f $B ] || { echo 'rpc server binary not found'; exit 3; }; "
            "nohup $B --host 0.0.0.0 --port 50052 >/dev/null 2>&1 &"
        )
        ok, out = run(["adb", "shell", cmd], timeout=15)
        if not ok:
            log(f"恢复失败: adb 拉起 rpc-server -> {out}")
            return False
    else:
        log(f"恢复: 启动容器 {item}")
        ok, out = run(["docker", "start", item], timeout=CMD_TIMEOUT)
        if not ok:
            log(f"恢复失败: docker start {item} -> {out}")
            return False
    return True


def degrade(pct):
    """按阈值执行降级，返回是否做了动作。"""
    acted = False
    if pct >= CRITICAL_PCT:
        log(f"!!! 超过 {CRITICAL_PCT}% 临界线，强降级")
        STATE["level"] = "critical"
        STATE["reason"] = f"内存 {pct}% >= 临界阈值 {CRITICAL_PCT}%"
        for item in (MUMU, WORKER2, WORKER1):
            acted = stop_service(item) or acted
    else:
        log(f"!! 超过 {HIGH_PCT}%，先停 worker-2")
        STATE["level"] = "high"
        STATE["reason"] = f"内存 {pct}% >= 一级阈值 {HIGH_PCT}%"
        acted = stop_service(WORKER2) or acted
        if pct >= HIGH_PCT + 3:
            acted = stop_service(MUMU) or acted
    if acted:
        STATE["throttled"] = True
        STATE["last_action"] = time.time()
        STATE["recovered_at"] = None
        save_state()
    return acted


def recover(pct):
    """内存回落时恢复此前被停的服务（逆序启动），返回是否全部恢复完成。"""
    log(f"内存回落到 {pct}% <= {RECOVER_PCT}%，开始恢复被停服务: {STATE['stopped']}")
    remaining = []
    for item in reversed(STATE["stopped"]):
        if not start_service(item):
            remaining.append(item)
    # remaining 保持原停机顺序，便于下次重试
    STATE["stopped"] = list(reversed(remaining)) if remaining else []
    if remaining:
        STATE["reason"] = f"内存 {pct}% 已回落，但 {remaining} 恢复失败，下轮重试"
        log(f"恢复未完成，仍需重试: {remaining}")
    else:
        STATE["throttled"] = False
        STATE["level"] = "normal"
        STATE["reason"] = f"内存回落到 {pct}% (<= {RECOVER_PCT}%)，已恢复全部服务"
        STATE["recovered_at"] = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
        log(f"恢复完成：全部服务已可用 ({pct}%)")
    STATE["last_recover"] = time.time()
    STATE["last_action"] = time.time()
    save_state()
    return not remaining


def tick(pct):
    """一次内存决策：滞回死区 + 连续确认 + 动作冷却，三重防抖。"""
    now = time.time()

    if pct >= HIGH_PCT:
        _hits["high"] += 1
        _hits["low"] = 0
    elif pct <= RECOVER_PCT:
        _hits["low"] += 1
        _hits["high"] = 0
    else:
        # 死区：两边计数器清零，必须真正跨过边界才累计
        _hits["high"] = 0
        _hits["low"] = 0

    if pct >= HIGH_PCT and _hits["high"] >= CONFIRM_SAMPLES:
        if now - STATE["last_action"] < ACTION_COOLDOWN:
            return  # 冷却中，等下一轮
        if degrade(pct):
            report_state(pct)
            _hits["high"] = 0
        return

    if not STATE["throttled"] or not STATE["stopped"]:
        return
    if pct > RECOVER_PCT or _hits["low"] < CONFIRM_SAMPLES:
        return
    # 恢复要求：距上次任意动作 ACTION_COOLDOWN，且距上次恢复 RECOVER_COOLDOWN
    if now - STATE["last_action"] < ACTION_COOLDOWN:
        return
    if now - max(STATE["last_recover"], STATE["last_action"]) < RECOVER_COOLDOWN:
        return
    recover(pct)
    report_state(pct)
    _hits["low"] = 0


def sample():
    pct, free_gb = mem_pct()
    wsl_mb = wsl_mem_mb()
    dk = docker_stats()
    mmb = mumu_mb()
    msg = f"内存 {pct}% (free {free_gb}GB) | WSL2 {wsl_mb}MB | MuMu {mmb}MB"
    if dk:
        msg += " | Docker: " + "; ".join(dk[:6])
    log(msg)
    tick(pct)


def main():
    load_state()
    log(f"看门狗启动 interval={INTERVAL}s high={HIGH_PCT}% critical={CRITICAL_PCT}% "
        f"recover={RECOVER_PCT}% confirm={CONFIRM_SAMPLES} "
        f"action_cooldown={ACTION_COOLDOWN}s recover_cooldown={RECOVER_COOLDOWN}s")
    # 启动即上报一次真实内存值：否则接口里会出现 pct=0 这种误导性状态
    try:
        pct0, _ = mem_pct()
    except Exception:  # noqa: BLE001 - 上报失败不应阻止看门狗工作
        pct0 = 0.0
    report_state(pct0)
    while True:
        try:
            sample()
        except Exception as e:  # noqa: BLE001 - 单次采样异常不得终止看门狗
            log(f"采样异常，跳过本轮: {e!r}")
        time.sleep(INTERVAL)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        log("看门狗退出 (Ctrl+C)")
