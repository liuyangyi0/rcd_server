//! 软件配置模块。
//!
//! 从 `config/config.toml` 文件中加载串口参数、服务器参数和全局设置。

use log::info;
use serde::Deserialize;
use serialport::{DataBits, Parity, StopBits};
use std::ffi::OsStr;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};

use crate::logging::LoggingConfig;

pub const DEFAULT_POLL_INTERVAL_MS: u64 = 20;
pub const DEFAULT_COMMAND_RETRY_COUNT: u32 = 3;
pub const CONFIG_PATH_ENV: &str = "RCD_CONFIG";

// ============================================================
//  远程类型桥接（serde 无法直接反序列化外部 crate 的枚举）
// ============================================================

#[derive(Deserialize)]
#[serde(remote = "DataBits")]
pub enum DataBitsDef {
    Five,
    Six,
    Seven,
    Eight,
}

#[derive(Deserialize)]
#[serde(remote = "Parity")]
pub enum ParityDef {
    None,
    Odd,
    Even,
    Mark,
    Space,
}

#[derive(Deserialize)]
#[serde(remote = "StopBits")]
pub enum StopBitsDef {
    One,
    Two,
}

// ============================================================
//  配置结构体
// ============================================================

/// 程序运行角色：主机 / 备机。
#[derive(Deserialize, Debug, Clone, PartialEq)]
pub enum RunLocation {
    #[serde(rename = "primary")]
    Primary,
    #[serde(rename = "secondary")]
    Secondary,
}

/// 服务器网络与主备切换配置。
#[derive(Deserialize, Debug, Clone)]
pub struct Server {
    /// 主机服务地址，同时作为主机角色的 OPC UA 广告地址来源。
    #[serde(rename = "primary_ip")]
    pub primary_ip: String,
    /// 备机服务地址，同时作为备机角色的 OPC UA 广告地址来源。
    #[serde(rename = "secondary_ip")]
    pub secondary_ip: String,
    /// 配置文件中指定的运行角色。
    pub run_on: RunLocation,
    /// 运行时实际生效的角色（可动态切换）。
    pub current_run: RunLocation,
}

impl Server {
    /// 返回当前物理部署位置对客户端可访问的主机名/IP，用于 OPC UA EndpointUrl。
    /// `current_run` 可在主备切换时改变，但机器的网络地址应始终由 `run_on` 决定。
    pub fn opcua_advertised_host(&self) -> Result<String, String> {
        let configured = match self.run_on {
            RunLocation::Primary => &self.primary_ip,
            RunLocation::Secondary => &self.secondary_ip,
        };
        advertised_host_from_server_address(configured)
    }
}

fn advertised_host_from_server_address(address: &str) -> Result<String, String> {
    let address = address.trim();
    if address.is_empty() {
        return Err("服务器地址为空".to_string());
    }

    let host = if let Ok(socket_addr) = address.parse::<SocketAddr>() {
        match socket_addr {
            SocketAddr::V4(addr) => addr.ip().to_string(),
            SocketAddr::V6(addr) => format!("[{}]", addr.ip()),
        }
    } else if let Some((host, port)) = address.rsplit_once(':') {
        if host.is_empty() || port.parse::<u16>().is_err() {
            return Err(format!("服务器地址格式无效: {address}"));
        }
        host.to_string()
    } else {
        address.to_string()
    };

    if matches!(host.as_str(), "0.0.0.0" | "::" | "[::]") {
        return Err(format!("OPC UA 广告地址不能使用通配地址: {host}"));
    }
    if host.contains("/") || host.contains("://") {
        return Err(format!("OPC UA 广告主机名格式无效: {host}"));
    }

    Ok(host)
}

/// 串口全局默认参数。
#[derive(Deserialize, Debug, Clone)]
pub struct Serial {
    /// 全局默认波特率（各 CSV 可覆盖）。
    #[serde(rename = "baud_rate")]
    pub _baud_rate: u32,
    #[serde(with = "DataBitsDef")]
    pub data_bits: DataBits,
    #[serde(with = "ParityDef")]
    pub parity: Parity,
    #[serde(with = "StopBitsDef")]
    pub stop_bits: StopBits,
    /// 流控方式（预留）。
    #[serde(rename = "flow_control")]
    pub _flow_control: String,
}

/// 杂项设置。
#[derive(Deserialize, Debug, Clone)]
pub struct Settings {
    /// 串口读取超时（毫秒）。
    #[serde(rename = "timeout")]
    pub timeout: u64,
    /// 串口轮询间隔（毫秒）。
    #[serde(default = "default_poll_interval_ms")]
    pub poll_interval_ms: u64,
    /// 命令未收到 ACK 时的最大连续下发次数。
    #[serde(default = "default_command_retry_count")]
    pub command_retry_count: u32,
}

