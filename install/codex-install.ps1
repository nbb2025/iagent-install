param(
  [Parameter(Mandatory=$true)][Alias('Server')][string]$Site,
  [string]$Workspace = (Get-Location).Path,
  [string]$Data = (Join-Path $env:APPDATA 'iAgent Codex'),
  [switch]$ControlPlane,
  [string]$BindKey = '',
  [switch]$Update,
  # Accept pipeline records so PowerShell makes them available through $input.
  [Parameter(ValueFromPipeline=$true, DontShow=$true)][string]$PipelineKey
)
$ErrorActionPreference = 'Stop'
$Server = $Site.TrimEnd('/')
$cnbBase = if ($env:IAGENT_CNB_BASE) { $env:IAGENT_CNB_BASE.TrimEnd('/') } else { 'https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download' }
function Test-ProjectWorkspace([string]$Path) {
  if ([string]::IsNullOrWhiteSpace($Path)) { return $false }
  $absolute = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Path)
  $root = [IO.Path]::GetPathRoot($absolute)
  $separators = [char[]]@('\', '/')
  $directory = $absolute.TrimEnd($separators)
  return $directory -ne ([string]$env:USERPROFILE).TrimEnd($separators) -and $directory -ne $root.TrimEnd($separators)
}
if (-not (Test-ProjectWorkspace $Workspace)) {
  $workspaceError = 'Please cd into your project directory (not your user profile or a drive root) and re-run this command, or pass -Workspace.'
  if (-not [Environment]::UserInteractive -or [Console]::IsInputRedirected) { throw $workspaceError }
  try { $Workspace = Read-Host 'Enter project workspace directory for Codex' }
  catch { throw $workspaceError }
  if (-not (Test-ProjectWorkspace $Workspace)) { throw $workspaceError }
}
$architecture = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch ($architecture.ToUpperInvariant()) {
  'AMD64' { $arch = 'amd64' }
  'ARM64' { $arch = 'arm64' }
  default { throw 'The Codex installer requires Windows x64 or ARM64.' }
}
$cache = Join-Path $env:LOCALAPPDATA 'iAgent\codex-cache'
[void][IO.Directory]::CreateDirectory($cache)
$stage = Join-Path $cache ('.install-' + [Guid]::NewGuid().ToString('N'))
[void][IO.Directory]::CreateDirectory($stage)
try {
  $asset = "agent-windows-$arch.exe"
  $manifest = Join-Path $stage 'sha256.txt'
  & curl.exe -fsS "$Server/site-api/coding/sha256.txt" -o $manifest
  if ($LASTEXITCODE -ne 0) { throw 'Could not download the workbench release manifest.' }
  $entries = @(Get-Content -LiteralPath $manifest | Where-Object { $_ -match ('^[0-9a-f]{64}\s+' + [regex]::Escape($asset) + '$') })
  if ($entries.Count -ne 1) { throw 'The workbench release manifest has no valid Codex device binary.' }
  $checksum = $entries[0].Substring(0,64)
  $binary = Join-Path $cache "$checksum.exe"
  if (-not (Test-Path -LiteralPath $binary) -or (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash -ne $checksum) {
    $stagedBinary = Join-Path $stage 'agent.exe'
    $releaseRoot = Join-Path $env:LOCALAPPDATA 'iAgent'
    $installation = Join-Path $env:USERPROFILE '.iagent-browser\installation'
    if (Test-Path -LiteralPath $installation) { $releaseRoot = [IO.File]::ReadAllLines($installation)[0] }
    $pointer = Join-Path $releaseRoot 'current'
    if (Test-Path -LiteralPath $pointer) {
      $current = Join-Path ([IO.File]::ReadAllLines($pointer)[0]) 'agent.exe'
      if ((Test-Path -LiteralPath $current) -and (Get-FileHash -LiteralPath $current -Algorithm SHA256).Hash -eq $checksum) {
        Copy-Item -LiteralPath $current -Destination $stagedBinary
      }
    }
    if (-not (Test-Path -LiteralPath $stagedBinary)) {
      if (-not $ControlPlane) {
        & curl.exe -fsS "$Server/install/$asset" -o $stagedBinary
      }
      if ($ControlPlane -or $LASTEXITCODE -ne 0 -or (Get-FileHash -LiteralPath $stagedBinary -Algorithm SHA256).Hash -ne $checksum) {
        & curl.exe -fsSL "$cnbBase/$asset" -o $stagedBinary
        if ($LASTEXITCODE -ne 0) { throw 'Could not download the Codex device binary.' }
      }
    }
    if ((Get-FileHash -LiteralPath $stagedBinary -Algorithm SHA256).Hash -ne $checksum) {
      throw 'Codex device binary checksum mismatch.'
    }
    if (Test-Path -LiteralPath $binary) {
      [IO.File]::Replace($stagedBinary, $binary, $null)
    } else {
      try { [IO.File]::Move($stagedBinary, $binary) }
      catch [IO.IOException] {
        if ((Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash -ne $checksum) { throw }
      }
    }
  }

  if ($BindKey) {
    $key = $BindKey
    $BindKey = $null
  } else {
    $key = @($input) -join ''
    if (-not $key) {
      $secret = Read-Host 'Codex device key' -AsSecureString
      $handle = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
      try { $key = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($handle) }
      finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($handle); $secret.Dispose() }
    }
  }
  try {
    $key | & $binary codex enroll --data $Data --server $Server --workspace $Workspace --key-stdin
    if ($LASTEXITCODE -ne 0) { throw 'Codex enrollment failed.' }
  } finally { $key = $null }
  $absoluteData = [IO.Path]::GetFullPath($Data).TrimEnd('\')
  $arguments = @('codex', 'run', '--data', ('"' + $absoluteData + '"'))
  $process = Start-Process -FilePath $binary -ArgumentList $arguments -WindowStyle Hidden -PassThru -RedirectStandardOutput (Join-Path $absoluteData 'codex-device.log') -RedirectStandardError (Join-Path $absoluteData 'codex-device-error.log')
  for ($attempt = 0; $attempt -lt 20; $attempt++) {
    $status = & $binary codex status --data $Data
    if ($LASTEXITCODE -eq 0 -and ($status | ConvertFrom-Json).socket) { $status; return }
    if ($process.HasExited) { break }
    Start-Sleep -Seconds 1
  }
  throw "Codex device startup failed. See the logs in $absoluteData."
} finally {
  Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
}
