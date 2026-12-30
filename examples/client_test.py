#!/usr/bin/env python3
"""Pocket-Cluster 客户端演示：查询 Master 推理计划并打印 llama-cli 命令"""
import argparse
import json
import sys

from pocket_api import DEFAULT_MASTER, ApiError, health, list_nodes, request_plan


def main():
    parser = argparse.ArgumentParser(description="Pocket-Cluster client demo")
    parser.add_argument("--model-size", type=float, default=1.0,
                        help="你的 GGUF 模型文件大小（GB）")
    parser.add_argument("--master", default=DEFAULT_MASTER, help="Master 地址")
    args = parser.parse_args()

    try:
        h = health(master=args.master)
        print(f"== Cluster Health: {h['status']}, nodes={h['nodes']} ==")
    except (ApiError, OSError) as e:
        print(f"Master 不可达: {e}")
        sys.exit(1)

    try:
        nodes = list_nodes(master=args.master)
    except ApiError as e:
        print(f"读取节点列表失败: {e}")
        sys.exit(1)

    print("\n节点:")
    for n in nodes:
        print(f"  - {n['id']:10s} {n['addr']:22s} status={n.get('status', '?'):8s} "
              f"mem_free={n['mem_free']}MB")

    try:
        plan = request_plan(args.model_size, master=args.master)
    except ApiError as e:
        print(f"\n请求推理计划失败: {e}")
        sys.exit(1)

    print("\n== 推理计划 ==")
    print(json.dumps(plan, ensure_ascii=False, indent=2))

    if plan.get("enough"):
        print(f"\n推荐命令:\n  llama-cli -m models/YOUR_MODEL.gguf {plan['cli_args']} -p \"Hi\"")
        if plan.get("args"):
            print("结构化参数（避免 shell 展开）:", plan["args"])
    else:
        print(f"\n资源不足: {plan.get('reason')}")


if __name__ == "__main__":
    main()
