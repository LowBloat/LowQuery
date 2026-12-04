# CI test of the Windows setup (never run it on a machine with a real install):
#   1. installs the Tauri setup silently and starts that app;
#   2. runs the new setup the way the Tauri updater does (/P /UPDATE /R /ARGS)
#      and checks that it closed the old app, replaced lowquery.exe with the Go
#      build, kept the Tauri registry values and shortcuts, and restarted the app;
#   3. uninstalls silently and checks that files, shortcuts and registry entries
#      are gone while user data stays;
#   4. does a fresh silent install and uninstall.
param(
	[Parameter(Mandatory)] [string] $TauriSetup,
	[Parameter(Mandatory)] [string] $Setup,
	[Parameter(Mandatory)] [string] $BuiltExe,
	[Parameter(Mandatory)] [string] $Version
)
$ErrorActionPreference = 'Stop'

$dir = Join-Path $env:LOCALAPPDATA 'LowQuery'
$exe = Join-Path $dir 'lowquery.exe'
$uninstaller = Join-Path $dir 'uninstall.exe'
$uninstKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\LowQuery'
$dirKey = 'HKCU:\Software\LowBloat\LowQuery'
$startMenuLnk = Join-Path ([Environment]::GetFolderPath('Programs')) 'LowQuery.lnk'
$desktopLnk = Join-Path ([Environment]::GetFolderPath('Desktop')) 'LowQuery.lnk'
$valueNames = 'DisplayName', 'DisplayIcon', 'DisplayVersion', 'Publisher', 'InstallLocation',
	'UninstallString', 'MainBinaryName', 'NoModify', 'NoRepair', 'EstimatedSize'

function Assert([bool] $condition, [string] $message) {
	if (-not $condition) { throw "FAILED: $message" }
	Write-Host "ok: $message"
}

function Invoke-Setup([string] $path, [string] $arguments) {
	Write-Host "> $path $arguments"
	$process = Start-Process -FilePath $path -ArgumentList $arguments -PassThru
	$null = $process.Handle # keeps the exit code readable
	# Only this process: the app it starts keeps running.
	if (-not $process.WaitForExit(300000)) { throw "$path did not finish" }
	Assert ($process.ExitCode -eq 0) "$([IO.Path]::GetFileName($path)) $arguments exits with 0 (got $($process.ExitCode))"
}

function Get-AppProcess {
	@(Get-Process -Name lowquery -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe })
}

function Get-ShortcutTarget([string] $lnk) {
	(New-Object -ComObject WScript.Shell).CreateShortcut($lnk).TargetPath
}

function Get-Values {
	$key = Get-ItemProperty $uninstKey
	$values = @{}
	foreach ($name in $valueNames) { $values[$name] = $key.$name }
	$values
}

# What AI clients do: `lowquery.exe mcp` over stdin and stdout.
function Test-Mcp {
	$info = New-Object System.Diagnostics.ProcessStartInfo $exe, 'mcp'
	$info.UseShellExecute = $false
	$info.RedirectStandardInput = $true
	$info.RedirectStandardOutput = $true
	$process = [System.Diagnostics.Process]::Start($info)
	$process.StandardInput.WriteLine('{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ci","version":"0"}}}')
	$process.StandardInput.WriteLine('{"jsonrpc":"2.0","method":"notifications/initialized"}')
	$process.StandardInput.WriteLine('{"jsonrpc":"2.0","id":2,"method":"tools/list"}')
	$process.StandardInput.Close()
	$output = $process.StandardOutput.ReadToEndAsync()
	if (-not $process.WaitForExit(60000)) { $process.Kill(); throw 'lowquery.exe mcp did not exit' }
	$text = $output.Result
	Assert ($text -match '"serverInfo"' -and $text -match '"list_connections"') 'installed lowquery.exe mcp answers initialize and tools/list'
}

function Wait-Uninstalled {
	Write-Host "> $uninstaller /S"
	# The NSIS uninstaller copies itself to %TEMP% and returns at once.
	Start-Process -FilePath $uninstaller -ArgumentList '/S'
	$deadline = (Get-Date).AddSeconds(120)
	while ((Test-Path $exe) -or (Test-Path $uninstKey) -or (Test-Path $uninstaller)) {
		if ((Get-Date) -gt $deadline) { throw 'the uninstaller did not finish' }
		Start-Sleep -Milliseconds 500
	}
	Start-Sleep -Seconds 2
	Assert (-not (Test-Path $dir)) 'install folder removed'
	Assert (-not (Test-Path $uninstKey)) 'uninstall entry removed'
	Assert (-not (Test-Path $dirKey)) 'HKCU\Software\LowBloat\LowQuery removed'
	Assert (-not (Test-Path $startMenuLnk)) 'Start Menu shortcut removed'
	Assert (-not (Test-Path $desktopLnk)) 'desktop shortcut removed'
	Assert ((Get-AppProcess).Count -eq 0) 'no LowQuery process left'
}

