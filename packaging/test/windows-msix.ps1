# Installs the Microsoft Store package the way the Store would and checks it:
#   - it installs (signed here with a throwaway certificate whose subject is the
#     Store publisher, trusted only on this machine; the Store signs the real
#     one);
#   - "lowquery mcp" answers through the execution alias AI clients start;
#   - the app writes to the real %APPDATA%, not to the package's virtualized
#     copy, so it shares connections and drafts with the setup install.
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

Add-AppxPackage -Path $signed
$package = Get-AppxPackage -Name LowBloat.LowQuery
if (-not $package) { throw 'LowBloat.LowQuery is not installed' }
"Installed $($package.PackageFullName)"

$alias = Join-Path $env:LOCALAPPDATA 'Microsoft\WindowsApps\lowquery.exe'
if (-not (Test-Path $alias)) { throw "No execution alias at $alias" }

$configDir = Join-Path $env:APPDATA 'LowBloat\LowQuery\config'
$log = Join-Path $configDir 'ai-activity.jsonl'
Remove-Item $log -Force -ErrorAction SilentlyContinue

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

# The call is logged in the real config folder, not in the package's copy.
if (-not (Test-Path $log)) { throw "The activity log is not at $log" }
$virtual = Join-Path $env:LOCALAPPDATA "Packages\$($package.PackageFamilyName)\LocalCache\Roaming\LowBloat"
if (Test-Path $virtual) { throw "Writes went to the virtualized folder $virtual" }
"MCP answered through $alias and logged to $log"

Remove-AppxPackage -Package $package.PackageFullName
if (Get-AppxPackage -Name LowBloat.LowQuery) { throw 'The package is still installed' }
'Removed the package'
