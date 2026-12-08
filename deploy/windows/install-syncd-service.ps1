# Registers viktor syncd as a Windows service: auto-start at boot
# (delayed, so the warp-bridge tunnel service comes up first), session 0,
# SCM restart on failure. Replaces the AtLogOn scheduled task.
# Keep this file ASCII (PS 5.1 reads BOM-less scripts as ANSI).
#
# MUST run elevated as the SAME user who owns the config/state (UAC
# consent of the installing user, not "run as different user"):
#   powershell -ExecutionPolicy Bypass -File deploy\windows\install-syncd-service.ps1 `
#     -BinaryPath C:\Users\User\viktor-mcp\viktor.exe
#
# The service runs as LocalSystem but shares the installing user's state:
#   -config     -> a copy in %ProgramData%\viktor-syncd (the user's config
#                  ACL is user-only by design; SYSTEM cannot read it)
#   -state-home -> XDG_STATE_HOME          (locks/cursors in the user's LocalAppData)
#   -repo       -> VIKTOR_MEMORY_GIT_REPO  (file-scan root; SCM cwd is system32)
#   -log-file   -> tick JSON + loop log (same path the scheduled task used)
# Re-run this script to refresh the config copy after editing the original.
param(
    [Parameter(Mandatory = $true)][string]$BinaryPath,
    [string]$ConfigPath = "$env:AppData\viktor\config.json",
    [string]$StateHome = $env:LocalAppData,
    [string]$RepoRoot = $env:USERPROFILE,
    [string]$LogPath = "$env:USERPROFILE\viktor-syncd.log",
    [string]$DataDir = "$env:ProgramData\viktor-syncd",
    [string]$ServiceName = "viktor-syncd",
    [switch]$DebugStacks
)

$ErrorActionPreference = "Stop"

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) { throw "run this script elevated (Administrator)" }
if (-not (Test-Path $BinaryPath)) { throw "binary not found: $BinaryPath (build with: go build -o viktor.exe ./cmd/viktor)" }
if (-not (Test-Path $ConfigPath)) { throw "config not found: $ConfigPath" }

# Config copy for LocalSystem with a tight ACL (the original is user-only
# by design - do not loosen it). Well-known SIDs: localized Windows may
# not resolve account names. S-1-5-18 = SYSTEM, S-1-5-32-544 = Administrators.
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
Copy-Item $ConfigPath "$DataDir\config.json" -Force
icacls "$DataDir\config.json" /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F"
if ($LASTEXITCODE -ne 0) { throw "icacls failed on the config copy (exit $LASTEXITCODE)" }

# Remove the AtLogOn scheduled task: the service replaces it (the shared
# flock would make a second instance exit anyway, but keep one owner).
$task = Get-ScheduledTask -TaskName $ServiceName -ErrorAction SilentlyContinue
if ($task) {
    Stop-ScheduledTask -TaskName $ServiceName -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $ServiceName -Confirm:$false
    Write-Host "scheduled task '$ServiceName' removed (replaced by the service)"
}

# Reinstall-safe: drop an existing service first.
$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($existing) {
    sc.exe stop $ServiceName | Out-Null
    Start-Sleep -Seconds 3
    sc.exe delete $ServiceName | Out-Null
    Start-Sleep -Seconds 2
    # The pre-rotation log could be huge; the service holds it open, so it
    # can only be deleted now. Rotation (-log-max-mb, default 10) bounds it
    # from here on.
    if (Test-Path $LogPath) {
        Remove-Item $LogPath -Force
        Write-Host "old log removed: $LogPath"
    }
    if (Test-Path "$LogPath.1") { Remove-Item "$LogPath.1" -Force }
}

$bin = '"{0}" service -config "{1}" -state-home "{2}" -repo "{3}" -log-file "{4}" -interval 15m -full-interval 24h' -f `
    $BinaryPath, "$DataDir\config.json", $StateHome, $RepoRoot, $LogPath
if ($DebugStacks) { $bin += ' -debug-stacks' }
New-Service -Name $ServiceName -BinaryPathName $bin -StartupType Automatic `
    -DisplayName "viktor syncd (memory+history)" `
    -Description "viktor memory+history sync daemon; shares the installing user's config/state" | Out-Null

# Delayed auto-start: let the warp-bridge tunnel service establish first.
sc.exe config $ServiceName start= delayed-auto | Out-Null
# SCM recovery: restart 60s after a failure (crash / non-zero exit);
# a graceful sc stop exits 0 and does NOT trigger a restart.
sc.exe failure $ServiceName reset= 86400 actions= restart/60000/restart/60000/restart/60000 | Out-Null
sc.exe start $ServiceName | Out-Null
Start-Sleep -Seconds 5
sc.exe query $ServiceName
Write-Host "log:    $LogPath"
Write-Host "remove: sc.exe stop $ServiceName; sc.exe delete $ServiceName"
