# 检查 Docker Desktop 并构建启动 worker 容器
$ErrorActionPreference = 'Stop'

docker info *> $null
if ($LASTEXITCODE -ne 0) {
  throw 'Docker 不可用。请确认 Docker Desktop 已安装并切换到 WSL2 后端后重试。'
}

if (-not (Test-Path (Join-Path $PSScriptRoot '..\..\docker\llama.cpp'))) {
  throw 'docker/llama.cpp 不存在。请先执行: git clone --depth 1 https://github.com/ggml-org/llama.cpp.git docker/llama.cpp'
}

Write-Host '[1/2] 构建并启动 worker 容器...'
Push-Location (Join-Path $PSScriptRoot '..\..\docker')
docker compose up -d --build
$composeExit = $LASTEXITCODE
Pop-Location
if ($composeExit -ne 0) { throw "docker compose up 失败 (exit=$composeExit)" }

Write-Host '[2/2] 验证...'
docker ps --filter 'name=pocket-worker'
if ($LASTEXITCODE -ne 0) { throw "docker ps 失败 (exit=$LASTEXITCODE)" }
docker stats --no-stream --format 'table {{.Name}}\t{{.MemUsage}}\t{{.MemPerc}}'
if ($LASTEXITCODE -ne 0) { Write-Host "docker stats 失败 (exit=$LASTEXITCODE)，请手动检查容器状态" }
