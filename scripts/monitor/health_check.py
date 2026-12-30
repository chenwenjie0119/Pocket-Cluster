#!/usr/bin/env python3
"""Pocket-Cluster 节点健康检查：探测 Master 与各 worker RPC 端口连通性

节点列表优先从 Master 的 GET /api/v1/nodes 读取（不再硬编码）；
Master 不可达或节点表为空时退回内置的三个默认节点。

退出码（可用于 CI / 计划任务门禁）：
    0  全部检查通过
    1  存在失败项
"""
import json
import os
import socket
import sys
import urllib.error
import urllib.request

FALLBACK_NODES = [
    ("worker-1", "127.0.0.1", 50052),
    ("worker-2", "127.0.0.1", 50053),
    ("worker-3 (MuMu)", "127.0.0.1", 50054),
]
TOKEN = os.environ.get("POCKET_TOKEN", "")


def probe(host, port, timeout=3):
    try:
        with socket.create_connection((host, port), timeout=timeout):
            return True
    except OSError:
        return False


def http_json(url, timeout=3):
    req = urllib.request.Request(url)
    if TOKEN:
        req.add_header("X-Pocket-Token", TOKEN)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def check_master(master, timeout=3):
    """请求 Master /api/v1/health，返回 (ok, 描述信息)。"""
    try:
        data = http_json(master.rstrip("/") + "/api/v1/health", timeout)
        return True, f"status={data.get('status', '?')}, online_nodes={data.get('nodes', 0)}"
    except Exception as e:  # noqa: BLE001 - 健康检查要吞掉所有异常并报告
        return False, str(e)


def discover_nodes(master, timeout=3):
    """从 Master 读取在线节点；失败返回空列表，由调用方回退默认值。"""
    try:
        data = http_json(master.rstrip("/") + "/api/v1/nodes", timeout)
    except Exception:  # noqa: BLE001
        return []
    out = []
    for n in data.get("nodes", []):
        if n.get("status") != "online":
            continue
        addr = str(n.get("addr", ""))
        if addr.count(":") != 1:
            continue
        host, port = addr.split(":")
        try:
            out.append((str(n.get("id", "?")), host, int(port)))
        except ValueError:
            continue
    return out


def main():
    master = sys.argv[1] if len(sys.argv) > 1 else os.environ.get(
        "POCKET_MASTER", "http://127.0.0.1:8080")
    print(f"== Pocket-Cluster Health Check ==\nMaster: {master}")

    master_ok, master_info = check_master(master)
    print(f"[{'OK ' if master_ok else 'DOWN'}] master {'':<16} {master} -> {master_info}")

    nodes = discover_nodes(master)
    source = "Master /api/v1/nodes"
    if not nodes:
        nodes = FALLBACK_NODES
        source = "内置默认列表（Master 不可达或节点表为空）"
    print(f"节点来源: {source}")

    failed = [] if master_ok else ["master"]
    for name, host, port in nodes:
        alive = probe(host, port)
        if not alive:
            failed.append(name)
        print(f"[{'OK ' if alive else 'DOWN'}] {name:<18} {host}:{port}")

    if failed:
        print(f"\nSOME CHECKS FAILED: {', '.join(failed)}")
        return 1
    print("\nALL OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
