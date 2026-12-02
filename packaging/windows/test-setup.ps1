param(
    [Parameter(Mandatory)] [string] $Setup,
    [Parameter(Mandatory)] [string] $Version
)

$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:RUNNER_TEMP 'surge setup smoke'
$binary = Join-Path $installDir 'surge.exe'
$originalPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$flags = '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART'

try {
    foreach ($attempt in 'install', 'reinstall') {
        $process = Start-Process -FilePath $Setup -ArgumentList ($flags + "/DIR=`"$installDir`"") -WindowStyle Hidden -Wait -PassThru
        if ($process.ExitCode -ne 0) {
            throw "Setup failed on ${attempt} (exit code $($process.ExitCode))."
        }
        $reportedVersion = & $binary --version
        if ($LASTEXITCODE -ne 0 -or $reportedVersion -notmatch [regex]::Escape($Version)) {
            throw "Installed binary reported an unexpected version: $reportedVersion"
        }
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $entries = @($userPath -split ';' | Where-Object { $_ -eq $installDir })
        if ($entries.Count -ne 1) {
            throw "Expected exactly one Surge entry in the user PATH after $attempt."
        }
    }
} finally {
    $uninstaller = Join-Path $installDir 'unins000.exe'
    if (Test-Path -LiteralPath $uninstaller) {
        $process = Start-Process -FilePath $uninstaller -ArgumentList $flags -WindowStyle Hidden -Wait -PassThru
        if ($process.ExitCode -ne 0) {
            throw "Uninstall failed (exit code $($process.ExitCode))."
        }
    }
}
if ((Test-Path -LiteralPath $binary) -or [Environment]::GetEnvironmentVariable('Path', 'User') -ne $originalPath) {
    throw 'Uninstall left the binary or changed the original user PATH.'
}
