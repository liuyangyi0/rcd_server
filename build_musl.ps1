# musl 静态编译脚本
# 用法: .\build_musl.ps1

$ErrorActionPreference = "Stop"

$ProjectRoot = $PSScriptRoot
$ContainerName = "musl_build2"
$Image = "rust:1.87-alpine"
$OutputDir = Join-Path $ProjectRoot "musl_output"
$StageDir = Join-Path ([System.IO.Path]::GetTempPath()) ("rcd_musl_stage_" + [System.Guid]::NewGuid().ToString("N"))

function Remove-BuildContainer {
    $prevPreference = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        docker rm -f $ContainerName 2>$null | Out-Null
    } finally {
        $ErrorActionPreference = $prevPreference
    }
}

function Remove-StageDir {
    if (Test-Path $StageDir) {
        Remove-Item -Path $StageDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Copy-DirExcludingTarget {
    param(
        [Parameter(Mandatory = $true)]
        [string]$Source,
        [Parameter(Mandatory = $true)]
        [string]$Destination
    )
    if (!(Test-Path -LiteralPath $Source)) {
        throw "构建源码目录不存在: $Source"
    }
    New-Item -ItemType Directory -Path $Destination -Force | Out-Null
    $prevPreference = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & robocopy $Source $Destination /E /XD target .git /NFL /NDL /NJH /NJS /NC /NS /NP | Out-Null
        $exitCode = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prevPreference
    }
    if ($exitCode -ge 8) {
        throw "准备构建源码目录失败: $Source -> $Destination (robocopy exit code: $exitCode)"
    }
}

function Invoke-DockerChecked {
    param(
        [Parameter(Mandatory = $true)]
        [string[]]$Arguments,
        [Parameter(Mandatory = $true)]
        [string]$FailureMessage
    )
    $prevPreference = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        & docker @Arguments
        $exitCode = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prevPreference
    }
    if ($exitCode -ne 0) {
        throw "$FailureMessage (exit code: $exitCode)"
    }
}

Write-Host "=== 1. 清理旧容器 ===" -ForegroundColor Cyan
Remove-BuildContainer

try {
    Write-Host "=== 2. 创建编译容器 ===" -ForegroundColor Cyan
    Invoke-DockerChecked @("run", "-d", "--platform", "linux/amd64", "--name", $ContainerName, $Image, "sh", "-c", "sleep 3600") "创建编译容器失败！"

    Write-Host "=== 3. 安装系统依赖 ===" -ForegroundColor Cyan
    Invoke-DockerChecked @("exec", $ContainerName, "apk", "add", "--no-cache", "musl-dev", "pkgconfig") "安装系统依赖失败！"

    Write-Host "=== 4. 拷贝源码到容器（排除 target/.git，不包含本地 pki） ===" -ForegroundColor Cyan
    Remove-StageDir
    New-Item -ItemType Directory -Path $StageDir -Force | Out-Null
    foreach ($dirName in @("src", "crates", "serialport-rs", "vendor")) {
        Copy-DirExcludingTarget -Source (Join-Path $ProjectRoot $dirName) -Destination (Join-Path $StageDir $dirName)
    }

    Invoke-DockerChecked @("exec", $ContainerName, "mkdir", "-p", "/app") "创建容器工作目录失败！"
    foreach ($dirName in @("src", "crates", "serialport-rs", "vendor")) {
        Invoke-DockerChecked @("cp", (Join-Path $StageDir $dirName), "${ContainerName}:/app/$dirName") "拷贝 $dirName 失败！"
    }
    foreach ($fileName in @("Cargo.toml", "Cargo.lock")) {
        $filePath = Join-Path $ProjectRoot $fileName
        if (!(Test-Path -LiteralPath $filePath)) {
            throw "缺少必要构建文件: $filePath"
        }
        Invoke-DockerChecked @("cp", $filePath, "${ContainerName}:/app/$fileName") "拷贝 $fileName 失败！"
    }

    Write-Host "=== 5. 编译 (release) ===" -ForegroundColor Cyan
    Invoke-DockerChecked @("exec", "-w", "/app", $ContainerName, "cargo", "build", "--locked", "--release", "--bin", "rcd_server", "--target", "x86_64-unknown-linux-musl") "编译失败！"

    Write-Host "=== 6. 拷贝产物到本地 ===" -ForegroundColor Cyan
    if (!(Test-Path $OutputDir)) { New-Item -ItemType Directory -Path $OutputDir | Out-Null }
    Invoke-DockerChecked @("cp", "${ContainerName}:/app/target/x86_64-unknown-linux-musl/release/rcd_server", (Join-Path $OutputDir "rcd_server")) "复制编译产物失败！"
} catch {
    Write-Host $_.Exception.Message -ForegroundColor Red
    exit 1
} finally {
    Write-Host "=== 7. 清理容器与临时目录 ===" -ForegroundColor Cyan
    Remove-BuildContainer
    Remove-StageDir
}

Write-Host "=== 完成! 产物在 $(Join-Path $OutputDir 'rcd_server') ===" -ForegroundColor Green
