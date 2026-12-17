param(
    [string]$Version = "dev",
    [string]$Commit = "unknown",
    [string]$BuiltAt = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ"),
    [string]$Output = ".\dist\RcdManager.exe"
)

$ErrorActionPreference = "Stop"
$moduleRoot = $PSScriptRoot
$webRoot = Join-Path $moduleRoot "web"
$opcuaForkRoot = Join-Path $moduleRoot "third_party\awcullen-opcua"
$outputPath = if ([System.IO.Path]::IsPathRooted($Output)) {
    [System.IO.Path]::GetFullPath($Output)
} else {
    [System.IO.Path]::GetFullPath((Join-Path $moduleRoot $Output))
}
$outputDirectory = Split-Path -Parent $outputPath

function Invoke-Native {
    param(
        [Parameter(Mandatory = $true)][string]$FilePath,
        [Parameter(ValueFromRemainingArguments = $true)][string[]]$Arguments
    )
    # Windows PowerShell 5.1 converts native stderr output into terminating
    # ErrorRecords when $ErrorActionPreference is "Stop". Temporarily relax it
    # around native invocations and enforce exit-code checks explicitly.
    $prevPreference = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & $FilePath @Arguments
        $exitCode = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prevPreference
    }
    if ($exitCode -ne 0) {
        throw "$FilePath $($Arguments -join ' ') failed with exit code $exitCode"
    }
}

Push-Location $webRoot
try {
    Invoke-Native npm ci
    Invoke-Native npm test -- --run
    Invoke-Native npm run build
} finally {
    Pop-Location
}

New-Item -ItemType Directory -Force -Path $outputDirectory | Out-Null
$ldflags = "-s -w -X rcd_manager/internal/buildinfo.Version=$Version -X rcd_manager/internal/buildinfo.Commit=$Commit -X rcd_manager/internal/buildinfo.BuiltAt=$BuiltAt"
$hadCgoEnabled = Test-Path Env:CGO_ENABLED
$prevCgoEnabled = $env:CGO_ENABLED
$env:CGO_ENABLED = "0"
try {
    Push-Location $opcuaForkRoot
    try {
        Invoke-Native go test -count=1 ./ua ./server
    } finally {
        Pop-Location
    }

    Push-Location $moduleRoot
    try {
        Invoke-Native go test -count=1 ./...
        Invoke-Native go build -trimpath -ldflags $ldflags -o $outputPath ./cmd/rcd-manager
    } finally {
        Pop-Location
    }
} finally {
    if ($hadCgoEnabled) {
        $env:CGO_ENABLED = $prevCgoEnabled
    } else {
        Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    }
}

Write-Host "Built $outputPath"
