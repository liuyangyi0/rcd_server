param(
    [string]$Version = "dev",
    [string]$Commit = "unknown",
    [string]$BuiltAt = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ"),
    [string]$ReleaseID = "",
    [string]$SourceSHA256 = "unknown",
    [string]$Dirty = "false",
    [string]$Output = ".\dist\RcdManager.exe"
)

$ErrorActionPreference = "Stop"
$moduleRoot = $PSScriptRoot
$webRoot = Join-Path $moduleRoot "web"
$opcuaForkRoot = Join-Path $moduleRoot "third_party\awcullen-opcua"
$gopcuaForkRoot = Join-Path $moduleRoot "third_party\gopcua-opcua"
if ([string]::IsNullOrWhiteSpace($ReleaseID)) {
    $ReleaseID = $Version
}
$dirtyValue = if ($Dirty -match '^(?i:true|1)$') { "true" } else { "false" }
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
$ldflags = @(
    "-s -w",
    "-X rcd_manager/internal/buildinfo.Version=$Version",
    "-X rcd_manager/internal/buildinfo.Commit=$Commit",
    "-X rcd_manager/internal/buildinfo.BuiltAt=$BuiltAt",
    "-X rcd_manager/internal/buildinfo.ReleaseID=$ReleaseID",
    "-X rcd_manager/internal/buildinfo.SourceSHA256=$SourceSHA256",
    "-X rcd_manager/internal/buildinfo.Dirty=$dirtyValue"
) -join " "
$hadCgoEnabled = Test-Path Env:CGO_ENABLED
$prevCgoEnabled = $env:CGO_ENABLED
$hadVerifyWebHelp = Test-Path Env:RCD_VERIFY_WEB_HELP
$prevVerifyWebHelp = $env:RCD_VERIFY_WEB_HELP
$env:CGO_ENABLED = "0"
try {
    Push-Location $opcuaForkRoot
    try {
        Invoke-Native go test -count=1 ./ua ./server
    } finally {
        Pop-Location
    }

    if (Test-Path -LiteralPath (Join-Path $gopcuaForkRoot "go.mod")) {
        Push-Location $gopcuaForkRoot
        try {
            Invoke-Native go test -count=1 ./...
        } finally {
            Pop-Location
        }
    }

    Push-Location $moduleRoot
    try {
        $env:RCD_VERIFY_WEB_HELP = "1"
        Invoke-Native go test -count=1 ./...
        Invoke-Native go build -trimpath -ldflags $ldflags -o $outputPath ./cmd/rcd-manager

        $goos = (& go env GOOS).Trim()
        $gohostos = (& go env GOHOSTOS).Trim()
        $goarch = (& go env GOARCH).Trim()
        $gohostarch = (& go env GOHOSTARCH).Trim()
        if ($goos -eq $gohostos -and $goarch -eq $gohostarch) {
            Invoke-Native $outputPath check-web
        } else {
            Write-Host "Skipping native check-web for cross-compiled binary ($goos/$goarch on $gohostos/$gohostarch)" -ForegroundColor Yellow
        }
    } finally {
        Pop-Location
    }
} finally {
    if ($hadCgoEnabled) {
        $env:CGO_ENABLED = $prevCgoEnabled
    } else {
        Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    }
    if ($hadVerifyWebHelp) {
        $env:RCD_VERIFY_WEB_HELP = $prevVerifyWebHelp
    } else {
        Remove-Item Env:RCD_VERIFY_WEB_HELP -ErrorAction SilentlyContinue
    }
}

Write-Host "Built $outputPath"
