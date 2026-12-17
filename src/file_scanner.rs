//! 文件扫描模块。
//!
//! 扫描指定目录，返回文件名匹配正则表达式的文件路径列表。

use std::fs;
use std::io;
use std::path::{Path, PathBuf};

use log::warn;
use regex::Regex;

/// 扫描 `directory` 下所有文件名匹配 `pattern` 的文件，返回按路径排序的列表。
///
/// # 参数
/// - `directory` - 要扫描的目录路径。
/// - `pattern`   - 正则表达式字符串（匹配文件名）。
pub fn read_and_process_files(directory: &Path, pattern: &str) -> io::Result<Vec<PathBuf>> {
    let re = Regex::new(pattern).map_err(|e| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            format!("无效的正则表达式: {}", e),
        )
    })?;
    let mut matched_files = Vec::new();

    for entry in fs::read_dir(directory)? {
        let path = match entry {
            Ok(e) => e.path(),
            Err(e) => {
                warn!("读取目录 {:?} 中的条目失败: {}", directory, e);
                continue;
            }
        };
        if is_matching_file(&path, &re) {
            matched_files.push(path);
        }
    }

    matched_files.sort();
    Ok(matched_files)
}

/// 判断路径是否为文件且文件名匹配正则。
fn is_matching_file(path: &Path, regex: &Regex) -> bool {
    path.is_file()
        && path
            .file_name()
            .and_then(|n| n.to_str())
            .is_some_and(|name| regex.is_match(name))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn read_and_process_files_returns_deterministically_sorted_matches() {
        let dir = tempfile::tempdir().expect("创建临时目录");
        for name in ["rcd_c.csv", "rcd_a.csv", "rcd_b.csv", "other.csv"] {
            fs::write(dir.path().join(name), "").expect("写入测试文件");
        }
        fs::create_dir(dir.path().join("rcd_dir.csv")).expect("创建同名子目录");

        let matched = read_and_process_files(dir.path(), r"^rcd.*\.csv$").expect("扫描目录");
        let names: Vec<String> = matched
            .iter()
            .map(|p| p.file_name().unwrap().to_string_lossy().into_owned())
            .collect();
        assert_eq!(names, vec!["rcd_a.csv", "rcd_b.csv", "rcd_c.csv"]);
    }

    #[test]
    fn read_and_process_files_rejects_invalid_regex() {
        let dir = tempfile::tempdir().expect("创建临时目录");
        let err = read_and_process_files(dir.path(), "[unclosed").unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidInput);
    }
}
