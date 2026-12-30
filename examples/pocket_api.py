"""Pocket-Cluster 控制面 API 客户端。

示例脚本（mock_worker / mock_client / client_test）共用这一份实现，
避免三处重复维护同一个 HTTP 封装。

环境变量：
    POCKET_MASTER  Master 地址，默认 http://127.0.0.1:8080
    POCKET_TOKEN   控制面 token（Master 启动时用了 --api-token 就必须设置）
"""
from __future__ import annotations

import json
import os
import urllib.error
import urllib.request

DEFAULT_MASTER = os.environ.get("POCKET_MASTER", "http://127.0.0.1:8080")
DEFAULT_TOKEN = os.environ.get("POCKET_TOKEN", "")


class ApiError(RuntimeError):
    """控制面返回非 2xx 时抛出，保留状态码便于调用方区分 404/401/409。"""

    def __init__(self, status: int, detail: str):
        super().__init__(f"HTTP {status}: {detail}")
        self.status = status
        self.detail = detail


def api(path, body=None, method=None, master=DEFAULT_MASTER, token=None, timeout=5):
    """调用 Master 控制面接口；body 不为 None 时按 JSON POST 发送。"""
    method = method or ("POST" if body is not None else "GET")
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    tok = DEFAULT_TOKEN if token is None else token
    if tok:
        headers["X-Pocket-Token"] = tok
    req = urllib.request.Request(master.rstrip("/") + path, data=data,
                                 headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        detail = e.read().decode("utf-8", "replace").strip()
        raise ApiError(e.code, detail or str(e.reason)) from e


def health(master=DEFAULT_MASTER, token=None):
    return api("/api/v1/health", master=master, token=token)


def list_nodes(master=DEFAULT_MASTER, token=None):
    return api("/api/v1/nodes", master=master, token=token).get("nodes", [])


def register(node, force=False, master=DEFAULT_MASTER, token=None):
    payload = dict(node)
    if force:
        payload["force"] = True
    return api("/api/v1/nodes/register", payload, master=master, token=token)


def heartbeat(node_id, mem_free, master=DEFAULT_MASTER, token=None):
    return api("/api/v1/nodes/heartbeat", {"id": node_id, "mem_free": int(mem_free)},
               master=master, token=token)


def request_plan(model_size_gb, master=DEFAULT_MASTER, token=None):
    return api("/api/v1/plan", {"model_size_gb": float(model_size_gb)},
               master=master, token=token)


def mark_failed(node_id, reason, master=DEFAULT_MASTER, token=None):
    return api("/api/v1/nodes/fail", {"id": node_id, "reason": reason},
               master=master, token=token)


def recover(node_id, master=DEFAULT_MASTER, token=None):
    return api("/api/v1/nodes/recover", {"id": node_id}, master=master, token=token)
