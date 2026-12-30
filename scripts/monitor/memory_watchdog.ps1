# Pocket-Cluster 宿主机内存监控与自动降级 / 自动恢复（PowerShell 版）
# 用法:
#   powershell -ExecutionPolicy Bypass -File memory_watchdog.ps1 `
#     [-Interval 5] [-HighPct 88] [-CriticalPct 93] [-RecoverPct 85] `
#     [-ConfirmSamples 2] [-ActionCooldownSec 30] [-RecoverCooldownSec 120] [-MasterUrl http://127.0.0.1:8080]
#
# 修复 / 增强要点：
#  1) WSL2 内存改为直接解析 `wsl -e free -m`，不再依赖 awk + 反斜杠转义（旧写法恒为 -1）；
#  2) 桌面通知改为后台作业，MessageBox 不再阻塞监控主循环；
#  3) 所有外部命令检查 $LASTEXITCODE，失败写日志而不是静默吞掉；
#  4) 日志超过 5MB 自动轮转；单次采样异常不终止看门狗；
#  5) 新增自动恢复：内存回落到 RecoverPct 以下并连续确认后，逆序启回此前被停的 worker，
#     并把状态上报 Master（/api/v1/health、/api/v1/host/state 可见）；
#  6) 降级/恢复都做"连续采样确认 + 动作冷却"，RecoverPct~HighPct 之间是死区，避免阈值附近反复启停。
param(
  [int]$Interval = 5,
  [double]$HighPct = 88,
  [double]$CriticalPct = 93,
  [double]$RecoverPct = 85,
  [int]$ConfirmSamples = 2,
  [int]$ActionCooldownSec = 30,
  [int]$RecoverCooldownSec = 120,
  [string]$MasterUrl = ''
)
$ErrorActionPreference = 'Continue'
$logDir = Join-Path $env:USERPROFILE '.pocket-cluster'
New-Item -ItemType Directory -Force -Path $logDir | Out-Null
$logFile = Join-Path $logDir 'memory.log'
$stateFile = Join-Path $logDir 'watchdog-state.json'
$logMaxBytes = 5MB
$worker2 = 'pocket-worker-2'
$worker1 = 'pocket-worker-1'
$mumuAlias = 'mumu'
$script:lastNotify = [datetime]::MinValue

if (-not $MasterUrl) {
  if ($env:POCKET_MASTER_URL) { $MasterUrl = $env:POCKET_MASTER_URL } else { $MasterUrl = 'http://127.0.0.1:8080' }
}
$MasterUrl = $MasterUrl.TrimEnd('/')
$token = ''
if ($env:POCKET_TOKEN) { $token = $env:POCKET_TOKEN }
elseif ($env:POCKET_MASTER_TOKEN) { $token = $env:POCKET_MASTER_TOKEN }

# 运行时状态：stopped 记录"因红线被本脚本停掉、等内存回落要恢复"的服务，顺序即停机顺序
$script:stopped = @()
$script:throttled = $false
$script:level = 'normal'
$script:reason = ''
$script:lastAction = 0
$script:lastRecover = 0
$script:recoveredAt = ''
$script:confirm = [Math]::Max(1, $ConfirmSamples)
$script:hitsHigh = 0
$script:hitsLow = 0

function Write-Log($msg) {
  $line = "[{0}] {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $msg
  try {
    if ((Test-Path $logFile) -and ((Get-Item $logFile).Length -gt $logMaxBytes)) {
      Move-Item -Path $logFile -Destination "$logFile.1" -Force -ErrorAction Stop
    }
    Add-Content -Path $logFile -Value $line -Encoding UTF8 -ErrorAction Stop
  } catch {
    Write-Host "[warn] 写日志失败: $($_.Exception.Message)"
  }
  Write-Host $line
}

function Get-UnixNow { return [DateTimeOffset]::UtcNow.ToUnixTimeSeconds() }

