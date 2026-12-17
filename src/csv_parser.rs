//! CSV 配置文件解析模块。
//!
//! 每个 CSV 文件描述一个设备的通信参数与数据点定义。
//! 文件前 7 行为设备配置头，之后为数据记录表。

use std::fs::File;
use std::ops::RangeInclusive;
use std::path::{Path, PathBuf};
use std::str::FromStr;

use csv::ReaderBuilder;
use log::warn;
use serde::Deserialize;
use thiserror::Error;

use crate::calc_engine::config::normalize_data_type;

// ============================================================
//  错误类型
// ============================================================

/// CSV 解析过程中的结构化错误。
#[derive(Debug, Error)]
pub enum CsvParseError {
    #[error("打开 CSV 文件失败: {path:?}: {source}")]
    Io {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },

    #[error("读取 CSV 记录失败: {0}")]
    Csv(#[from] csv::Error),

    #[error("CSV 头缺少必填字段 '{field}' (第 {row} 行第 2 列)")]
    MissingHeader { field: &'static str, row: usize },

    #[error("CSV 头字段 '{field}' 解析失败 (值=\"{value}\"): {reason}")]
    BadHeaderValue {
        field: &'static str,
        value: String,
        reason: String,
    },

    #[error("CSV 第 {row} 行数据点字段 '{field}' 非法 (值=\"{value}\"): {reason}")]
    InvalidRecord {
        row: usize,
        field: &'static str,
        value: String,
        reason: String,
    },
}

fn parse_is_special(headers: &[String]) -> Result<bool, CsvParseError> {
    let raw = headers.get(2).map(|s| s.trim()).unwrap_or("");
    if raw.is_empty() || raw.eq_ignore_ascii_case("false") || raw == "0" {
        Ok(false)
    } else if raw.eq_ignore_ascii_case("true") || raw == "1" {
        Ok(true)
    } else {
        Err(CsvParseError::BadHeaderValue {
            field: "is_special",
            value: raw.to_string(),
            reason: "期望 true/false/1/0".to_string(),
        })
    }
}

/// 解析 CSV 头区域的必填数值字段；缺失或不合法时返回带字段名的错误。
fn parse_required<T: FromStr>(
    headers: &[String],
    idx: usize,
    field: &'static str,
) -> Result<T, CsvParseError>
where
    T::Err: std::fmt::Display,
{
    let raw = headers
        .get(idx)
        .map(|s| s.trim())
        .filter(|s| !s.is_empty())
        .ok_or(CsvParseError::MissingHeader {
            field,
            row: idx + 1,
        })?;
    raw.parse::<T>().map_err(|e| CsvParseError::BadHeaderValue {
        field,
        value: raw.to_string(),
        reason: e.to_string(),
    })
}

// ============================================================
//  位索引类型
// ============================================================

/// 数据字节中的位定位方式：单个位 或 连续位范围。
#[derive(Debug, Deserialize, Clone)]
pub enum BitIndex {
    /// 单个位（如第 3 位）。
    Single(u32),
    /// 连续位范围（如第 0..7 位）。
    Range(RangeInclusive<u32>),
}

impl FromStr for BitIndex {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        let s = s.trim();
        if let Some((start_str, end_str)) = s.split_once('.') {
            let start = start_str.trim().parse::<u32>().map_err(|e| e.to_string())?;
            let end = end_str.trim().parse::<u32>().map_err(|e| e.to_string())?;
            Ok(BitIndex::Range(start..=end))
        } else {
            let index = s.parse::<u32>().map_err(|e| e.to_string())?;
            Ok(BitIndex::Single(index))
        }
    }
}

/// serde 自定义反序列化：将字符串解析为 [`BitIndex`]。
fn deserialize_bit_index<'de, D>(deserializer: D) -> Result<BitIndex, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let s = String::deserialize(deserializer)?;
    s.parse().map_err(serde::de::Error::custom)
}

// ============================================================
//  数据记录
// ============================================================

/// 数据点表的列头（与 [`Record`] 字段顺序一致）。
/// 工具生成 csv 模板时复用此常量，避免字段顺序漂移。
pub const RECORD_CSV_HEADER: &str = "kks,type_,f_type,byte_index,bit_index,def,max,min,lh";

