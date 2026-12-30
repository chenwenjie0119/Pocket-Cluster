#!/usr/bin/env python3
"""Pocket-Cluster Mock Worker

无需编译 llama.cpp 即可模拟推理节点：向 Master 注册并周期上报心跳。
默认同时模拟 worker-1 / worker-2 / worker-3 三个节点，打开 Dashboard
即可看到三个绿色在线节点。

Master 重启（注册表丢失）时会收到 404，此时自动重新注册，实现自愈。

用法:
    python examples/mock_worker.py                      # 模拟 3 个节点
    python examples/mock_worker.py --single worker-1    # 只模拟 1 个节点

前置: Master (pocketd) 已在 http://127.0.0.1:8080 运行。
"""
import argparse
import random
import sys
import threading
import time

from pocket_api import DEFAULT_MASTER, ApiError, heartbeat, register

HEARTBEAT_SEC = 10  # 心跳间隔，必须小于 Master 的 --node-ttl（默认 30 秒）

DEFAULT_NODES = [
    {"id": "worker-1", "addr": "127.0.0.1:50052", "arch": "linux-x86_64",
     "mem_total": 1536, "mem_free": 1400, "cpus": 2, "capabilities": ["cpu"]},
    {"id": "worker-2", "addr": "127.0.0.1:50053", "arch": "linux-x86_64",
     "mem_total": 1536, "mem_free": 1400, "cpus": 2, "capabilities": ["cpu"]},
    {"id": "worker-3", "addr": "127.0.0.1:50054", "arch": "android-x86_64",
     "mem_total": 1200, "mem_free": 900, "cpus": 4, "capabilities": ["cpu"]},
]


def do_register(node, master):
    try:
        register(node, master=master)
        print(f"[{node['id']}] registered -> {node['addr']} ({node['arch']})")
        return True
    except (ApiError, OSError) as e:
        print(f"[{node['id']}] 注册失败，确认 Master 已启动: {e}")
        return False


def run_node(node, master):
    if not do_register(node, master):
        return

    free = node["mem_free"]
    while True:
        time.sleep(HEARTBEAT_SEC)
        # 模拟真实负载：空闲内存小幅波动
        free = max(64, min(node["mem_total"], int(free + random.uniform(-120, 120))))
        try:
            reply = heartbeat(node["id"], free, master=master)
            status = reply.get("status")
            if status == "failed":
                print(f"[{node['id']}] Master 标记为失败: {reply.get('reason')}，等待人工 recover")
            else:
                print(f"[{node['id']}] heartbeat mem_free={free}MB")
        except ApiError as e:
            if e.status == 404:
                # Master 重启后注册表为空：自动重新注册，避免节点永久消失。
                print(f"[{node['id']}] Master 不认识该节点（404），重新注册")
                do_register(node, master)
            elif e.status == 401:
                print(f"[{node['id']}] 鉴权失败，请设置环境变量 POCKET_TOKEN")
            else:
                print(f"[{node['id']}] 心跳失败: {e}")
        except OSError as e:
            print(f"[{node['id']}] 心跳失败: {e}")


def main():
    parser = argparse.ArgumentParser(description="Pocket-Cluster mock worker")
    parser.add_argument("--single", metavar="NODE_ID", help="只模拟指定节点（worker-1/2/3）")
    parser.add_argument("--master", default=DEFAULT_MASTER, help="Master 地址")
    args = parser.parse_args()

    nodes = DEFAULT_NODES
    if args.single:
        nodes = [n for n in nodes if n["id"] == args.single]
        if not nodes:
            print(f"未知节点: {args.single}")
            sys.exit(1)

    threads = [threading.Thread(target=run_node, args=(n, args.master), daemon=True) for n in nodes]
    for t in threads:
        t.start()

    print(f"Mock 集群已启动（{len(nodes)} 个节点），打开 {args.master}/ 查看 Dashboard")
    print("按 Ctrl+C 退出")
    try:
        while True:
            time.sleep(1)
    except KeyboardInterrupt:
        print("\nMock workers 已退出")


if __name__ == "__main__":
    main()
