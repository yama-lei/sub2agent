# sub2agent client installer for Windows, served by a sub2agentd.
#
#   irm __SUB2AGENT_BASE__/install.ps1 | iex
#   $env:SUB2AGENT_TOKEN='sub_k_...'; irm __SUB2AGENT_BASE__/install.ps1 | iex
#
# Puts sub2agent.exe (and a sub.exe copy) in
# %LOCALAPPDATA%\Programs\sub2agent, or in $env:SUB2AGENT_INSTALL_DIR, and
# adds it to your user PATH. With SUB2AGENT_TOKEN set it also points the
# client at this server with that key; SUB2AGENT_AGENT sets the default
# agent. The binary is checked against this server's SHA256SUMS.
& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

  $Base = '__SUB2AGENT_BASE__'
  $Dir = $env:SUB2AGENT_INSTALL_DIR
  if (-not $Dir) { $Dir = Join-Path $env:LOCALAPPDATA 'Programs\sub2agent' }

  $cpu = $env:PROCESSOR_ARCHITEW6432
  if (-not $cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
  switch ($cpu) {
    'AMD64' { $arch = 'amd64' }
    'ARM64' { $arch = 'arm64' }
    default { throw "sub2agent install: no client is built for $cpu" }
  }
  $name = "sub2agent-windows-$arch.exe"

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid().ToString() + '.exe')
  try {
    Write-Host "Downloading $name from $Base"
    Invoke-WebRequest -UseBasicParsing -Uri "$Base/download/$name" -OutFile $tmp
    $sums = (Invoke-WebRequest -UseBasicParsing -Uri "$Base/download/SHA256SUMS").Content
    if ($sums -is [byte[]]) { $sums = [Text.Encoding]::UTF8.GetString($sums) }
    $want = $null
    foreach ($line in ($sums -split "`r?`n")) {
      $f = $line.Trim() -split '\s+'
      if ($f.Count -eq 2 -and $f[1].TrimStart('*') -eq $name) { $want = $f[0].ToLower() }
    }
    if (-not $want) { throw "sub2agent install: $name is not in SHA256SUMS" }
    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $tmp).Hash.ToLower()
    if ($want -ne $got) { throw "sub2agent install: checksum mismatch for $name (want $want, got $got)" }

    New-Item -ItemType Directory -Force -Path $Dir | Out-Null
    $exe = Join-Path $Dir 'sub2agent.exe'
    Move-Item -Force -LiteralPath $tmp -Destination $exe
    Copy-Item -Force -LiteralPath $exe -Destination (Join-Path $Dir 'sub.exe')
  } finally {
    if (Test-Path -LiteralPath $tmp) { Remove-Item -Force -LiteralPath $tmp }
  }
  Write-Host "Installed $exe (and sub.exe)"

  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (-not $userPath) { $userPath = '' }
  if (-not (($userPath -split ';') -contains $Dir)) {
    [Environment]::SetEnvironmentVariable('Path', (($userPath.TrimEnd(';') + ';' + $Dir).TrimStart(';')), 'User')
    Write-Host "Added $Dir to your user PATH (new terminals pick it up)"
  }
  if (-not (($env:Path -split ';') -contains $Dir)) { $env:Path = $env:Path.TrimEnd(';') + ';' + $Dir }

  if ($env:SUB2AGENT_TOKEN) {
    if ($env:SUB2AGENT_AGENT) { & $exe init --server $Base --agent $env:SUB2AGENT_AGENT }
    else { & $exe init --server $Base }
    if ($LASTEXITCODE -ne 0) { throw 'sub2agent install: sub2agent init failed' }
  } else {
    Write-Host "Next: sub login, and paste the login string from $Base"
  }
  Write-Host 'Run: sub claude'
}
