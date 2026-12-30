param(
    [Parameter(Mandatory)] [string] $Setup,
    [Parameter(Mandatory)] [string] $Version
)

$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:RUNNER_TEMP 'surge setup smoke'
$binary = Join-Path $installDir 'surge.exe'
$desktopLink = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) 'Surge.lnk'
$startLink = Join-Path ([Environment]::GetFolderPath('Programs')) 'Surge.lnk'
$originalPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$flags = '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART'

try {
    foreach ($attempt in 'install', 'reinstall') {
        $arguments = $flags + "/DIR=`"$installDir`""
        if ($attempt -eq 'reinstall') {
            $arguments += '/MERGETASKS=desktopicon,!addtopath'
        }
        $process = Start-Process -FilePath $Setup -ArgumentList $arguments -WindowStyle Hidden -Wait -PassThru
        if ($process.ExitCode -ne 0) {
            throw "Setup failed on ${attempt} (exit code $($process.ExitCode))."
        }
        $reportedVersion = & $binary --version
        if ($LASTEXITCODE -ne 0 -or $reportedVersion -notmatch [regex]::Escape($Version)) {
            throw "Installed binary reported an unexpected version: $reportedVersion"
        }
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $entries = @($userPath -split ';' | Where-Object { $_ -eq $installDir })
        $expectedEntries = if ($attempt -eq 'install') { 1 } else { 0 }
        if ($entries.Count -ne $expectedEntries) {
            throw "Expected $expectedEntries Surge entries in the user PATH after $attempt."
        }
        if ((Test-Path -LiteralPath $desktopLink) -ne ($attempt -eq 'reinstall')) {
            throw "Unexpected desktop shortcut state after $attempt."
        }
        $shell = New-Object -ComObject WScript.Shell
        foreach ($link in @($startLink, $desktopLink) | Where-Object { Test-Path -LiteralPath $_ }) {
            $shortcut = $shell.CreateShortcut($link)
            if ($shortcut.TargetPath -ne $binary -or $shortcut.Arguments -ne '') {
                throw "Shortcut $link must launch surge.exe directly."
            }
        }
        if (-not (Test-Path -LiteralPath $startLink)) {
            throw "Setup did not create the Start menu shortcut."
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
if ((Test-Path -LiteralPath $binary) -or (Test-Path -LiteralPath $startLink) -or (Test-Path -LiteralPath $desktopLink) -or
    [Environment]::GetEnvironmentVariable('Path', 'User') -ne $originalPath) {
    throw 'Uninstall left the binary or a shortcut, or changed the original user PATH.'
}
