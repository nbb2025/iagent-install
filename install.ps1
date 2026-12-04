param([Parameter(Mandatory=$true)][string]$Site, [string]$BindKey, [string]$Pin, [switch]$Update, [switch]$ControlPlane)
$ErrorActionPreference = 'Stop'
if (-not $Update -and -not $BindKey) { throw 'Copy the complete installation command from your workbench.' }
$arch = $env:PROCESSOR_ARCHITECTURE
if ($env:PROCESSOR_ARCHITEW6432) { $arch = $env:PROCESSOR_ARCHITEW6432 }
switch ($arch.ToUpperInvariant()) {
  'AMD64' { $arch = 'amd64'; $nodeArch = 'x64'; $nodeSha = 'ba4e6d110e8c1592a1ecd390f6b05f3da124b13871a5be62b341a07a853c6c32' }
  'ARM64' { $arch = 'arm64'; $nodeArch = 'arm64'; $nodeSha = 'dff59da18b6ffe1bf1ca99e1d2af4906080c481740619f5b5098c0fca28bd9b7' }
  default { throw 'This installer requires Windows x64 or ARM64.' }
}
$base = Join-Path $env:LOCALAPPDATA 'iAgent'
$location = Join-Path $env:USERPROFILE '.iagent-browser\installation'
if (Test-Path -LiteralPath $location) { $base = [IO.File]::ReadAllLines($location)[0] }
if (-not [IO.Path]::IsPathRooted($base)) { throw 'Agent installation path must be absolute.' }
$releases = Join-Path $base 'releases'
[void][IO.Directory]::CreateDirectory($releases)
$tmp = Join-Path $base ('.stage-' + $PID + '-' + [Guid]::NewGuid().ToString('N').Substring(0,10))
[void][IO.Directory]::CreateDirectory($tmp)
function Invoke-CheckedNative([scriptblock]$command, [string]$failure) {
  # Windows PowerShell 5.1 can treat redirected native stderr as a PowerShell error.
  $ErrorActionPreference = 'Continue'
  $PSNativeCommandUseErrorActionPreference = $false
  # A command that fails to start may leave the previous exit code intact.
  $global:LASTEXITCODE = 1
  & $command
  if ($global:LASTEXITCODE -ne 0) { throw $failure }
}
function Download($url, $dest, $label, [switch]$Workbench, [switch]$FollowRedirect) {
  Write-Host "  Downloading $label"
  $options = @('-fsS', '--retry', '2')
  if (-not [Console]::IsErrorRedirected -and [Environment]::UserInteractive) {
    $options = @('-fS', '--progress-bar', '--retry', '2')
  }
  if ($FollowRedirect) { $options += '-L' }
  if ($Workbench -and $Pin) { $options += @('-k', '--pinnedpubkey', $Pin) }
  Invoke-CheckedNative { & curl.exe @options $url -o $dest } "Download failed: $label"
}
$cnbBase = if ($env:IAGENT_CNB_BASE) { $env:IAGENT_CNB_BASE } else { 'https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download' }
$siteUri = [Uri]$Site
$isProduction = $siteUri.IsAbsoluteUri -and $siteUri.Scheme -eq 'https' -and -not $siteUri.UserInfo -and $siteUri.DnsSafeHost -eq 'ai.iagent.dev'
$useCNB = -not $Pin -and $env:IAGENT_INSTALL_SOURCE -cne 'site' -and
  ($isProduction -or $env:IAGENT_INSTALL_SOURCE -ceq 'cnb' -or $env:IAGENT_CNB_BASE)
