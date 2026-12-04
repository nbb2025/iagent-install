param([switch]$Purge, [Alias('h')][switch]$Help)
$ErrorActionPreference = 'Stop'
if ($Help) { Write-Host '用法：.\uninstall.ps1 [-Purge]'; return }

function Get-iAgentItem([string]$path) {
  try { Get-Item -LiteralPath $path -Force } catch [System.Management.Automation.ItemNotFoundException] { }
}
function Get-iAgentDirectory([string]$path) {
  if ($path -notmatch '^(?:[A-Za-z]:[\\/]|\\\\[^?\\.][^\\]*\\[^\\]+(?:\\|$))' -or $path -match '[\r\n\x00]') {
    throw "卸载路径必须是绝对路径：$path"
  }
  $path = [IO.Path]::GetFullPath($path).TrimEnd('\', '/')
  if ($path -eq [IO.Path]::GetPathRoot($path).TrimEnd('\', '/')) { throw "卸载路径不能是磁盘根目录：$path" }
  for ($dir = $path; $dir; $dir = [IO.Path]::GetDirectoryName($dir)) {
    $item = Get-iAgentItem $dir
    if ($item -and (!$item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint))) {
      throw "卸载路径必须是实际目录：$dir"
    }
  }
  return $path
}
function Test-iAgentWithin([string]$parent, [string]$path) {
  return $path -eq $parent -or $path.StartsWith($parent + '\', [StringComparison]::OrdinalIgnoreCase)
}
function Remove-iAgentTree([string]$path) {
  $item = Get-iAgentItem $path
  if (!$item) { return }
  if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
    # Windows PowerShell's recursive Remove-Item can traverse a junction.
    if ($item.PSIsContainer) { [IO.Directory]::Delete($path) } else { [IO.File]::Delete($path) }
  } elseif ($item.PSIsContainer) {
    if (Get-iAgentItem (Join-Path $path '.git')) { throw "卸载路径包含 Git 项目：$path" }
    foreach ($child in $item.EnumerateFileSystemInfos()) { Remove-iAgentTree $child.FullName }
    [IO.Directory]::Delete($path)
  } else {
    if ($item.IsReadOnly) { $item.IsReadOnly = $false }
    [IO.File]::Delete($path)
  }
}
function Remove-iAgentFile([string]$path) {
  $item = Get-iAgentItem $path
  if (!$item) { return }
  if ($item.PSIsContainer) { throw "应为 Agent 文件：$path" }
  Remove-iAgentTree $path
}
function Remove-iAgentLoginStartup([string]$startup = [Environment]::GetFolderPath('Startup', 'DoNotVerify')) {
  if (!$startup) { $startup = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\Startup' }
  Remove-iAgentFile (Join-Path $startup 'iAgent.cmd')
}

$homeDir = Get-iAgentDirectory $env:USERPROFILE
$profileDir = Get-iAgentDirectory (Join-Path $homeDir '.iagent-browser')
$location = Join-Path $profileDir 'installation'
$base = Join-Path $env:LOCALAPPDATA 'iAgent'
$defaultData = Join-Path $env:APPDATA 'iAgent Browser'
$data = $defaultData
$record = Get-iAgentItem $location
if ($record) {
  if ($record.PSIsContainer -or ($record.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    throw '本机 Agent 的安装位置记录无效。'
  }
  $recordText = [IO.File]::ReadAllText($location)
  $lines = $recordText.TrimEnd([char]10).Split([char]10)
  $lines = @($lines | ForEach-Object { $_.TrimEnd([char]13) })
  if ($lines.Length -ne 2) { throw '本机 Agent 的安装位置记录无效。' }
  $base, $data = $lines
}
$base = Get-iAgentDirectory $base
$data = Get-iAgentDirectory $data
if ((Test-iAgentWithin $base $profileDir) -or (Test-iAgentWithin $data $profileDir) -or
    (Test-iAgentWithin $base $data) -or (Test-iAgentWithin $data $base)) {
  throw 'Agent 安装目录和数据目录必须各自独立，且不能包含用户主目录或安装记录。'
}
foreach ($dir in @($base, $data)) {
  if (Get-iAgentItem (Join-Path $dir '.git')) { throw "卸载路径包含 Git 项目：$dir" }
}
$dataItem = Get-iAgentItem $data
if ($Purge -and $dataItem -and $data -ne $defaultData) {
  $key = Get-iAgentItem (Join-Path $data 'device.key')
  if (!$record -or !$key -or $key.PSIsContainer -or ($key.Attributes -band [IO.FileAttributes]::ReparsePoint) -or $key.Length -ne 32) {
    throw "无法确认是 Agent 数据目录：$data"
  }
  foreach ($entry in $dataItem.EnumerateFileSystemInfos()) {
    if ($entry.Name -in @('device.key', 'device.json', 'device.lock', 'agent-control', 'sessions', 'paseo', 'workspaces', 'pairing', 'history')) { continue }
    if ($entry.Name -like '.iagent-*' -and !($entry.Attributes -band ([IO.FileAttributes]::Directory -bor [IO.FileAttributes]::ReparsePoint))) { continue }
    throw "Agent 数据目录包含其他文件：$($entry.FullName)"
  }
}

function Invoke-iAgentNativeUninstall {
  $pointer = Get-iAgentItem (Join-Path $base 'current.json')
  if (!$pointer -or $pointer.PSIsContainer -or ($pointer.Attributes -band [IO.FileAttributes]::ReparsePoint)) { return $false }
  try {
    $current = [IO.File]::ReadAllText($pointer.FullName) | ConvertFrom-Json
    $release = Get-iAgentDirectory $current.path
  } catch { return $false }
  if ([IO.Path]::GetDirectoryName($release) -ne (Join-Path $base 'releases')) { return $false }
  $agent = Get-iAgentItem (Join-Path $release 'agent.exe')
  if (!$agent -or $agent.PSIsContainer -or ($agent.Attributes -band [IO.FileAttributes]::ReparsePoint)) { return $false }

  $tempRoot = Get-iAgentDirectory ([IO.Path]::GetTempPath())
  if ((Test-iAgentWithin $base $tempRoot) -or (Test-iAgentWithin $data $tempRoot)) {
    throw "临时目录必须位于 Agent 安装和数据目录之外：$tempRoot"
  }
  $temp = Join-Path $tempRoot ('iagent-uninstall-' + [Guid]::NewGuid().ToString('N'))
  [void][IO.Directory]::CreateDirectory($temp)
  try {
    $exe = Join-Path $temp 'uninstall-agent.exe'
    [IO.File]::Copy($agent.FullName, $exe)
    $oldPreference = $ErrorActionPreference
    try {
      $ErrorActionPreference = 'Continue'
      $helpText = & $exe uninstall -h 2>&1 | Out-String
      $supported = $LASTEXITCODE -eq 0 -and $helpText -match '(?s)-install-root.*-purge'
    } catch { $supported = $false }
    finally { $ErrorActionPreference = $oldPreference }
    if (!$supported) { return $false }
    $options = @('uninstall', '-install-root', $base)
    if ($Purge) { $options += '-purge' }
    & $exe @options | ForEach-Object { Write-Host $_ }
    if ($LASTEXITCODE -ne 0) { throw 'Agent 卸载失败。' }
    return $true
  } finally {
    [IO.Directory]::Delete($temp, $true)
  }
}

$originalEncoding = [Console]::OutputEncoding
try {
  [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
  if (Invoke-iAgentNativeUninstall) { return }
} finally { [Console]::OutputEncoding = $originalEncoding }

function Enter-iAgentLock([int]$port, [int]$seconds) {
  # Match the kernel object used by the installer and the local Agent.
  $deadline = [DateTime]::UtcNow.AddSeconds($seconds)
  do {
    $created = $false
    $mutex = $null
    try { $mutex = [Threading.Mutex]::new($false, "Global\iAgentBrowser-127.0.0.1-$port", [ref]$created) }
    catch [UnauthorizedAccessException] { }
    if ($created) { return $mutex }
    if ($mutex) { $mutex.Dispose() }
    Start-Sleep -Milliseconds 100
  } while ([DateTime]::UtcNow -lt $deadline)
  throw '另一项 Agent 安装、卸载或启动仍在进行，请稍后重试。'
}
function Get-iAgentProcesses {
  if (!(Get-Process -Name agent -ErrorAction SilentlyContinue)) { return }
  foreach ($process in Get-CimInstance -ClassName Win32_Process -Filter "Name='agent.exe'") {
    if (!$process.ExecutablePath -or $process.ProcessId -le 1) { continue }
    $release = [IO.Path]::GetDirectoryName($process.ExecutablePath)
    if ([IO.Path]::GetDirectoryName($release) -ne (Join-Path $base 'releases')) { continue }
    if ($process.CommandLine -notmatch '^(?:"[^"]+"|\S+)\s+agent\s+-runtime\s+(?:"([^"]+)"|(\S+))(?:\s+-data\s+(?:"([^"]+)"|(\S+)))?$') { continue }
    $runtime = $Matches[1] + $Matches[2]
    $processData = $Matches[3] + $Matches[4]
    if (($runtime -eq (Join-Path $release 'runtime\pi.mjs') -or $runtime -eq (Join-Path $release 'runtime\paseo.mjs')) -and
        (!$processData -or $processData -eq $data)) { $process.ProcessId }
  }
}
function Test-iAgentControl([string]$method, [string]$endpoint, [int]$status) {
  try {
    $file = Get-iAgentItem (Join-Path $data 'device.json')
    $secret = Get-iAgentItem (Join-Path $data 'agent-control')
    foreach ($item in @($file, $secret)) {
      if (!$item -or $item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { return $false }
    }
    $binding = [IO.File]::ReadAllText($file.FullName) | ConvertFrom-Json
    $settings = $binding.connection | ConvertFrom-Json
    $token = [IO.File]::ReadAllText($secret.FullName)
    if ($token -cnotmatch '^[a-zA-Z0-9_-]{43}\z' -or [int]$settings.port -lt 1 -or [int]$settings.port -gt 65535) { return $false }
    $request = [Net.HttpWebRequest][Net.WebRequest]::Create("http://127.0.0.1:$($settings.port)/_iagent/$endpoint")
    $request.Proxy = $null
    $request.Timeout = 2000
    $request.AllowAutoRedirect = $false
    $request.Method = $method
    if ($method -eq 'POST') { $request.ContentLength = 0 }
    $request.Headers['Authorization'] = 'Bearer ' + $token
    $response = $request.GetResponse()
    try { return [int]$response.StatusCode -eq $status } finally { $response.Dispose() }
  } catch { return $false }
}
function Assert-iAgentNoActiveStage($entries) {
  foreach ($entry in $entries) {
    if (($entry.Attributes -band [IO.FileAttributes]::Directory) -and $entry.Name -match '^(?:\.stage-|\.install\.)([0-9]+)-') {
      $ownerPID = 0
      if ([int]::TryParse($Matches[1], [ref]$ownerPID) -and $ownerPID -gt 0 -and
          (Get-Process -Id $ownerPID -ErrorAction SilentlyContinue)) {
        throw '另一项 Agent 安装仍在进行，请稍后重试。'
      }
    }
  }
}

$installLock = Enter-iAgentLock 17892 100
try {
  $latest = Get-iAgentItem $location
  if (([bool]$record -ne [bool]$latest) -or ($latest -and
      ($latest.PSIsContainer -or ($latest.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
       [IO.File]::ReadAllText($location) -cne $recordText))) {
    throw 'Agent 安装位置已变化，请重新执行卸载命令。'
  }
  $baseItem = Get-iAgentItem $base
  if ($baseItem) { Assert-iAgentNoActiveStage @($baseItem.EnumerateFileSystemInfos()) }
  $processIDs = @(Get-iAgentProcesses)
  if (!$processIDs -and (Test-iAgentControl GET instance 200)) {
    throw '当前 Agent 由另一启动方式管理，请先退出该实例。'
  }
  if ($processIDs -and !(Test-iAgentControl POST stop 204)) {
    foreach ($agentPID in @(Get-iAgentProcesses)) {
      & (Join-Path $env:SystemRoot 'System32\taskkill.exe') /PID $agentPID /T /F | Out-Null
    }
  }
  if ($processIDs) { Wait-Process -Id $processIDs -Timeout 15 -ErrorAction SilentlyContinue }
  if (@(Get-iAgentProcesses).Length -or (Test-iAgentControl GET instance 200)) {
    throw 'Agent 未完全退出，请稍后重试。'
  }
  $instanceLock = Enter-iAgentLock 17891 3
  try {
    Remove-iAgentLoginStartup
    if ($baseItem) {
      $entries = @($baseItem.EnumerateFileSystemInfos())
      Assert-iAgentNoActiveStage $entries
      foreach ($entry in $entries) {
        if ($entry.Name -match '^(releases|\.install-lock|node-.*|\.install\..*|\.stage-.*)$') {
          Remove-iAgentTree $entry.FullName
        } elseif ($entry.Name -in @('start', 'start.cmd', 'start.ps1', 'current', 'current.json', 'agent.pid', 'agent.log')) {
          Remove-iAgentFile $entry.FullName
        }
      }
      if (!($baseItem.EnumerateFileSystemInfos() | Select-Object -First 1)) {
        try { [IO.Directory]::Delete($base) } catch [IO.IOException], [UnauthorizedAccessException] { }
      }
    }
    if ($Purge) {
      Remove-iAgentTree $data
    } else {
      Remove-iAgentFile (Join-Path $data 'agent-control')
      Remove-iAgentFile (Join-Path $data 'device.lock')
    }
    Remove-iAgentFile $location
  } finally { $instanceLock.Dispose() }
} finally { $installLock.Dispose() }

Write-Host 'Agent 已卸载。'
if ($Purge) { Write-Host "已删除本机绑定和会话数据：$data" }
else { Write-Host "已保留本机绑定和会话数据：$data" }
