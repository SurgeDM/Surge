param([Parameter(Mandatory)] [string] $LocalAppData)

$ErrorActionPreference = 'Stop'
$guid = '{64df35a8-b0ac-4f68-89e7-6d30af4961f5}'
$face = 'JetBrainsMono Nerd Font Mono'
# Tokenize JSONC without removing its comments or reformatting other profiles.
$pattern = '"(?:\\.|[^"\\])*"|//[^\r\n]*|/\*[\s\S]*?\*/|[{}\[\]:,/]|[^\s{}\[\]:,"/]+'

function Get-EndIndex($Tokens, [int] $Start) {
    $depth = 0
    for ($i = $Start; $i -lt $Tokens.Count; $i++) {
        switch ($Tokens[$i].Value) {
            { $_ -in '{', '[' } { $depth++ }
            { $_ -in '}', ']' } { $depth-- }
        }
        if ($depth -eq 0) { return $i }
    }
    throw 'Unterminated JSON value in Windows Terminal settings.'
}

function Get-PropertyIndex($Tokens, [int] $Start, [string] $Name) {
    if ($Tokens[$Start].Value -ne '{') { return -1 }
    for ($i = $Start + 1; $i -lt $Tokens.Count -and $Tokens[$i].Value -ne '}'; $i++) {
        if ($Tokens[$i].Value -eq ',') { continue }
        if ($Tokens[$i + 1].Value -ne ':') { throw 'Invalid property in Windows Terminal settings.' }
        if ($Tokens[$i].Value -ceq ('"' + $Name + '"')) { return ($i + 2) }
        $i = Get-EndIndex $Tokens ($i + 2)
    }
    return -1
}

function Set-SurgeProfileFont([string] $Path) {
    $original = [IO.File]::ReadAllText($Path)
    $tokens = @([regex]::Matches($original, $pattern) |
        Where-Object { -not $_.Value.StartsWith('//') -and -not $_.Value.StartsWith('/*') })
    $profiles = Get-PropertyIndex $tokens 0 'profiles'
    if ($profiles -lt 0) { return }
    $list = Get-PropertyIndex $tokens $profiles 'list'
    if ($list -lt 0 -or $tokens[$list].Value -ne '[') { return }

    $updated = $null
    for ($item = $list + 1; $item -lt $tokens.Count -and $tokens[$item].Value -ne ']'; $item++) {
        if ($tokens[$item].Value -eq ',') { continue }
        $id = Get-PropertyIndex $tokens $item 'guid'
        if ($id -ge 0 -and $tokens[$id].Value -eq ('"' + $guid + '"')) {
            $font = Get-PropertyIndex $tokens $item 'font'
            if ($font -lt 0) {
                $updated = $original.Insert($tokens[$item].Index + 1, '"font":{"face":"' + $face + '"},')
            } elseif ($tokens[$font].Value -eq '{') {
                $existingFace = Get-PropertyIndex $tokens $font 'face'
                if ($existingFace -ge 0) {
                    $last = Get-EndIndex $tokens $existingFace
                    $start = $tokens[$existingFace].Index
                    $length = $tokens[$last].Index + $tokens[$last].Length - $start
                    $updated = $original.Remove($start, $length).Insert($start, '"' + $face + '"')
                } else {
                    $comma = if ($tokens[$font + 1].Value -eq '}') { '' } else { ',' }
                    $updated = $original.Insert($tokens[$font].Index + 1, '"face":"' + $face + '"' + $comma)
                }
            } else {
                throw 'The Surge profile has an unsupported font setting.'
            }
            break
        }
        $item = Get-EndIndex $tokens $item
    }
    if ($null -eq $updated) {
        $comma = if ($tokens[$list + 1].Value -eq ']') { '' } else { ',' }
        $profile = '{"guid":"' + $guid + '","name":"Surge","source":"Surge","font":{"face":"' + $face + '"}}'
        $updated = $original.Insert($tokens[$list].Index + 1, $profile + $comma)
    }
    if ($updated -ceq $original) { return }

    $temporary = $Path + '.surge-' + [guid]::NewGuid().ToString('N') + '.tmp'
    try {
        [IO.File]::WriteAllText($temporary, $updated, [Text.UTF8Encoding]::new($false))
        if ([IO.File]::ReadAllText($Path) -cne $original) {
            throw 'Windows Terminal settings changed while Surge Setup was reading them.'
        }
        [IO.File]::Replace($temporary, $Path, [NullString]::Value)
    } finally {
        if ([IO.File]::Exists($temporary)) { [IO.File]::Delete($temporary) }
    }
}

foreach ($relativePath in @(
    'Packages\Microsoft.WindowsTerminal_8wekyb3d8bbwe\LocalState\settings.json',
    'Packages\Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe\LocalState\settings.json',
    'Microsoft\Windows Terminal\settings.json'
)) {
    $settings = Join-Path $LocalAppData $relativePath
    if (Test-Path -LiteralPath $settings -PathType Leaf) { Set-SurgeProfileFont $settings }
}