function FetchFile($file, $dest) {
  Download "$Site/install/$file" $dest $file -Workbench
}
function FetchAsset($file, $dest, $sha) {
  if ($useCNB) {
    Download "$($cnbBase.TrimEnd('/'))/$file" $dest $file -FollowRedirect
    Verify $dest $sha
    return
  }
  FetchFile $file $dest
}
function Verify($file, $sha) {
  if (-not $sha -or (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $sha) { throw 'Package checksum mismatch.' }
}
function Test-NodeVersion($path) {
  if (-not $path -or -not [IO.File]::Exists($path)) { return $false }
  try {
    Invoke-CheckedNative {
      & $path -e 'const [m,n]=process.versions.node.split(String.fromCharCode(46)).map(Number);process.exit(m>22||(m===22&&n>=19)?0:1)' 2>$null | Out-Null
    } 'iAgent requires Node.js 22.19.0 or later.'
    return $true
  } catch {
    return $false
  }
}
function Get-FastestNodeMirror([string[]]$urls) {
  $probes = [Collections.Generic.List[object]]::new()
  $timer = [Diagnostics.Stopwatch]::StartNew()
  try {
    $curl = (Get-Command curl.exe -CommandType Application | Select-Object -First 1).Source
    foreach ($url in $urls) {
      $process = [Diagnostics.Process]::new()
      $probes.Add(@{ Url = $url; Process = $process })
      try {
        $process.StartInfo.FileName = $curl
        $process.StartInfo.Arguments = "-fsI -L --connect-timeout 2 --max-time 3 -o NUL `"$url`""
        $process.StartInfo.UseShellExecute = $false
        $process.StartInfo.CreateNoWindow = $true
        $process.StartInfo.RedirectStandardOutput = $true
        $process.StartInfo.RedirectStandardError = $true
        if ($process.Start()) {
          [void]$process.StandardOutput.BaseStream.CopyToAsync([IO.Stream]::Null)
          [void]$process.StandardError.BaseStream.CopyToAsync([IO.Stream]::Null)
        }
      } catch { }
    }
    while ($timer.ElapsedMilliseconds -lt 3200) {
      $running = $false
      $winner = $null
      $firstExit = [DateTime]::MaxValue
      foreach ($probe in $probes) {
        try {
          if (-not $probe.Process.HasExited) {
            $running = $true
          } elseif ($probe.Process.ExitCode -eq 0 -and $probe.Process.ExitTime -lt $firstExit) {
            $winner = $probe.Url
            $firstExit = $probe.Process.ExitTime
          }
        } catch { }
      }
      if ($winner) { return $winner }
      if (-not $running) { break }
      Start-Sleep -Milliseconds 25
    }
  } catch { } finally {
    foreach ($probe in $probes) {
      try { if (-not $probe.Process.HasExited) { $probe.Process.Kill() } } catch { }
      try { $probe.Process.Dispose() } catch { }
    }
  }
}
function StageRuntime($part, $sha) {
  $stageArgs = @('setup', '-install-root', $base, '-staging-dir', $tmp, '-stage-runtime', $part, '-runtime-sha', $sha)
  Invoke-CheckedNative { & $installer @stageArgs } "Could not prepare the iAgent runtime component: $part"
  if (-not (Test-Path -LiteralPath (Join-Path $stage ".$part.sha256"))) {
    $archive = "runtime-$part.tar.gz"
    $path = Join-Path $tmp $archive
    FetchAsset $archive $path $sha
    Invoke-CheckedNative { & $installer @stageArgs } "Could not unpack the iAgent runtime component: $part"
    Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
  }
}
function Set-iAgentLoginStartup([string]$startup = [Environment]::GetFolderPath('Startup')) {
  if (-not $startup) { $startup = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\Startup' }
  [void][IO.Directory]::CreateDirectory($startup)
  # A stable per-user entry reads the committed installation pointer at logon.
  # Paths never appear in command syntax, including profiles containing %, &, or Unicode.
  $script = @'
@echo off
start "" /min "%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -WindowStyle Hidden -Command "$root = [IO.File]::ReadAllLines([IO.Path]::Combine($env:USERPROFILE,'.iagent-browser','installation'))[0]; $env:IAGENT_START_DIR = $root; & ([scriptblock]::Create([IO.File]::ReadAllText([IO.Path]::Combine($root,'start.ps1'))))"
'@
  $dest = Join-Path $startup 'iAgent.cmd'
  $source = $script.Replace("`r`n", "`n").Replace("`n", "`r`n") + "`r`n"
  if ([IO.File]::Exists($dest) -and [IO.File]::ReadAllText($dest) -ceq $source) { return }
  $stage = Join-Path $startup ('.iagent-' + [Guid]::NewGuid().ToString('N') + '.tmp')
  try {
    [IO.File]::WriteAllText($stage, $source, [Text.Encoding]::ASCII)
    try { [IO.File]::Move($stage, $dest) } catch [IO.IOException] {
      if (-not [IO.File]::Exists($dest)) { throw }
      [IO.File]::Replace($stage, $dest, [NullString]::Value)
    }
  } finally {
    if ([IO.File]::Exists($stage)) { [IO.File]::Delete($stage) }
  }
}
$originalEncoding = [Console]::OutputEncoding
$originalInputEncoding = $OutputEncoding
try {
  [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
  $OutputEncoding = [Console]::OutputEncoding
  Write-Host '[1/6] Fetching the release manifest'
  $caArgs = @()
  if ($Pin) {
    $ca = Join-Path $tmp 'workbench.pem'
    FetchFile 'workbench.pem' $ca
    $caArgs = @('-ca', $ca)
  }
  $manifest = Join-Path $tmp 'sha256.txt'
  if ($ControlPlane) {
    Download "$Site/site-api/coding/sha256.txt" $manifest 'sha256.txt' -Workbench
  } else {
    FetchFile 'sha256.txt' $manifest
  }
  $hashes = @{}
  foreach ($line in [IO.File]::ReadAllLines($manifest)) { if ($line -match '^([a-fA-F0-9]{64})\s+([\w.-]+)$') { $hashes[$matches[2]] = $matches[1].ToLowerInvariant() } }
  $binary = "agent-windows-$arch.exe"
  $agentHash = $hashes[$binary]; $runtimeHash = $hashes['pi-runtime.tar.gz']
  $codeHash = $hashes['runtime-code.tar.gz']; $depsHash = $hashes['runtime-deps.tar.gz']
  $split = $codeHash -and $depsHash
  if ($split -and -not $runtimeHash) {
    $digests = Join-Path $tmp 'runtime-digests'
    [IO.File]::WriteAllText($digests, "$codeHash $depsHash", [Text.Encoding]::ASCII)
    $runtimeHash = (Get-FileHash -LiteralPath $digests -Algorithm SHA256).Hash.ToLowerInvariant()
  }
  if (-not $agentHash -or -not $runtimeHash) { throw 'Missing Windows hashes in the release manifest.' }
  $computerAsset = "computer-windows-$arch.exe"
  $computerHash = $hashes[$computerAsset]
  $releaseRuntimeHash = $runtimeHash
  if ($computerHash) {
    $digests = Join-Path $tmp 'release-digests'
    [IO.File]::WriteAllText($digests, "$runtimeHash $computerHash", [Text.Encoding]::ASCII)
    $releaseRuntimeHash = (Get-FileHash -LiteralPath $digests -Algorithm SHA256).Hash.ToLowerInvariant()
  }
  $release = Join-Path $releases ($agentHash.Substring(0,16) + '-' + $releaseRuntimeHash.Substring(0,16))
  $installer = Join-Path $release 'agent.exe'
  $staging = @()
  Write-Host '[2/6] Preparing the iAgent executable'
  if (-not (Test-Path -LiteralPath $release)) {
    $installer = Join-Path $tmp 'agent.exe'
    $currentAgent = $null
    $currentComputer = $null
    $pointer = Join-Path $base 'current.json'
    if ([IO.File]::Exists($pointer)) {
      try {
        $current = [IO.File]::ReadAllText($pointer) | ConvertFrom-Json
        $currentAgent = Join-Path $current.path 'agent.exe'
        $currentComputer = Join-Path $current.path 'iagent-computer.exe'
      } catch { }
    }
    if ($split -and $currentAgent -and [IO.File]::Exists($currentAgent) -and (Get-FileHash -LiteralPath $currentAgent -Algorithm SHA256).Hash -eq $agentHash) {
      Write-Host '  Reusing the verified local iAgent executable'
      Copy-Item -LiteralPath $currentAgent -Destination $installer
      Verify $installer $agentHash
    } else {
      FetchAsset $binary $installer $agentHash; Verify $installer $agentHash
    }
    # Use the setup lock and running Agent check before removing older releases.
    try {
      Invoke-CheckedNative { & $installer setup -install-root $base -prune *> $null } 'Could not prune older releases.'
    } catch { }
    $staging = @('-staging-dir', $tmp)
    $stage = Join-Path $tmp 'release'
    [void][IO.Directory]::CreateDirectory($stage)
    Copy-Item -LiteralPath $installer -Destination (Join-Path $stage 'agent.exe')
    Write-Host '[3/6] Preparing runtime components'
    if ($split) {
      StageRuntime 'code' $codeHash
      StageRuntime 'deps' $depsHash
    } else {
      $tgz = Join-Path $tmp 'pi.tgz'
      FetchAsset 'pi-runtime.tar.gz' $tgz $runtimeHash; Verify $tgz $runtimeHash
      Write-Host '  Extracting pi-runtime.tar.gz'
      Invoke-CheckedNative { & tar.exe -xzf $tgz -C $stage } 'Could not unpack the iAgent runtime.'
      Remove-Item -LiteralPath $tgz -Force -ErrorAction SilentlyContinue
    }
    if ($computerHash) {
      $computer = Join-Path $stage 'iagent-computer.exe'
      if ($currentComputer -and [IO.File]::Exists($currentComputer) -and (Get-FileHash -LiteralPath $currentComputer -Algorithm SHA256).Hash -eq $computerHash) {
        Copy-Item -LiteralPath $currentComputer -Destination $computer
      } else {
        FetchAsset $computerAsset $computer $computerHash
      }
      Verify $computer $computerHash
    }
  } else {
    Write-Host '  Reusing the installed iAgent executable'
    Write-Host '[3/6] Reusing the installed runtime components'
  }
  Write-Host '[4/6] Checking Node.js'
  $nodeDir = Join-Path $base "node-v24.21.0-$nodeArch"
  $portable = Join-Path $nodeDir 'node.exe'
  $node = $portable
  $suitable = Test-NodeVersion $portable
  if (-not $suitable) {
    $node = (Get-Command node.exe -CommandType Application -ErrorAction SilentlyContinue).Source
    $suitable = Test-NodeVersion $node
  }
  if (-not $suitable) {
    $download = Join-Path $tmp 'node.exe'
    $nodeMirrors = @(
      "https://mirrors.cloud.tencent.com/nodejs-release/v24.21.0/win-$nodeArch/node.exe",
      "https://cdn.npmmirror.com/binaries/node/v24.21.0/win-$nodeArch/node.exe",
      "https://nodejs.org/dist/v24.21.0/win-$nodeArch/node.exe"
    )
    $nodeWinner = Get-FastestNodeMirror $nodeMirrors
    if ($nodeWinner) { $nodeMirrors = @($nodeWinner) + @($nodeMirrors | Where-Object { $_ -ne $nodeWinner }) }
    $nodeOk = $false
    foreach ($nodeUrl in $nodeMirrors) {
      try {
        Download $nodeUrl $download 'portable Node.js' -FollowRedirect
        if ((Get-FileHash -LiteralPath $download -Algorithm SHA256).Hash -eq $nodeSha) {
          $nodeOk = $true
          break
        }
      } catch { }
      Remove-Item -LiteralPath $download -Force -ErrorAction SilentlyContinue
    }
    if (-not $nodeOk) { throw 'Package checksum mismatch.' }
    Write-Host '  Installing portable Node.js'
    if (-not (Test-NodeVersion $portable)) {
      if (Test-Path -LiteralPath $nodeDir) {
        Remove-Item -LiteralPath $nodeDir -Recurse -Force
      }
      [void][IO.Directory]::CreateDirectory($nodeDir)
      try { [IO.File]::Move($download,$portable) } catch {
        if (-not (Test-NodeVersion $portable)) { throw }
      }
    }
    Verify $portable $nodeSha
    if (-not (Test-NodeVersion $portable)) { throw 'iAgent requires Node.js 22.19.0 or later.' }
    $node = $portable
  } else {
    Write-Host '  Using the available Node.js executable'
  }
  $opts = @('setup','-install-root',$base,'-release',$release,'-node',$node,'-web',$Site) + $staging + $caArgs
  if ($Update) { $opts += '-update' }
  if ($ControlPlane) { $opts += '-control-plane' }
  # Setup publishes the staging directory, starts the Agent and prunes after committing current.json.
  Write-Host '[5/6] Verifying the release, binding the device, and starting iAgent'
  Invoke-CheckedNative { $BindKey | & $installer @opts } 'Agent installation or update failed.'
  Write-Host '[6/6] Configuring iAgent to start at sign-in'
  Set-iAgentLoginStartup
  Write-Host 'iAgent will start automatically when this user signs in.'
  Write-Host 'iAgent setup complete.'
} finally {
  [Console]::OutputEncoding = $originalEncoding
  $OutputEncoding = $originalInputEncoding
  try { [IO.Directory]::Delete($tmp,$true) } catch { }
}