/// 顶层配置结构，对应 `config.toml` 全部内容。
#[derive(Deserialize, Debug, Clone)]
pub struct Config {
    pub server: Server,
    pub serial: Serial,
    /// 杂项设置。
    pub settings: Settings,
    /// 日志设置。
    #[serde(default)]
    pub logging: LoggingConfig,
}

fn default_poll_interval_ms() -> u64 {
    DEFAULT_POLL_INTERVAL_MS
}

fn default_command_retry_count() -> u32 {
    DEFAULT_COMMAND_RETRY_COUNT
}

// ============================================================
//  路径与加载
// ============================================================

pub(crate) fn config_path_for_exe(exe: &Path) -> PathBuf {
    exe.parent()
        .map(|p| p.join("config").join("config.toml"))
        .unwrap_or_else(|| PathBuf::from("config").join("config.toml"))
}

fn resolve_config_path_with(
    env_override: Option<&OsStr>,
    current_exe: impl FnOnce() -> Result<PathBuf, std::io::Error>,
) -> Result<PathBuf, std::io::Error> {
    if let Some(path) = env_override.filter(|value| !value.is_empty()) {
        return Ok(PathBuf::from(path));
    }
    let exe = current_exe()?;
    Ok(config_path_for_exe(&exe))
}

fn resolve_config_dir_with(
    env_override: Option<&OsStr>,
    current_exe: impl FnOnce() -> Result<PathBuf, std::io::Error>,
) -> Result<PathBuf, std::io::Error> {
    if let Some(path) = env_override.filter(|value| !value.is_empty()) {
        return Ok(Path::new(path)
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .map(Path::to_path_buf)
            .unwrap_or_else(|| PathBuf::from(".")));
    }
    let exe = current_exe()?;
    let exe_dir = exe
        .parent()
        .ok_or_else(|| std::io::Error::new(std::io::ErrorKind::NotFound, "无法获取可执行文件目录"))?;
    Ok(exe_dir.join("config"))
}

fn resolve_runtime_base_dir_with(
    env_override: Option<&OsStr>,
    current_exe: impl FnOnce() -> Result<PathBuf, std::io::Error>,
) -> Result<PathBuf, std::io::Error> {
    if let Some(path) = env_override.filter(|value| !value.is_empty()) {
        return Ok(Path::new(path)
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .map(Path::to_path_buf)
            .unwrap_or_else(|| PathBuf::from(".")));
    }
    let exe = current_exe()?;
    Ok(exe
        .parent()
        .map(Path::to_path_buf)
        .unwrap_or_else(|| PathBuf::from(".")))
}

/// 获取 `config.toml` 文件路径：优先使用 `RCD_CONFIG` 环境变量，否则使用可执行文件同级的 `config/config.toml`。
pub fn config_path() -> Result<PathBuf, std::io::Error> {
    let env_override = std::env::var_os(CONFIG_PATH_ENV);
    resolve_config_path_with(env_override.as_deref(), std::env::current_exe)
}

/// 获取配置目录路径：若设置了 `RCD_CONFIG`，返回其所在目录；否则返回可执行文件同级的 `config` 目录。
pub fn config_dir() -> Result<PathBuf, Box<dyn std::error::Error>> {
    let env_override = std::env::var_os(CONFIG_PATH_ENV);
    Ok(resolve_config_dir_with(
        env_override.as_deref(),
        std::env::current_exe,
    )?)
}

/// 获取运行期根目录（单实例锁、PKI、默认日志目录等）：
/// - 若显式设置了 `RCD_CONFIG`，返回其所在目录，使多配置实例互相隔离；
/// - 否则返回可执行文件同级目录，完全兼容既有现场部署布局。
pub fn runtime_base_dir() -> Result<PathBuf, std::io::Error> {
    let env_override = std::env::var_os(CONFIG_PATH_ENV);
    resolve_runtime_base_dir_with(env_override.as_deref(), std::env::current_exe)
}

/// 从 `config_path()` 读取并反序列化配置。
pub fn init_config() -> Result<Config, Box<dyn std::error::Error>> {
    let config_path = config_path()?;
    info!("配置文件路径: {:?}", config_path);

    let config_str = std::fs::read_to_string(&config_path)?;
    let config: Config = toml::from_str(&config_str)?;
    Ok(config)
}

#[cfg(test)]
mod tests {
    use super::*;

    const BASE_CONFIG: &str = r#"
[server]
primary_ip = "192.168.10.40:11001"
secondary_ip = "192.168.101.92:8080"
run_on = "primary"
current_run = "primary"

[serial]
baud_rate = 28800
data_bits = "Eight"
parity = "None"
stop_bits = "One"
flow_control = "none"
"#;

