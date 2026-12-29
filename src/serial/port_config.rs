//! 串口端口配置模块。
//!
//! 将同一串口下的多个设备配置聚合在一起。

use crate::calc_engine::config::{normalize_data_type, CalcDataType};
use crate::csv_parser::{self, DeviceConfig, Record};
use crate::model::{PortRuntimeState, Value};
use std::collections::HashMap;

/// 单个串口的聚合配置（一个串口可挂载多个设备）。
#[derive(Debug, Clone)]
pub struct SerialPortConfig {
    /// 串口号，如 `"COM3"`。
    pub port_number: String,
    /// 波特率。
    pub baud_rate: u32,
    /// 是否为特殊串口（Mark/Space 奇偶校验模式）。
    pub is_special: bool,
    /// 该串口下所有设备的配置列表。
    pub devices: Vec<DeviceConfig>,
    /// 串口通信状态。
    pub status: bool,
}

impl SerialPortConfig {
    /// 创建新的串口配置。
    pub fn new(
        port_number: String,
        baud_rate: u32,
        is_special: bool,
        devices: Vec<DeviceConfig>,
    ) -> Self {
        Self {
            port_number,
            baud_rate,
            is_special,
            devices,
            status: true,
        }
    }

    /// 从 CSV 配置头创建（初始无设备）。
    pub fn from_csv_config(conf: &csv_parser::Config) -> Self {
        Self::new(
            conf.com.clone(),
            conf.baud_rate,
            conf.is_special,
            Vec::new(),
        )
    }

    /// 生成该串口的初始运行时状态快照。
    pub fn to_runtime_state(&self) -> PortRuntimeState {
        let device_status: HashMap<u8, bool> = self
            .devices
            .iter()
            .map(|d| (d.config.device_id, true))
            .collect();

        PortRuntimeState {
            port_number: self.port_number.clone(),
            status: self.status,
            device_status,
        }
    }
}

/// 根据 CSV 点表记录直接构建类型匹配的全零值映射。
///
/// 不再通过按 `data_len` 构造虚拟字节数组再调用 `protocol::parse_status` 来生成零值，
/// 避免在 `data_len == protocol Len`（状态区长度为 `Len + 1` 字节）时静默丢失最后一字节上的点位。
pub(crate) fn zero_values_for_records(records: &[Record]) -> HashMap<String, Value> {
    let mut values = HashMap::with_capacity(records.len());
    for record in records {
        let value = match normalize_data_type(record.type_.trim()) {
            Some(CalcDataType::UInt) => Value::UInt(0),
            Some(CalcDataType::Bool) => Value::Bool(false),
            Some(CalcDataType::Float) => Value::Float(0.0),
            Some(CalcDataType::Double) => Value::Double(0.0),
            None => continue,
        };
        values.insert(record.kks.clone(), value);
    }
    values
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::csv_parser::BitIndex;

    fn make_record(kks: &str, type_: &str, byte_index: u32) -> Record {
        Record {
            kks: kks.to_string(),
            type_: type_.to_string(),
            _f_type: String::new(),
            byte_index,
            bit_index: BitIndex::Single(0),
            _def: 0,
            _max: 0,
            _min: 0,
            byte_order: 0,
        }
    }

    #[test]
    fn zero_values_for_records_maps_all_types_and_preserves_last_byte_points() {
        let records = vec![
            make_record("U_LAST", " uint ", 4),
            make_record("B_LAST", "Boolean", 4),
            make_record("F_LAST", "f32", 4),
            make_record("D_LAST", "double", 4),
            make_record("UNKNOWN", "string", 4),
        ];

        let values = zero_values_for_records(&records);

        assert_eq!(values.get("U_LAST"), Some(&Value::UInt(0)));
        assert_eq!(values.get("B_LAST"), Some(&Value::Bool(false)));
        assert_eq!(values.get("F_LAST"), Some(&Value::Float(0.0)));
        assert_eq!(values.get("D_LAST"), Some(&Value::Double(0.0)));
        assert!(!values.contains_key("UNKNOWN"));
    }
}
