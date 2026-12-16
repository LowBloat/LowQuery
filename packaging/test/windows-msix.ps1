# Installs the Microsoft Store package the way the Store would and checks it:
#   - it installs (signed here with a throwaway certificate whose subject is the
#     Store publisher, trusted only on this machine; the Store signs the real
#     one);
#   - "lowquery mcp" answers through the execution alias AI clients start;
#   - it reads the connections a setup install left in the real %APPDATA%
#     (Windows virtualizes the package's writes there, not its reads of files
#     that already exist), and writes its activity log where the app finds it.
param(
	[Parameter(Mandatory)] [string] $Msix,
	[string] $Publisher = 'CN=410B2CD6-64E3-4957-B02E-7559FA08B767'
)
$ErrorActionPreference = 'Stop'

$temp = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { [IO.Path]::GetTempPath() }
$cert = New-SelfSignedCertificate -Type Custom -Subject $Publisher -KeyUsage DigitalSignature `
	-FriendlyName 'LowQuery MSIX test' -CertStoreLocation Cert:\CurrentUser\My `
	-TextExtension @('2.5.29.37={text}1.3.6.1.5.5.7.3.3', '2.5.29.19={text}')
$password = ConvertTo-SecureString -String 'msix-test' -Force -AsPlainText
$pfx = Join-Path $temp 'msix-test.pfx'
$cer = Join-Path $temp 'msix-test.cer'
Export-PfxCertificate -Cert $cert -FilePath $pfx -Password $password | Out-Null
Export-Certificate -Cert $cert -FilePath $cer | Out-Null
Import-Certificate -FilePath $cer -CertStoreLocation Cert:\LocalMachine\TrustedPeople | Out-Null

$signtool = Get-ChildItem 'C:\Program Files (x86)\Windows Kits\10\bin\10.*\x64\signtool.exe' |
	Sort-Object { [version]$_.Directory.Parent.Name } | Select-Object -Last 1
$signed = Join-Path $temp 'LowQuery-test.msix'
Copy-Item $Msix $signed -Force
& $signtool.FullName sign /fd SHA256 /f $pfx /p msix-test $signed
if ($LASTEXITCODE) { throw "signtool exited with $LASTEXITCODE" }

# A setup install's connections, in the real config folder, before the package
# exists.
$configDir = Join-Path $env:APPDATA 'LowBloat\LowQuery\config'
New-Item -ItemType Directory -Force $configDir | Out-Null
$database = (Join-Path $temp 'msix-test.db') -replace '\\', '\\'
$connections = @"
[{"id":"ci-shared","name":"Setup install connection","engine":"sqlite","database":"$database","createFile":true,"aiAccess":"read"}]
"@
[IO.File]::WriteAllText((Join-Path $configDir 'connections.json'), $connections, [Text.UTF8Encoding]::new($false))
$realLog = Join-Path $configDir 'ai-activity.jsonl'
Remove-Item $realLog -Force -ErrorAction SilentlyContinue

Add-AppxPackage -Path $signed
$package = Get-AppxPackage -Name LowBloat.LowQuery
if (-not $package) { throw 'LowBloat.LowQuery is not installed' }
"Installed $($package.PackageFullName)"

$alias = Join-Path $env:LOCALAPPDATA 'Microsoft\WindowsApps\lowquery.exe'
if (-not (Test-Path $alias)) { throw "No execution alias at $alias" }

$requests = @(
	'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ci","version":"0"}}}'
	'{"jsonrpc":"2.0","method":"notifications/initialized"}'
	'{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_connections","arguments":{}}}'
)
$start = [Diagnostics.ProcessStartInfo]::new($alias, 'mcp')
$start.UseShellExecute = $false
$start.RedirectStandardInput = $true
$start.RedirectStandardOutput = $true
$process = [Diagnostics.Process]::Start($start)
# UTF-8 without a byte order mark, as AI clients send it (Windows PowerShell's
# StandardInput writer would start with one).
$bytes = [Text.UTF8Encoding]::new($false).GetBytes(($requests -join "`n") + "`n")
$process.StandardInput.BaseStream.Write($bytes, 0, $bytes.Length)
$process.StandardInput.BaseStream.Close()
$reading = $process.StandardOutput.ReadToEndAsync()
if (-not $process.WaitForExit(60000)) {
	$process.Kill()
	throw 'lowquery mcp did not exit within 60 s'
}
$output = $reading.Result
$output
if ($output -notmatch '"serverInfo"') { throw 'No initialize reply through the alias' }
if ($output -notmatch '"id":2') { throw 'No tools/call reply through the alias' }

# The connection saved by the setup install is visible to the package.
if ($output -notmatch 'Setup install connection') { throw 'The package does not see the connections in the real config folder' }

# The log is new: Windows may put it in the package's folder (the app, inside
# the package, reads it there) or, as on the CI runner when the folder already
# exists, in the real one.
$packageLog = Join-Path $env:LOCALAPPDATA "Packages\$($package.PackageFamilyName)\LocalCache\Roaming\LowBloat\LowQuery\config\ai-activity.jsonl"
$log = @($packageLog, $realLog) | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $log) { throw "No activity log at $packageLog or $realLog" }
"MCP answered through $alias, listed the setup install's connection and logged to $log"

Remove-AppxPackage -Package $package.PackageFullName
if (Get-AppxPackage -Name LowBloat.LowQuery) { throw 'The package is still installed' }
'Removed the package'
