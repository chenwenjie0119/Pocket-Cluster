# Pocket-Cluster 一键启动（Docker workers + MuMu worker + Master）
# 用法: powershell -ExecutionPolicy Bypass -File start_cluster.ps1 [-ApiToken <token>]
#
# 说明：PowerShell 不会因外部程序非零退出码而抛异常，$ErrorActionPreference='Stop'
# 只对 cmdlet 有效，所以每个外部调用后都显式检查 $LASTEXITCODE。
param(
  [string]$ApiToken = $env:POCKET_TOKEN
)
$ErrorActionPreference = 'Stop'
$root = Split-Path (Split-Path $PSScriptRoot -Parent) -Parent
$masterUrl = 'http://127.0.0.1:8080'
$headers = @{}
if ($ApiToken) { $headers['X-Pocket-Token'] = $ApiToken }

Write-Host '[1/5] 启动 Docker worker...'
Push-Location (Join-Path $root 'docker')
docker compose up -d --build
if ($LASTEXITCODE -ne 0) {
  Pop-Location
  throw "docker compose up 失败 (exit=$LASTEXITCODE)，请确认 Docker Desktop 已运行且已 clone docker/llama.cpp"
}
Pop-Location

Write-Host '[2/5] 检查 MuMu adb...'
adb devices
if ($LASTEXITCODE -ne 0) {
  Write-Warning "adb 不可用 (exit=$LASTEXITCODE)，Android worker 将被跳过；Docker worker 不受影响"
}

Write-Host '[3/5] 启动 Master (pocketd)...'
$masterExe = Join-Path $root 'master\pocketd.exe'
if (-not (Test-Path $masterExe)) {
  Write-Host '首次运行，编译 Master...'
  Push-Location (Join-Path $root 'master')
  go build -o pocketd.exe ./cmd/pocketd
  $buildExit = $LASTEXITCODE
  Pop-Location
  if ($buildExit -ne 0) { throw "go build 失败 (exit=$buildExit)，请确认已安装 Go 1.21+" }
}
$masterArgs = @()
if ($ApiToken) { $masterArgs += @('-api-token', $ApiToken) }
Start-Process -FilePath $masterExe -ArgumentList $masterArgs -WindowStyle Minimized

Write-Host '等待 Master 启动...'
$masterReady = $false
for ($i = 0; $i -lt 10; $i++) {
  Start-Sleep -Seconds 1
  try {
    Invoke-RestMethod -Uri "$masterUrl/api/v1/health" -TimeoutSec 1 | Out-Null
    $masterReady = $true
    break
  } catch {}
}
if (-not $masterReady) {
  throw 'Master 未在 10 秒内就绪（健康检查失败）。请直接运行 master\pocketd.exe 查看报错，常见原因：8080 端口被占用'
}

Write-Host '[4/5] 注册节点（演示用，3 个 worker）...'
$nodes = @(
  @{id='worker-1'; addr='127.0.0.1:50052'; arch='linux-x86_64'; mem_total=1536; mem_free=1400; cpus=2; capabilities=@('cpu')},
  @{id='worker-2'; addr='127.0.0.1:50053'; arch='linux-x86_64'; mem_total=1536; mem_free=1400; cpus=2; capabilities=@('cpu')},
  @{id='worker-3'; addr='127.0.0.1:50054'; arch='android-x86_64'; mem_total=1200; mem_free=900; cpus=4; capabilities=@('cpu')}
)
foreach ($n in $nodes) {
  $json = $n | ConvertTo-Json -Compress
  try {
    Invoke-RestMethod -Uri "$masterUrl/api/v1/nodes/register" -Method Post -Body $json `
      -ContentType 'application/json' -Headers $headers | Out-Null
    Write-Host "  注册成功: $($n.id)"
  } catch {
    Write-Warning "  注册失败: $($n.id) -> $($_.Exception.Message)"
  }
}

Write-Host '[5/5] 健康检查...'
Start-Sleep -Seconds 2
Invoke-RestMethod -Uri "$masterUrl/api/v1/health" -Headers $headers | ConvertTo-Json -Compress
Write-Host "Dashboard: $masterUrl/$(if ($ApiToken) { "?token=$ApiToken" })"