function Save-State {
  # 落盘降级/恢复状态：看门狗重启后仍知道"哪些服务是我停的"，否则永远不会自动恢复
  try {
    $payload = [ordered]@{
      level               = $script:level
      throttled           = $script:throttled
      stopped             = @($script:stopped)
      reason              = $script:reason
      recovered_at        = $script:recoveredAt
      updated_at          = (Get-Date -Format 'yyyy-MM-dd HH:mm:ss')
      thresholds          = [ordered]@{
        high_pct              = $HighPct
        critical_pct          = $CriticalPct
        recover_pct           = $RecoverPct
        confirm_samples       = $script:confirm
        action_cooldown_sec   = $ActionCooldownSec
        recover_cooldown_sec  = $RecoverCooldownSec
      }
    }
    ($payload | ConvertTo-Json -Depth 4) | Set-Content -Path $stateFile -Encoding UTF8 -ErrorAction Stop
  } catch {
    Write-Log "[warn] 写状态文件失败: $($_.Exception.Message)"
  }
}

function Load-State {
  if (-not (Test-Path $stateFile)) { return }
  try {
    $data = Get-Content -Path $stateFile -Raw -Encoding UTF8 | ConvertFrom-Json
  } catch {
    Write-Log "[warn] 解析状态文件失败（按未降级处理）: $($_.Exception.Message)"
    return
  }
  if ($data.stopped) { $script:stopped = @($data.stopped | Where-Object { $_ }) }
  $script:throttled = [bool]$data.throttled -or ($script:stopped.Count -gt 0)
  if ($data.level) { $script:level = [string]$data.level }
  if ($script:throttled -and $script:stopped.Count -eq 0) {
    # 有降级标记却没有待恢复项：说明上次已恢复完成，纠正状态
    $script:throttled = $false
    $script:level = 'normal'
  }
  if ($script:stopped.Count -gt 0) {
    Write-Log "从 $stateFile 恢复状态：待恢复服务 $($script:stopped -join ',')"
  }
}

function Send-HostState([double]$pct) {
  # 尽力而为上报：Master 没起 / 网络不通只写 warn，不影响看门狗
  $body = [ordered]@{
    level     = $script:level
    throttled = $script:throttled
    pct       = $pct
    stopped   = @($script:stopped)
    reason    = $script:reason
    reporter  = 'powershell-watchdog'
  }
  if ($script:recoveredAt) { $body['recovered_at'] = $script:recoveredAt }
  $params = @{
    Uri         = "$MasterUrl/api/v1/host/state/report"
    Method      = 'Post'
    ContentType = 'application/json; charset=utf-8'
    Body        = [System.Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json -Depth 4))
    TimeoutSec  = 5
    ErrorAction = 'Stop'
  }
  # 控制面鉴权头是 X-Pocket-Token（不是 Authorization: Bearer），写错会被 401 拦掉
  if ($token) { $params['Headers'] = @{ 'X-Pocket-Token' = $token } }
  try {
    Invoke-RestMethod @params | Out-Null
    return $true
  } catch {
    Write-Log "[warn] 上报 Master 失败（忽略）: $($_.Exception.Message)"
    return $false
  }
}

function Get-MemUsage {
  $os = Get-CimInstance Win32_OperatingSystem -ErrorAction Stop
  $total = [double]$os.TotalVisibleMemorySize    # KB
  $free = [double]$os.FreePhysicalMemory         # KB
  if ($total -le 0) { return $null }
  return [pscustomobject]@{
    Pct    = [math]::Round(($total - $free) / $total * 100, 1)
    FreeGB = [math]::Round($free / 1MB, 2)
  }
}

function Get-WslMemMB {
  $out = & wsl.exe -e free -m 2>$null
  if ($LASTEXITCODE -ne 0 -or -not $out) { return -1 }
  $line = $out | Where-Object { $_ -match '^\s*Mem:' } | Select-Object -First 1
  if (-not $line) { return -1 }
  $parts = @($line -split '\s+' | Where-Object { $_ -ne '' })
  if ($parts.Count -lt 3) { return -1 }
  $used = 0
  if ([int]::TryParse($parts[2], [ref]$used)) { return $used }
  return -1
}

function Get-DockerMem {
  $out = & docker stats --no-stream --format "{{.Name}}|{{.MemUsage}}" 2>$null
  if ($LASTEXITCODE -ne 0) { Write-Log "docker stats 失败 (exit=$LASTEXITCODE)"; return @() }
  return @($out | Where-Object { $_ })
}