/// CSV 中一行数据点描述。
#[derive(Debug, Deserialize, Clone)]
pub struct Record {
    /// KKS 标识符（已拼接前缀）。
    pub kks: String,
    /// 值类型字符串（`"uint"` / `"bool"` / `"float"`）。
    pub type_: String,
    /// 功能类型（预留字段）。
    #[serde(rename = "f_type")]
    pub _f_type: String,
    /// 数据在响应帧中的字节偏移（1-based）。
    pub byte_index: u32,
    /// 位偏移。
    #[serde(deserialize_with = "deserialize_bit_index")]
    pub bit_index: BitIndex,
    /// 默认值（预留）。
    #[serde(rename = "def")]
    pub _def: u32,
    /// 最大值（预留）。
    #[serde(rename = "max")]
    pub _max: u32,
    /// 最小值（预留）。
    #[serde(rename = "min")]
    pub _min: u32,
    /// 字节序标记（`1` = 大端，`0` = 小端）。
    #[serde(rename = "lh")]
    pub byte_order: u32,
}

/// 校验一个数据点是否能在配置声明的状态数据区内安全取值。
fn record_bounds_error(record: &Record, data_len: usize) -> Option<String> {
    let byte_index = match record.byte_index.checked_sub(1) {
        Some(value) => value as usize,
        None => return Some("byte_index=0，但该字段从 1 开始计数".to_string()),
    };

    if byte_index >= data_len {
        return Some(format!(
            "byte_index={} 超出状态数据长度 1..={}",
            record.byte_index, data_len
        ));
    }

    match &record.bit_index {
        BitIndex::Single(bit) if *bit >= 8 => {
            Some(format!("bit_index={} 超出单字节位范围 0..=7", bit))
        }
        BitIndex::Single(_) => None,
        BitIndex::Range(range) => {
            let start_bit = u64::from(*range.start());
            let end_bit = u64::from(*range.end());
            if start_bit > end_bit {
                return Some(format!("位范围 {}..{} 起点大于终点", start_bit, end_bit));
            }

            let num_bits = end_bit - start_bit + 1;
            if num_bits > 32 {
                return Some(format!(
                    "位范围 {}..{} 宽度为 {}，超过 u32 的 32 位上限",
                    start_bit, end_bit, num_bits
                ));
            }

            let end_byte = byte_index as u64 + end_bit / 8;
            if end_byte >= data_len as u64 {
                return Some(format!(
                    "位范围 {}..{} 需要访问第 {} 字节，但状态数据只有 {} 字节",
                    start_bit,
                    end_bit,
                    end_byte + 1,
                    data_len
                ));
            }
            None
        }
    }
}

// ============================================================
//  设备配置头
// ============================================================

/// CSV 文件前 7 行中提取的设备通信配置。
#[derive(Debug, Deserialize, Clone)]
pub struct Config {
    /// 串口号，如 `"COM3"`。
    pub com: String,
    /// 波特率。
    pub baud_rate: u32,
    /// 是否为特殊串口（Mark/Space 奇偶校验模式）。
    pub is_special: bool,
    /// 串口索引编号。
    pub com_index: u8,
    /// 设备站地址。
    pub device_id: u8,
    /// 期望数据长度。
    pub data_len: u8,
    /// KKS 前缀。
    pub kks_prefix: String,
}

// ============================================================
//  设备运行时状态
// ============================================================

/// 设备静态配置：通信参数 + 数据点定义（从 CSV 解析，运行期不可变）。
#[derive(Debug, Clone)]
pub struct DeviceConfig {
    /// 通信配置。
    pub config: Config,
    /// 数据点定义列表。
    pub records: Vec<Record>,
}

impl DeviceConfig {
    /// 创建新的设备配置实例。
    pub fn new(config: Config, records: Vec<Record>) -> Self {
        Self { config, records }
    }
}

// ============================================================
//  CSV 解析入口
// ============================================================

