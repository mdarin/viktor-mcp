# Registers viktor syncd as a scheduled task that runs at user logon -
# the Windows equivalent of the macOS launchd agent (card #939).
# Keep this file ASCII: PS 5.1 reads BOM-less scripts as ANSI, and UTF-8
# em-dashes decode to smart quotes, which PowerShell treats as string
# delimiters - the script stops parsing.
#
# Usage (PowerShell, any working directory):
#   powershell -ExecutionPolicy Bypass -File deploy\windows\install-syncd.ps1 `
#     -BinaryPath "$env:USERPROFILE\viktor-mcp\viktor.exe" `
#     -WorkingDirectory "C:\Users\User"
#
# Config: VIKUNJA_CONFIG or %AppData%\viktor\config.json; a .env in
# -WorkingDirectory (if present) overrides via environment.
# -WorkingDirectory is ALSO the memory file-scan root (GitRepo fallback =
# cwd), and the full-sync ghost cleanup deletes file chunks outside it -
# choose the scope deliberately (narrowing drops the existing file index).
# Logs: %USERPROFILE%\viktor-syncd.log (stdout+stderr, appended).
param(
    [Parameter(Mandatory = $true)][string]$BinaryPath,
    [Parameter(Mandatory = $false)][string]$WorkingDirectory = (Get-Location).Path,
    [string]$Interval = "15m",
    [string]$FullInterval = "24h",
    [int]$StartupDelaySeconds = 60
)

$ErrorActionPreference = "Stop"

if (-not (Test-Path $BinaryPath)) {
    throw "binary not found: $BinaryPath (build with: go build -o viktor.exe ./cmd/viktor)"
}
$defaultCfg = Join-Path $env:AppData "viktor\config.json"
if (-not (Test-Path (Join-Path $WorkingDirectory ".env")) -and -not (Test-Path $defaultCfg)) {
    Write-Warning "no .env in $WorkingDirectory and no $defaultCfg - syncd will run with both indexes disabled"
}

# cmd.exe wrapper captures stdout+stderr into a log file; a plain
# scheduled task discards console output. The whole /c payload is wrapped
# in an extra outer quote pair: cmd strips the first and last quote when
# special chars (>>, &) are present, so without the wrapper the inner
# quotes around the exe and the log path get mangled (observed: task exit
# 1, no log file created).
$action = New-ScheduledTaskAction -Execute "cmd.exe" `
    -Argument "/c `"`"$BinaryPath`" syncd -interval $Interval -full-interval $FullInterval >> `"$env:USERPROFILE\viktor-syncd.log`" 2>&1`"" `
    -WorkingDirectory $WorkingDirectory
$trigger = New-ScheduledTaskTrigger -AtLogOn
# Delay the logon start: the first tick is a FULL rescan and needs the
# cluster tunnel (warp-bridge service) up; at early logon it may still be
# establishing. Ticks never fail the loop, but a clean first sync is nicer.
if ($StartupDelaySeconds -gt 0) {
    $trigger.Delay = "PT${StartupDelaySeconds}S"
}
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -StartWhenAvailable

Register-ScheduledTask -TaskName "viktor-syncd" `
    -Action $action -Trigger $trigger -Settings $settings `
    -Description "viktor memory+history sync daemon (launchd-equivalent, card #939)" `
    -Force | Out-Null

Start-ScheduledTask -TaskName "viktor-syncd"
Start-Sleep -Seconds 3
$info = Get-ScheduledTaskInfo -TaskName "viktor-syncd"
Write-Host "task 'viktor-syncd' registered; state: $($info.State)"
Write-Host "log: $env:USERPROFILE\viktor-syncd.log"
Write-Host "remove with: Unregister-ScheduledTask -TaskName 'viktor-syncd' -Confirm:`$false"