function Show-Notify($msg) {
  # MessageBox 是模态调用，直接放在主循环会阻塞监控；
  # 放到后台作业里弹出，主循环继续采样。
  if (((Get-Date) - $script:lastNotify).TotalMinutes -lt 5) { return }
  $script:lastNotify = Get-Date
  try {
    Start-Job -ScriptBlock {
      param($text)
      Add-Type -AssemblyName System.Windows.Forms
      [System.Windows.Forms.MessageBox]::Show($text, 'Pocket-Cluster Watchdog') | Out-Null
    } -ArgumentList $msg | Out-Null
  } catch {
    Write-Log "桌面通知失败（已忽略）: $($_.Exception.Message)"
  }
}

function Stop-Worker($name) {
  # 已停过就跳过，保证动作幂等（冷却窗口内可能被重复调用）
  if ($script:stopped -contains $name) { return $false }
  Write-Log "降级: 停止容器 $name (docker stop)"
  & docker stop $name 2>$null | Out-Null
  if ($LASTEXITCODE -ne 0) {
    Write-Log "降级失败: docker stop $name (exit=$LASTEXITCODE)"
    return $false
  }
  $script:stopped = @($script:stopped) + $name
  return $true
}

function Stop-MumuWorker {
  if ($script:stopped -contains $mumuAlias) { return $false }
  Write-Log "降级: 停止 MuMu Android worker"
  & adb shell "pkill -f rpc-server" 2>$null | Out-Null
  if ($LASTEXITCODE -ne 0) {
    Write-Log "降级失败: adb pkill (exit=$LASTEXITCODE)"
    return $false
  }
  $script:stopped = @($script:stopped) + $mumuAlias
  return $true
}

function Start-Worker($name) {
  Write-Log "恢复: 启动容器 $name (docker start)"
  & docker start $name 2>$null | Out-Null
  if ($LASTEXITCODE -ne 0) {
    Write-Log "恢复失败: docker start $name (exit=$LASTEXITCODE)"
    return $false
  }
  return $true
}

function Start-MumuWorker {
  Write-Log "恢复: 重新拉起 MuMu Android worker"
  # 单引号字符串：$B 原样交给 Android sh 展开，PowerShell 不做变量替换
  $cmd = 'B=/data/local/tmp/ggml-rpc-server; [ -f $B ] || B=/data/local/tmp/llama-rpc-server; [ -f $B ] || { echo "rpc server binary not found"; exit 3; }; nohup $B --host 0.0.0.0 --port 50052 >/dev/null 2>&1 &'
  & adb shell $cmd 2>$null | Out-Null
  if ($LASTEXITCODE -ne 0) {
    Write-Log "恢复失败: adb 拉起 rpc-server (exit=$LASTEXITCODE)"
    return $false
  }
  return $true
}

function Invoke-Degrade([double]$pct) {
  $acted = $false
  if ($pct -ge $CriticalPct) {
    Write-Log "!!! 超过 ${CriticalPct}% 临界线，执行强降级"
    $script:level = 'critical'
    $script:reason = "内存 $pct% >= 临界阈值 ${CriticalPct}%"
    if (Stop-MumuWorker) { $acted = $true }
    if (Stop-Worker $worker2) { $acted = $true }
    if (Stop-Worker $worker1) { $acted = $true }
    Show-Notify "Pocket-Cluster 内存超过 ${CriticalPct}%，已停止全部 Worker！"
  } else {
    Write-Log "!! 超过 ${HighPct}%，按优先级降级（先停 worker-2）"
    $script:level = 'high'
    $script:reason = "内存 $pct% >= 一级阈值 ${HighPct}%"
    if (Stop-Worker $worker2) { $acted = $true }
    if ($pct -ge ($HighPct + 3)) { if (Stop-MumuWorker) { $acted = $true } }
    Show-Notify "Pocket-Cluster 内存超过 ${HighPct}%，已降级 worker-2。"
  }
  if ($acted) {
    $script:throttled = $true
    $script:lastAction = Get-UnixNow
    $script:recoveredAt = ''
    Save-State
  }
  return $acted
}

