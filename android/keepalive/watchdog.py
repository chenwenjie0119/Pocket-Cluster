#!/usr/bin/env python3
"""Pocket-Cluster MuMu Worker 看门狗（宿主侧）

每 15 秒通过 adb 检查模拟器内 llama-rpc-server 是否存活，被杀则自动拉起。
配合 android/keepalive/keepalive.sh 形成"宿主侧 + 设备侧"双保险。

依赖: adb 在 PATH 中；MuMu 12 默认已开启 adb（端口 16384）。

注意: adb 的错误信息走 stderr（例如 "error: no devices/emulators found"），
必须单独读取，否则"模拟器没开"会被误判为"worker 挂了"并无限重启。
"""
import os
import subprocess
import sys
import time

ADB = os.environ.get("ADB", "adb")
SERIAL = os.environ.get("ADB_SERIAL") or None  # 多设备时指定，如 "127.0.0.1:16384"
REMOTE_BIN = "/data/local/tmp/llama-rpc-server"
RPC_PORT = 50052
CHECK_INTERVAL = 15
ADB_TIMEOUT = 15

# 这些错误说明问题在宿主机/adb 侧，重启进程没有意义。
FATAL_MARKERS = ("no devices", "device offline", "not found", "unauthorized")


def adb(*args, serial=None):
    """执行 adb 命令，返回 (stdout, stderr)。永不抛异常。"""
    cmd = [ADB]
    if serial:
        cmd += ["-s", serial]
    cmd += list(args)
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=ADB_TIMEOUT)
    except subprocess.TimeoutExpired:
        return "", f"timeout after {ADB_TIMEOUT}s"
    except OSError as e:
        return "", str(e)
    return r.stdout.strip(), r.stderr.strip()


def is_fatal(detail):
    low = detail.lower()
    return any(marker in low for marker in FATAL_MARKERS)


def restart(serial):
    # 整条命令作为一个参数交给 adb，重定向由设备端 shell 解析。
    cmd = (f"nohup {REMOTE_BIN} --host 0.0.0.0 --port {RPC_PORT} "
           f">/data/local/tmp/rpc.log 2>&1 &")
    out, err = adb("shell", cmd, serial=serial)
    if err:
        print(f"[watchdog] 重启命令返回错误: {err}")
    return out


def main():
    if SERIAL:
        serial = SERIAL
    else:
        out, err = adb("get-serialno")
        if err or not out or out == "unknown":
            print(f"[watchdog] 无法获取设备序列号（{err or out or 'empty'}），"
                  f"请确认模拟器已启动且 adb 在 PATH 中。将每 {CHECK_INTERVAL}s 重试。")
            serial = None
        else:
            serial = out
    print(f"[watchdog] serial={serial or 'auto'}, interval={CHECK_INTERVAL}s")

    while True:
        out, err = adb("shell", "pidof llama-rpc-server ggml-rpc-server", serial=serial)
        detail = err or out
        pid = out.strip()

        if err and is_fatal(err):
            # 设备不可达：只报告，不做无意义的重启风暴。
            print(f"[watchdog] 设备不可用，跳过本轮: {err}")
        elif not pid:
            print("[watchdog] worker down, restarting...")
            restart(serial)
            time.sleep(3)
            pid, err2 = adb("shell", "pidof llama-rpc-server ggml-rpc-server", serial=serial)
            print(f"[watchdog] worker pid={pid or 'STILL DOWN'}"
                  + (f" (adb: {err2})" if err2 else ""))
        else:
            print(f"[watchdog] worker alive pid={pid}")
        time.sleep(CHECK_INTERVAL)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(0)
