#!/system/bin/sh
# Pocket-Cluster Android Worker 保活（模拟器内单进程守护）
# 每 10 秒检查 rpc-server，被杀立即重启。
#
# 兼容新版 llama.cpp：RPC server 已并入 ggml，产物名为 ggml-rpc-server；
# 旧版为 llama-rpc-server。两者都在检测范围内，避免"名字对不上"导致每 10 秒
# 重复拉起、进程越堆越多。
#
# 用法: adb shell "nohup sh /data/local/tmp/keepalive.sh >/dev/null 2>&1 &"
BIN=/data/local/tmp/llama-rpc-server
PORT=${RPC_PORT:-50052}
LOG=/data/local/tmp/keepalive.log
RPC_LOG=/data/local/tmp/rpc.log
LOG_MAX=1048576

is_alive() {
  pidof llama-rpc-server >/dev/null 2>&1 && return 0
  pidof ggml-rpc-server >/dev/null 2>&1 && return 0
  return 1
}

rotate() {
  # 超过 1MB 直接截断，避免长期运行写满 /data
  size=$(wc -c < "$LOG" 2>/dev/null || echo 0)
  if [ "$size" -gt "$LOG_MAX" ]; then
    echo "[keepalive] $(date) log rotated (was ${size}B)" > "$LOG"
  fi
}

while true; do
  if ! is_alive; then
    echo "[keepalive] $(date) restart $BIN" >> "$LOG"
    rotate
    nohup "$BIN" --host 0.0.0.0 --port "$PORT" > "$RPC_LOG" 2>&1 &
  fi
  sleep 10
done
