param(
    [Parameter(Mandatory)] [string] $Version,
    [Parameter(Mandatory)] [string] $Archives,
    [Parameter(Mandatory)] [string] $FontsArchive,
    [Parameter(Mandatory)] [string] $OutputDir,
    [string] $Compiler = "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe"
)

$ErrorActionPreference = 'Stop'
$Version = $Version -creplace '^v', ''
$Archives = (Resolve-Path -LiteralPath $Archives).Path
$OutputDir = (New-Item -ItemType Directory -Force -Path $OutputDir).FullName
$tempRoot = (Resolve-Path -LiteralPath ([IO.Path]::GetTempPath())).Path
$payload = New-Item -ItemType Directory -Path (Join-Path $tempRoot ("surge-setup-" + [guid]::NewGuid()))

try {
    Expand-Archive -LiteralPath $FontsArchive -DestinationPath $payload.FullName
    foreach ($arch in '386', 'amd64', 'arm64') {
        $archive = @(Get-ChildItem -LiteralPath $Archives -Recurse -File -Filter "Surge_${Version}_windows_${arch}.zip")
        if ($archive.Count -ne 1) {
            throw "Expected one Windows $arch archive for Surge $Version, found $($archive.Count)."
        }
        $destination = Join-Path $payload.FullName $arch
        Expand-Archive -LiteralPath $archive[0].FullName -DestinationPath $destination
        if (-not (Test-Path -LiteralPath (Join-Path $destination 'surge.exe') -PathType Leaf)) {
            throw "The Windows $arch archive does not contain surge.exe."
        }
    }

    & $Compiler "/DSurgeVersion=$Version" "/DPayloadDir=$($payload.FullName)" "/O$OutputDir" (Join-Path $PSScriptRoot 'surge.iss')
    if ($LASTEXITCODE -ne 0) {
        throw "Inno Setup compilation failed (exit code $LASTEXITCODE)."
    }
} finally {
    $resolvedPayload = (Resolve-Path -LiteralPath $payload.FullName).Path
    if ((Split-Path -Parent $resolvedPayload).TrimEnd('\') -eq $tempRoot.TrimEnd('\')) {
        Remove-Item -LiteralPath $resolvedPayload -Recurse -Force
    }
}
