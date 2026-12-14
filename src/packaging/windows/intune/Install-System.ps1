# Bundle Detect-System.ps1 and the approved architecture-specific installer with this script.
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$InstallerPath,
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$InstallerSha256 = '',
    [string]$ExpectedSigner = 'Quesma Poland Sp. z o.o.'
)

$ErrorActionPreference = 'Stop'
try {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw 'Use System install behavior or an elevated administrator session.'
    }
    if ($Version -notmatch '^\d+\.\d+\.\d+-\d+\.[0-9A-Za-z]+$') {
        throw 'Supply the exact release version bundled in the installer.'
    }
    $detect = Join-Path $PSScriptRoot 'Detect-System.ps1'
    if (-not (Test-Path -LiteralPath $detect -PathType Leaf)) {
        throw 'Bundle Detect-System.ps1 beside Install-System.ps1.'
    }
    $resolvedInstaller = (Resolve-Path -LiteralPath $InstallerPath).Path
    $hasHashPin = -not [string]::IsNullOrWhiteSpace($InstallerSha256)
    if ($hasHashPin) {
        $want = $InstallerSha256.Trim()
        if ($want -notmatch '^[0-9A-Fa-f]{64}$') {
            throw 'InstallerSha256 must be a 64-character hexadecimal SHA-256 digest.'
        }
        $actual = (Get-FileHash -LiteralPath $resolvedInstaller -Algorithm SHA256).Hash
        if ($actual -ine $want) {
            throw "Installer SHA-256 mismatch: got $actual, expected $want."
        }
    }
    $sig = Get-AuthenticodeSignature -LiteralPath $resolvedInstaller
    if ($null -ne $sig -and $sig.Status -eq 'Valid' -and $null -ne $sig.SignerCertificate) {
        $cnPattern = '(^|,\s*)CN="?' + [regex]::Escape($ExpectedSigner.Trim()) + '"?($|,)'
        if (-not $hasHashPin -and $sig.SignerCertificate.Subject -notmatch $cnPattern) {
            throw "Installer signer '$($sig.SignerCertificate.Subject)' does not match expected publisher '$ExpectedSigner'."
        }
    } elseif (-not ($hasHashPin -and $null -ne $sig -and $sig.Status -eq 'NotSigned')) {
        $status = if ($sig) { $sig.Status } else { 'Unknown' }
        throw "Installer Authenticode signature is not valid (status: $status)."
    }
    $setup = Start-Process -FilePath $resolvedInstaller -Wait -PassThru `
        -ArgumentList '/ALLUSERS /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /SP-'
    if ($setup.ExitCode -ne 0) { throw "Installer failed with exit code $($setup.ExitCode)." }
    $shell = (Get-Process -Id $PID).Path
    & $shell -NoProfile -ExecutionPolicy Bypass -File $detect -Version $Version
    if ($LASTEXITCODE -ne 0) { throw 'Device installation is incomplete; inspect setup and the managed scheduled task.' }
    exit 0
} catch {
    Write-Error $_
    exit 1
}
