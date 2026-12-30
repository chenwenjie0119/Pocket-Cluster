#!/usr/bin/env python3
"""Pocket-Cluster Mock Client

模拟推理客户端：向 Master 请求推理计划，并演示张量切分请求在
各节点间的分发过程。不加载真实模型，纯演示。

用法:
    python examples/mock_client.py
    python examples/mock_client.py --model-size 1.5

前置: Master 已在运行，且至少 1 个节点在线（可用 mock_worker.py 模拟）。
"""
import argparse
import sys
import time

from pocket_api import DEFAULT_MASTER, ApiError, health, request_plan


def main():
    parser = argparse.ArgumentParser(description="Pocket-Cluster mock client")
    parser.add_argument("--model-size", type=float, default=1.5, help="模型大小 GB")
    parser.add_argument("--master", default=DEFAULT_MASTER, help="Master 地址")
    args = parser.parse_args()

    try:
        h = health(master=args.master)
        print(f"== Cluster Health: {h['status']}, nodes={h['nodes']} ==")
    except (ApiError, OSError) as e:
        print(f"Master 不可达，请先启动 pocketd: {e}")
        sys.exit(1)

    try:
        plan = request_plan(args.model_size, master=args.master)
    except ApiError as e:
        print(f"请求推理计划失败: {e}")
        sys.exit(1)

    if not plan.get("enough"):
        print(f"内存不足: {plan.get('reason')}")
        sys.exit(1)

    print(f"\n== 推理计划（模型 {plan['model_size_gb']}GB）==")
    for ep, ratio in zip(plan["rpc_endpoints"], plan["ts_ratios"]):
        print(f"  {ep:24s} ts={ratio}")
    print(f"llama-cli 参数: {plan['cli_args']}")

    print("\n== 模拟张量切分请求分发 ==")
    for ep, ratio in zip(plan["rpc_endpoints"], plan["ts_ratios"]):
        host, port = ep.replace("tcp://", "").split(":")
        print(f"  -> 连接 {host}:{port}，分配 {ratio * 100:.0f}% 层 ... OK")
        time.sleep(0.3)
    print("推理演示完成（Mock 模式，未加载真实模型）")


if __name__ == "__main__":
    main()