    #[test]
    fn settings_poll_interval_defaults_to_20_ms() {
        let toml_str = format!(
            r#"{BASE_CONFIG}
[settings]
timeout = 300

[logging]
"#
        );

        let config: Config = toml::from_str(&toml_str).unwrap();

        assert_eq!(config.settings.timeout, 300);
        assert_eq!(config.settings.poll_interval_ms, DEFAULT_POLL_INTERVAL_MS);
        assert_eq!(
            config.settings.command_retry_count,
            DEFAULT_COMMAND_RETRY_COUNT
        );
        assert_eq!(config.logging.level, "warn,rcd_server=info");
        assert_eq!(config.logging.keep_files, 30);
    }

    #[test]
    fn settings_poll_interval_can_be_configured() {
        let toml_str = format!(
            r#"{BASE_CONFIG}
[settings]
timeout = 300
poll_interval_ms = 50
command_retry_count = 5

[logging]
level = "debug"
duplicate_to_stderr = "info"
serial_frame_logs = true
"#
        );

        let config: Config = toml::from_str(&toml_str).unwrap();

        assert_eq!(config.settings.timeout, 300);
        assert_eq!(config.settings.poll_interval_ms, 50);
        assert_eq!(config.settings.command_retry_count, 5);
        assert_eq!(config.logging.level, "debug");
        assert!(config.logging.serial_frame_logs);
    }

    #[test]
    fn opcua_advertised_host_follows_physical_run_location() {
        let server = Server {
            primary_ip: "192.168.10.40:11001".to_string(),
            secondary_ip: "opc-secondary.local:11002".to_string(),
            run_on: RunLocation::Secondary,
            current_run: RunLocation::Primary,
        };

        assert_eq!(
            server.opcua_advertised_host().unwrap(),
            "opc-secondary.local"
        );

        let server = Server {
            run_on: RunLocation::Primary,
            current_run: RunLocation::Secondary,
            ..server
        };
        assert_eq!(server.opcua_advertised_host().unwrap(), "192.168.10.40");
    }

    #[test]
    fn opcua_advertised_host_supports_ipv6_and_rejects_wildcards() {
        assert_eq!(
            advertised_host_from_server_address("[2001:db8::1]:11001").unwrap(),
            "[2001:db8::1]"
        );
        assert!(advertised_host_from_server_address("0.0.0.0:11001").is_err());
        assert!(advertised_host_from_server_address("[::]:11001").is_err());
    }

    #[test]
    fn rcd_config_env_overrides_config_path_and_dir_consistently() {
        let exe = || Ok(PathBuf::from(r"C:\deploy\rcd_server.exe"));
        assert_eq!(
            resolve_config_path_with(None, exe).unwrap(),
            PathBuf::from(r"C:\deploy\config\config.toml")
        );
        assert_eq!(
            resolve_config_dir_with(None, exe).unwrap(),
            PathBuf::from(r"C:\deploy\config")
        );

        assert_eq!(
            resolve_config_path_with(Some(OsStr::new("")), exe).unwrap(),
            PathBuf::from(r"C:\deploy\config\config.toml")
        );
        assert_eq!(
            resolve_config_dir_with(Some(OsStr::new("")), exe).unwrap(),
            PathBuf::from(r"C:\deploy\config")
        );

        let override_path = OsStr::new(r"C:\custom\site1\config.toml");
        assert_eq!(
            resolve_config_path_with(Some(override_path), exe).unwrap(),
            PathBuf::from(r"C:\custom\site1\config.toml")
        );
        assert_eq!(
            resolve_config_dir_with(Some(override_path), exe).unwrap(),
            PathBuf::from(r"C:\custom\site1")
        );

        assert_eq!(
            resolve_config_dir_with(Some(OsStr::new("config.toml")), exe).unwrap(),
            PathBuf::from(".")
        );

        assert_eq!(
            resolve_runtime_base_dir_with(None, exe).unwrap(),
            PathBuf::from(r"C:\deploy")
        );
        assert_eq!(
            resolve_runtime_base_dir_with(Some(OsStr::new("")), exe).unwrap(),
            PathBuf::from(r"C:\deploy")
        );
        assert_eq!(
            resolve_runtime_base_dir_with(Some(override_path), exe).unwrap(),
            PathBuf::from(r"C:\custom\site1")
        );
        assert_eq!(
            resolve_runtime_base_dir_with(Some(OsStr::new("config.toml")), exe).unwrap(),
            PathBuf::from(".")
        );
    }
}