function Invoke-Recover([double]$pct) {
  Write-Log "内存回落到 $pct% <= ${RecoverPct}%，开始恢复被停服务: $($script:stopped -join ',')"
  $remaining = @()
  # 逆序启动：先启回最后被停的
  for ($i = $script:stopped.Count - 1; $i -ge 0; $i--) {
    $item = $script:stopped[$i]
    $ok = $false
    if ($item -eq $mumuAlias) { $ok = Start-MumuWorker } else { $ok = Start-Worker $item }
    if (-not $ok) { $remaining = @($item) + $remaining }
  }
  $script:stopped = $remaining
  if ($remaining.Count -gt 0) {
    $script:reason = "内存 $pct% 已回落，但 $($remaining -join ',') 恢复失败，下轮重试"
    Write-Log "恢复未完成，仍需重试: $($remaining -join ',')"
  } else {
    $script:throttled = $false
    $script:level = 'normal'
    $script:reason = "内存回落到 $pct% (<= ${RecoverPct}%)，已恢复全部服务"
    $script:recoveredAt = (Get-Date -Format 'yyyy-MM-dd HH:mm:ss')
    Write-Log "恢复完成：全部服务已可用 ($pct%)"
    Show-Notify "Pocket-Cluster 内存回落到 $pct%，已恢复全部 Worker。"
  }
  $script:lastRecover = Get-UnixNow
  $script:lastAction = $script:lastRecover
  Save-State
  return ($remaining.Count -eq 0)
}

function Invoke-Tick([double]$pct) {
  # 滞回死区 + 连续确认 + 动作冷却，三重防抖
  $now = Get-UnixNow
  if ($pct -ge $HighPct) {
    $script:hitsHigh++
    $script:hitsLow = 0
  } elseif ($pct -le $RecoverPct) {
    $script:hitsLow++
    $script:hitsHigh = 0
  } else {
    $script:hitsHigh = 0
    $script:hitsLow = 0
  }

  if ($pct -ge $HighPct -and $script:hitsHigh -ge $script:confirm) {
    if (($now - $script:lastAction) -lt $ActionCooldownSec) { return }
    if (Invoke-Degrade $pct) {
      Send-HostState $pct | Out-Null
      $script:hitsHigh = 0
    }
    return
  }

  if (-not $script:throttled -or $script:stopped.Count -eq 0) { return }
  if ($pct -gt $RecoverPct -or $script:hitsLow -lt $script:confirm) { return }
  if (($now - $script:lastAction) -lt $ActionCooldownSec) { return }
  if (($now - [Math]::Max($script:lastRecover, $script:lastAction)) -lt $RecoverCooldownSec) { return }
  Invoke-Recover $pct | Out-Null
  Send-HostState $pct | Out-Null
  $script:hitsLow = 0
}

Load-State
Write-Log "内存看门狗启动 (interval=${Interval}s, high=${HighPct}%, critical=${CriticalPct}%, recover=${RecoverPct}%, confirm=$($script:confirm), actionCooldown=${ActionCooldownSec}s, recoverCooldown=${RecoverCooldownSec}s)"
# 启动即上报一次真实内存值：否则接口里会出现 pct=0 这种误导性状态
$startPct = 0
try {
  $m0 = Get-MemUsage
  if ($m0) { $startPct = $m0.Pct }
} catch {
  Write-Log "启动时读取内存失败: $($_.Exception.Message)"
}
Send-HostState $startPct | Out-Null

while ($true) {
  try {
    $m = Get-MemUsage
    if (-not $m) {
      Write-Log "读取内存失败，跳过本轮"
    } else {
      $wslMB = Get-WslMemMB
      $dockerLines = Get-DockerMem
      $mumuMB = 0
      try {
        $sum = (Get-Process -ErrorAction SilentlyContinue |
          Where-Object { $_.ProcessName -match 'MuMu|Nemu' } |
          Measure-Object -Property WorkingSet64 -Sum).Sum
        $mumuMB = [math]::Round($sum / 1MB, 0)
      } catch {
        Write-Log "读取 MuMu 进程内存失败: $($_.Exception.Message)"
      }

      $summary = "内存使用 $($m.Pct)% (free $($m.FreeGB)GB) | WSL2 已用 ${wslMB}MB | MuMu ${mumuMB}MB"
      $dockerOneLine = ($dockerLines | Select-Object -First 6) -join ' ; '
      if ($dockerOneLine) { $summary += " | Docker: $dockerOneLine" }
      Write-Log $summary

      Invoke-Tick $m.Pct
    }
  } catch {
    Write-Log "采样异常，跳过本轮: $($_.Exception.Message)"
  }

  # 清理已结束的通知作业，避免作业表无限增长
  Get-Job -ErrorAction SilentlyContinue | Where-Object { $_.State -ne 'Running' } |
    Remove-Job -Force -ErrorAction SilentlyContinue

  Start-Sleep -Seconds $Interval
}