/// 解析一个设备 CSV 文件，返回 `(设备配置, 数据点列表)`。
///
/// 文件格式：
/// - 第 1~7 行：配置项（第 2 列为值）。
/// - 第 8 行：表头分隔行（跳过）。
/// - 第 9 行起：数据记录。
pub fn parse_csv<P: AsRef<Path>>(file_path: P) -> Result<(Config, Vec<Record>), CsvParseError> {
    let path_ref = file_path.as_ref();
    let file = File::open(path_ref).map_err(|e| CsvParseError::Io {
        path: path_ref.to_path_buf(),
        source: e,
    })?;
    let mut rdr = ReaderBuilder::new()
        .delimiter(b',')
        .has_headers(false)
        .flexible(true)
        .from_reader(file);

    // 读取前 7 行配置头
    let mut headers = Vec::with_capacity(7);
    for _ in 0..7 {
        if let Some(result) = rdr.records().next() {
            let record = result?;
            headers.push(record.get(1).unwrap_or_default().to_string());
        }
    }

    // 必填字段缺失/不可解析时立即报错，避免默认 0 在 serialport::new() 里晚崩
    let com = headers
        .first()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .ok_or(CsvParseError::MissingHeader {
            field: "com",
            row: 1,
        })?;

    let baud_rate: u32 = parse_required(&headers, 1, "baud_rate")?;
    if baud_rate == 0 {
        return Err(CsvParseError::BadHeaderValue {
            field: "baud_rate",
            value: "0".to_string(),
            reason: "波特率必须大于 0".to_string(),
        });
    }

    let is_special = parse_is_special(&headers)?;
    let com_index: u8 = parse_required(&headers, 3, "com_index")?;
    let device_id: u8 = parse_required(&headers, 4, "device_id")?;
    let data_len: u8 = parse_required(&headers, 5, "data_len")?;
    if data_len == 0 {
        return Err(CsvParseError::BadHeaderValue {
            field: "data_len",
            value: "0".to_string(),
            reason: "状态数据长度必须大于 0".to_string(),
        });
    }

    let config = Config {
        com,
        baud_rate,
        is_special,
        com_index,
        device_id,
        data_len,
        kks_prefix: headers.get(6).cloned().unwrap_or_default(),
    };

    // 显式读取并校验第 8 行数据表头行（不静默吞错或允许缺失）
    let column_header = rdr.records().next().ok_or(CsvParseError::MissingHeader {
        field: "record_header",
        row: 8,
    })??;
    let first_col = column_header.get(0).map(|s| s.trim()).unwrap_or("");
    if !first_col.eq_ignore_ascii_case("kks") {
        return Err(CsvParseError::BadHeaderValue {
            field: "record_header",
            value: first_col.to_string(),
            reason: "第 8 行数据表头首列应为 KKS".to_string(),
        });
    }

    // 读取数据记录并校验/拼接 KKS 前缀
    let mut records = Vec::new();
    for (offset, result) in rdr.deserialize().enumerate() {
        let row = offset + 9;
        let mut record: Record = result?;
        let trimmed_kks = record.kks.trim();
        if trimmed_kks.is_empty() {
            return Err(CsvParseError::InvalidRecord {
                row,
                field: "kks",
                value: record.kks,
                reason: "数据点 KKS 不能为空".to_string(),
            });
        }
        record.kks = format!("{}{}", config.kks_prefix, trimmed_kks);

        let trimmed_type = record.type_.trim();
        if normalize_data_type(trimmed_type).is_none() {
            return Err(CsvParseError::InvalidRecord {
                row,
                field: "type_",
                value: record.type_,
                reason: "未知数据类型，仅支持 uint/u32/uint32、bool/boolean、float/f32、double/f64"
                    .to_string(),
            });
        }
        record.type_ = trimmed_type.to_string();

        if record.byte_order != 0 && record.byte_order != 1 {
            warn!(
                "CSV 数据点 byte_order (LH) 超出 {{0, 1}}: 文件={}, 行={}, KKS={}, lh={}（运行期将按非大端处理）",
                path_ref.display(),
                row,
                record.kks,
                record.byte_order,
            );
        }

        if let Some(reason) = record_bounds_error(&record, config.data_len as usize) {
            warn!(
                "CSV 数据点配置越界: 文件={}, 行={}, KKS={}, data_len={}, 原因={}",
                path_ref.display(),
                row,
                record.kks,
                config.data_len,
                reason,
            );
        }
        records.push(record);
    }

    Ok((config, records))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;

    /// 写入一个临时 CSV 文件并返回路径；测试结束由 tempdir drop 自动清理。
    fn write_tmp(content: &str) -> (tempfile::TempDir, PathBuf) {
        let dir = tempfile::tempdir().expect("创建临时目录");
        let path = dir.path().join("test.csv");
        let mut f = File::create(&path).expect("创建临时文件");
        f.write_all(content.as_bytes()).expect("写入内容");
        (dir, path)
    }

    const VALID_HEADERS: &str = "\
com,COM3,
baud_rate,9600,
is_special,false,
com_index,1,
device_id,2,
data_len,8,
kks_prefix,PX_,
kks,type_,f_type,byte_index,bit_index,def,max,min,lh
";

    #[test]
    fn parse_valid_file_headers_only() {
        let (_d, p) = write_tmp(VALID_HEADERS);
        let (cfg, recs) = parse_csv(&p).unwrap();
        assert_eq!(cfg.com, "COM3");
        assert_eq!(cfg.baud_rate, 9600);
        assert!(!cfg.is_special);
        assert_eq!(cfg.device_id, 2);
        assert_eq!(cfg.data_len, 8);
        assert_eq!(cfg.kks_prefix, "PX_");
        assert!(recs.is_empty());
    }

    #[test]
    fn missing_com_returns_missing_header() {
        let content = VALID_HEADERS.replacen("com,COM3,", "com,,", 1);
        let (_d, p) = write_tmp(&content);
        let err = parse_csv(&p).unwrap_err();
        assert!(
            matches!(err, CsvParseError::MissingHeader { field: "com", .. }),
            "got {err:?}"
        );
    }

    #[test]
    fn bad_baud_rate_returns_bad_header_value() {
        let content = VALID_HEADERS.replacen("baud_rate,9600,", "baud_rate,abc,", 1);
        let (_d, p) = write_tmp(&content);
        let err = parse_csv(&p).unwrap_err();
        assert!(
            matches!(
                err,
                CsvParseError::BadHeaderValue {
                    field: "baud_rate",
                    ..
                }
            ),
            "got {err:?}"
        );
    }

    #[test]
    fn nonexistent_file_returns_io_error() {
        let err = parse_csv(Path::new("./_does_not_exist_xyz.csv")).unwrap_err();
        assert!(matches!(err, CsvParseError::Io { .. }), "got {err:?}");
    }

    fn test_record(byte_index: u32, bit_index: BitIndex) -> Record {
        Record {
            kks: "TEST".to_string(),
            type_: "uint".to_string(),
            _f_type: String::new(),
            byte_index,
            bit_index,
            _def: 0,
            _max: 0,
            _min: 0,
            byte_order: 0,
        }
    }

    #[test]
    fn record_bounds_validation_reports_config_errors_at_load_time() {
        assert!(record_bounds_error(&test_record(1, BitIndex::Single(7)), 1).is_none());
        assert!(record_bounds_error(&test_record(0, BitIndex::Single(0)), 1).is_some());
        assert!(record_bounds_error(&test_record(2, BitIndex::Single(0)), 1).is_some());
        assert!(record_bounds_error(&test_record(1, BitIndex::Single(8)), 1).is_some());
        assert!(record_bounds_error(&test_record(1, BitIndex::Range(0..=8)), 1).is_some());
        assert!(record_bounds_error(&test_record(1, BitIndex::Range(0..=32)), 8).is_some());
    }

    #[test]
    fn parse_is_special_case_insensitive_and_rejects_invalid() {
        for (raw, expected) in [
            ("TRUE", true),
            ("true", true),
            (" 1 ", true),
            ("FALSE", false),
            ("false", false),
            ("0", false),
            ("", false),
        ] {
            let content =
                VALID_HEADERS.replacen("is_special,false,", &format!("is_special,{raw},"), 1);
            let (_d, p) = write_tmp(&content);
            let (cfg, _) = parse_csv(&p).unwrap_or_else(|e| panic!("raw={raw:?} failed: {e}"));
            assert_eq!(cfg.is_special, expected, "raw={raw:?}");
        }

        for bad in ["yes", "tru", "2"] {
            let content =
                VALID_HEADERS.replacen("is_special,false,", &format!("is_special,{bad},"), 1);
            let (_d, p) = write_tmp(&content);
            let err = parse_csv(&p).unwrap_err();
            assert!(
                matches!(
                    err,
                    CsvParseError::BadHeaderValue {
                        field: "is_special",
                        ..
                    }
                ),
                "bad={bad:?}, got {err:?}"
            );
        }
    }

    #[test]
    fn parse_flexible_unpadded_metadata_rows_and_trimmed_bit_index() {
        let content = "\
com,COM3
baud_rate,9600
is_special,TRUE
com_index,1
device_id,2
data_len,8
kks_prefix,PX_
KKS,Type,F_Type,byte_index,bit_index,Def,Max,Min,LH
P1, UINT32 ,I,1, 0 . 15 ,0,65535,0,1
P2,boolean,I,3, 7 ,0,1,0,2
";
        let (_d, p) = write_tmp(content);
        let (cfg, recs) = parse_csv(&p).unwrap();
        assert!(cfg.is_special);
        assert_eq!(recs.len(), 2);
        assert_eq!(recs[0].kks, "PX_P1");
        assert_eq!(recs[0].type_, "UINT32");
        assert!(matches!(recs[0].bit_index, BitIndex::Range(ref r) if *r == (0..=15)));
        assert_eq!(recs[1].kks, "PX_P2");
        assert_eq!(recs[1].type_, "boolean");
        assert!(matches!(recs[1].bit_index, BitIndex::Single(7)));
        assert_eq!(recs[1].byte_order, 2);
    }

    #[test]
    fn reject_missing_or_malformed_row8_header() {
        let missing_row8 = "\
com,COM3
baud_rate,9600
is_special,false
com_index,1
device_id,2
data_len,8
kks_prefix,PX_
";
        let (_d1, p1) = write_tmp(missing_row8);
        assert!(matches!(
            parse_csv(&p1).unwrap_err(),
            CsvParseError::MissingHeader {
                field: "record_header",
                row: 8
            }
        ));

        let bad_row8 =
            format!("{missing_row8}NOT_KKS,type_,f_type,byte_index,bit_index,def,max,min,lh\n");
        let (_d2, p2) = write_tmp(&bad_row8);
        assert!(matches!(
            parse_csv(&p2).unwrap_err(),
            CsvParseError::BadHeaderValue {
                field: "record_header",
                ..
            }
        ));
    }

    #[test]
    fn reject_zero_baud_rate_zero_data_len_empty_kks_and_unknown_type() {
        let zero_baud = VALID_HEADERS.replacen("baud_rate,9600,", "baud_rate,0,", 1);
        let (_d1, p1) = write_tmp(&zero_baud);
        assert!(matches!(
            parse_csv(&p1).unwrap_err(),
            CsvParseError::BadHeaderValue {
                field: "baud_rate",
                ..
            }
        ));

        let zero_len = VALID_HEADERS.replacen("data_len,8,", "data_len,0,", 1);
        let (_d2, p2) = write_tmp(&zero_len);
        assert!(matches!(
            parse_csv(&p2).unwrap_err(),
            CsvParseError::BadHeaderValue {
                field: "data_len",
                ..
            }
        ));

        let empty_kks = format!("{VALID_HEADERS}   ,uint,I,1,0,0,1,0,1\n");
        let (_d3, p3) = write_tmp(&empty_kks);
        assert!(matches!(
            parse_csv(&p3).unwrap_err(),
            CsvParseError::InvalidRecord {
                row: 9,
                field: "kks",
                ..
            }
        ));

        let bad_type = format!("{VALID_HEADERS}P1,int32_typo,I,1,0,0,1,0,1\n");
        let (_d4, p4) = write_tmp(&bad_type);
        assert!(matches!(
            parse_csv(&p4).unwrap_err(),
            CsvParseError::InvalidRecord {
                row: 9,
                field: "type_",
                ..
            }
        ));
    }

    #[test]
    fn parse_all_repo_production_csv_configs_without_error() {
        let dir = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("rcd")
            .join("config");
        if !dir.is_dir() {
            return;
        }
        let files = crate::file_scanner::read_and_process_files(&dir, r"^rcd.*\.csv$")
            .expect("扫描 rcd/config");
        assert!(!files.is_empty(), "期望找到生产 CSV 配置");
        for path in files {
            let (cfg, recs) =
                parse_csv(&path).unwrap_or_else(|e| panic!("生产 CSV {:?} 解析失败: {}", path, e));
            assert!(!cfg.com.is_empty());
            assert!(cfg.baud_rate > 0);
            assert!(cfg.data_len > 0);
            assert!(!recs.is_empty(), "生产 CSV {:?} 不应为空记录", path);
        }
    }
}
