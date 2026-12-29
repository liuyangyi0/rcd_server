@REM build_musl.bat

@echo off
setlocal
chcp 65001 >nul
pushd "%~dp0"
if errorlevel 1 exit /b 1
set "PROJECT_ROOT=%~dp0"
set "CONTAINER_NAME=musl_build2"
set "STAGE_DIR=%TEMP%\rcd_musl_stage_%RANDOM%%RANDOM%"
set "OUTPUT_DIR=%PROJECT_ROOT%musl_output"

echo === 清理旧容器 ===
docker rm -f %CONTAINER_NAME% >nul 2>&1

echo === 创建编译容器 ===
docker run -d --platform linux/amd64 --name %CONTAINER_NAME% rust:1.87-alpine sh -c "sleep 3600"
if errorlevel 1 (
    echo 创建容器失败！
    goto fail
)

echo === 安装系统依赖 ===
docker exec %CONTAINER_NAME% apk add --no-cache musl-dev pkgconfig
if errorlevel 1 (
    echo 安装依赖失败！
    goto fail
)

echo === 复制源码到容器（排除各子 crate 的 target/ 与 .git/，不包含本地 pki/） ===
if exist "%STAGE_DIR%" rmdir /s /q "%STAGE_DIR%"
mkdir "%STAGE_DIR%"
if errorlevel 1 (
    echo 创建临时目录失败！
    goto fail
)
robocopy "%PROJECT_ROOT%src" "%STAGE_DIR%\src" /E /XD target .git /NFL /NDL /NJH /NJS /NC /NS /NP >nul
if errorlevel 8 (
    echo 准备 src 目录失败！
    goto fail
)
robocopy "%PROJECT_ROOT%crates" "%STAGE_DIR%\crates" /E /XD target .git /NFL /NDL /NJH /NJS /NC /NS /NP >nul
if errorlevel 8 (
    echo 准备 crates 目录失败！
    goto fail
)
robocopy "%PROJECT_ROOT%serialport-rs" "%STAGE_DIR%\serialport-rs" /E /XD target .git /NFL /NDL /NJH /NJS /NC /NS /NP >nul
if errorlevel 8 (
    echo 准备 serialport-rs 目录失败！
    goto fail
)
robocopy "%PROJECT_ROOT%vendor" "%STAGE_DIR%\vendor" /E /XD target .git /NFL /NDL /NJH /NJS /NC /NS /NP >nul
if errorlevel 8 (
    echo 准备 vendor 目录失败！
    goto fail
)
docker exec %CONTAINER_NAME% mkdir -p /app
if errorlevel 1 (
    echo 创建容器工作目录失败！
    goto fail
)
docker cp "%STAGE_DIR%\src" %CONTAINER_NAME%:/app/src
if errorlevel 1 (
    echo 复制 src 失败！
    goto fail
)
docker cp "%STAGE_DIR%\crates" %CONTAINER_NAME%:/app/crates
if errorlevel 1 (
    echo 复制 crates 失败！
    goto fail
)
docker cp "%STAGE_DIR%\serialport-rs" %CONTAINER_NAME%:/app/serialport-rs
if errorlevel 1 (
    echo 复制 serialport-rs 失败！
    goto fail
)
docker cp "%STAGE_DIR%\vendor" %CONTAINER_NAME%:/app/vendor
if errorlevel 1 (
    echo 复制 vendor 失败！
    goto fail
)
docker cp "%PROJECT_ROOT%Cargo.toml" %CONTAINER_NAME%:/app/Cargo.toml
if errorlevel 1 (
    echo 复制 Cargo.toml 失败！
    goto fail
)
docker cp "%PROJECT_ROOT%Cargo.lock" %CONTAINER_NAME%:/app/Cargo.lock
if errorlevel 1 (
    echo 复制 Cargo.lock 失败！
    goto fail
)

echo === 开始编译 (耗时约3分钟) ===
docker exec -w /app %CONTAINER_NAME% cargo build --locked --release --bin rcd_server --target x86_64-unknown-linux-musl
if errorlevel 1 (
    echo 编译失败！
    goto fail
)

echo === 复制编译产物 ===
if not exist "%OUTPUT_DIR%" mkdir "%OUTPUT_DIR%"
docker cp %CONTAINER_NAME%:/app/target/x86_64-unknown-linux-musl/release/rcd_server "%OUTPUT_DIR%\rcd_server"
if errorlevel 1 (
    echo 复制产物失败！
    goto fail
)

echo === 清理容器与临时目录 ===
docker rm -f %CONTAINER_NAME% >nul 2>&1
if exist "%STAGE_DIR%" rmdir /s /q "%STAGE_DIR%"

echo === 编译完成！输出文件: %OUTPUT_DIR%\rcd_server ===
popd
pause
exit /b 0

:fail
echo === 清理容器与临时目录 ===
docker rm -f %CONTAINER_NAME% >nul 2>&1
if exist "%STAGE_DIR%" rmdir /s /q "%STAGE_DIR%"
popd
pause
exit /b 1