Write-Host '== Tauri 0.5.x install'
Invoke-Setup $TauriSetup '/S'
Assert (Test-Path $exe) 'Tauri lowquery.exe installed'
$tauriValues = Get-Values
Write-Host ($tauriValues | Out-String)
Assert (Test-Path $startMenuLnk) 'Tauri Start Menu shortcut exists'
$hadDesktopLnk = Test-Path $desktopLnk

# The updater leaves the app closing while the setup starts.
Start-Process -FilePath $exe
Start-Sleep -Seconds 5
$oldProcesses = Get-AppProcess
if ($oldProcesses.Count -eq 0) {
	Write-Host '::warning::The Tauri app did not stay running; closing a running app is not tested.'
}

Write-Host '== Update with the new setup, as the Tauri updater runs it'
$updateStart = Get-Date
Invoke-Setup $Setup '/P /UPDATE /R /ARGS'
foreach ($old in $oldProcesses) {
	Assert ($null -eq (Get-Process -Id $old.Id -ErrorAction SilentlyContinue)) "Tauri app (pid $($old.Id)) closed by the setup"
}
Assert ((Get-FileHash $exe).Hash -eq (Get-FileHash $BuiltExe).Hash) 'lowquery.exe is the Go build'
Assert (Test-Path $uninstaller) 'uninstall.exe present'
Assert (@(Get-ChildItem $dir).Count -eq 2) 'install folder holds lowquery.exe and uninstall.exe only'
$values = Get-Values
Write-Host ($values | Out-String)
Assert ($values.DisplayVersion -eq $Version) "DisplayVersion is $Version"
Assert ($values.EstimatedSize -gt 0) 'EstimatedSize set'
foreach ($name in $valueNames | Where-Object { $_ -notin 'DisplayVersion', 'EstimatedSize' }) {
	Assert ("$($values[$name])" -eq "$($tauriValues[$name])") "$name unchanged ($($values[$name]))"
}
Assert ((Get-ItemProperty $dirKey).'(default)' -eq $dir) 'HKCU\Software\LowBloat\LowQuery points at the install folder'
Assert ((Get-ShortcutTarget $startMenuLnk) -eq $exe) 'Start Menu shortcut kept, opens lowquery.exe'
Assert ((Test-Path $desktopLnk) -eq $hadDesktopLnk) 'desktop shortcut left as it was'

$deadline = (Get-Date).AddSeconds(20)
$started = @()
while ($started.Count -eq 0 -and (Get-Date) -lt $deadline) {
	$started = @(Get-AppProcess | Where-Object { $_.StartTime -ge $updateStart })
	Start-Sleep -Milliseconds 500
}
Assert ($started.Count -gt 0) '/R started the updated app'

Test-Mcp

# User data lives outside the install folder and survives the uninstall.
$marker = Join-Path $env:APPDATA 'LowBloat\LowQuery\config\ci-marker.txt'
New-Item -ItemType Directory -Force (Split-Path $marker) | Out-Null
Set-Content $marker 'keep'

Write-Host '== Uninstall (closes the running app)'
Wait-Uninstalled
Assert (Test-Path $marker) 'user data kept'

Write-Host '== Fresh silent install'
Invoke-Setup $Setup '/S'
Assert ((Get-FileHash $exe).Hash -eq (Get-FileHash $BuiltExe).Hash) 'lowquery.exe installed'
$values = Get-Values
Assert ($values.DisplayVersion -eq $Version) "DisplayVersion is $Version"
Assert ($values.InstallLocation -eq "`"$dir`"") 'InstallLocation is the quoted install folder'
Assert ($values.UninstallString -eq "`"$uninstaller`"") 'UninstallString is the quoted uninstaller'
Assert ($values.MainBinaryName -eq 'lowquery.exe') 'MainBinaryName is lowquery.exe'
Assert ((Get-ShortcutTarget $startMenuLnk) -eq $exe) 'Start Menu shortcut created'
Assert ((Get-ShortcutTarget $desktopLnk) -eq $exe) 'desktop shortcut created'
Assert ((Get-AppProcess).Count -eq 0) 'no restart without /R'
Test-Mcp
Wait-Uninstalled
