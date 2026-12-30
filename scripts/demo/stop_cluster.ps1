# Pocket-Cluster 一键停止
$ErrorActionPreference = 'Continue'
$root = Split-Path (Split-Path $PSScriptRoot -Parent) -Parent

Write-Host '[1/4] 停 MuMu worker...'
adb shell "pkill -f llama-rpc-server" 2>$null
if ($LASTEXITCODE -ne 0) { Write-Host "  adb 不可用或模拟器未运行 (exit=$LASTEXITCODE)，跳过" }

Write-Host '[2/4] 停 Docker worker...'
Push-Location (Join-Path $root 'docker')
docker compose down
if ($LASTEXITCODE -ne 0) { Write-Host "  docker compose down 失败 (exit=$LASTEXITCODE)" }
Pop-Location

Write-Host '[3/4] 停 Master...'
$procs = Get-Process -Name 'pocketd' -ErrorAction SilentlyContinue
if ($procs) {
  $procs | Stop-Process -Force
  Write-Host "  已停止 $($procs.Count) 个 pocketd 进程"
} else {
  Write-Host '  pocketd 未在运行'
}

Write-Host '[4/4] 完成'
