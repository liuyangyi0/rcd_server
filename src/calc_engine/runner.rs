//! 跨多次设备广播维护变量累加表，并按需执行公式的运行器。
//!
//! 将原先埋在 OPC UA 闭包里的 `global_vars` HashMap 提出来，使公式求值
//! 过程脱离 OPC UA 依赖，从而可独立单元测试。

use std::collections::{HashMap, HashSet};
use std::sync::Arc;

use crate::calc_engine::engine::CalcEngine;
use crate::calc_engine::evaluator::EvalValue;
use crate::model::{DeviceStatus, Value};

fn eval_value_same(a: &EvalValue, b: &EvalValue) -> bool {
    match (a, b) {
        (EvalValue::Int(x), EvalValue::Int(y)) => x == y,
        (EvalValue::Bool(x), EvalValue::Bool(y)) => x == y,
        (EvalValue::Float(x), EvalValue::Float(y)) => x.to_bits() == y.to_bits(),
        _ => false,
    }
}

fn value_same(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::UInt(x), Value::UInt(y)) => x == y,
        (Value::Bool(x), Value::Bool(y)) => x == y,
        (Value::Float(x), Value::Float(y)) => x.to_bits() == y.to_bits(),
        (Value::Double(x), Value::Double(y)) => x.to_bits() == y.to_bits(),
        _ => false,
    }
}

/// 计算点对外发布的质量语义。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CalcQuality {
    Good,
    WaitingForInitialData,
    NoCommunication,
}

/// 持有 [`CalcEngine`] 与全局变量累加器的运行器。
///
/// 每次收到 [`DeviceStatus`] 时：
/// 1. 仅合入公式实际依赖的基础变量 `(kks, value)`（避免无关点位膨胀内存）；
/// 2. 追踪每台 `(com, device_id)` 上报过的必需变量，若后续帧漏报则将对应输入标为无效；
/// 3. 若所有依赖变量的值和质量均未变化，则直接复用上次计算结果，避免无意义重算。
pub struct CalcRunner {
    engine: Arc<CalcEngine>,
    rule_base_deps: HashMap<String, Vec<String>>,
    global_vars: HashMap<String, EvalValue>,
    valid_vars: HashMap<String, bool>,
    waiting_vars: HashSet<String>,
    device_keys: HashMap<(String, u8), HashSet<String>>,
    key_owner: HashMap<String, (String, u8)>,
    last_results: Option<Vec<(String, Value, bool)>>,
    last_published: Option<Vec<(String, Value, CalcQuality)>>,
}

impl CalcRunner {
    pub fn new(engine: Arc<CalcEngine>) -> Self {
        let mut rule_base_deps: HashMap<String, Vec<String>> = HashMap::new();
        for (output, direct_deps) in engine.output_dependencies() {
            let mut deps = HashSet::new();
            for dep in direct_deps {
                if let Some(upstream) = rule_base_deps.get(dep) {
                    deps.extend(upstream.iter().cloned());
                } else {
                    deps.insert(dep.clone());
                }
            }
            rule_base_deps.insert(output.to_string(), deps.into_iter().collect());
        }
        Self {
            engine,
            rule_base_deps,
            global_vars: HashMap::new(),
            valid_vars: HashMap::new(),
            waiting_vars: HashSet::new(),
            device_keys: HashMap::new(),
            key_owner: HashMap::new(),
            last_results: None,
            last_published: None,
        }
    }

    /// 清空已有累加表，并用一批最新设备状态重建计算上下文。
    pub fn rebuild_from_statuses(&mut self, statuses: &[DeviceStatus]) -> Vec<(String, Value)> {
        self.rebuild_from_statuses_with_quality(statuses)
            .into_iter()
            .map(|(kks, value, _valid)| (kks, value))
            .collect()
    }

    /// 重建计算上下文，并返回每个计算点是否由完整有效的输入得到。
    pub fn rebuild_from_statuses_with_quality(
        &mut self,
        statuses: &[DeviceStatus],
    ) -> Vec<(String, Value, bool)> {
        let all_cached: HashSet<(String, u8)> = statuses
            .iter()
            .map(|s| (s.com.clone(), s.device_id))
            .collect();
        self.seed_statuses(statuses, &all_cached);
        if self.engine.is_empty() {
            return Vec::new();
        }
        let results = self.run_with_quality();
        self.last_results = Some(results.clone());
        let published = results
            .iter()
            .map(|(kks, val, valid)| (kks.clone(), val.clone(), self.classify_quality(kks, *valid)))
            .collect();
        self.last_published = Some(published);
        results
    }

    /// 用启动基线与已缓存设备集合重建计算上下文，区分尚未首采的依赖（`WaitingForInitialData`）
    /// 与确认通信失败的依赖（`NoCommunication`）。
    pub fn rebuild_from_initial_statuses(
        &mut self,
        statuses: &[DeviceStatus],
        cached_keys: &HashSet<(String, u8)>,
    ) -> Vec<(String, Value, CalcQuality)> {
        self.seed_statuses(statuses, cached_keys);
        if self.engine.is_empty() {
            return Vec::new();
        }
        let raw = self.run_with_quality();
        self.last_results = Some(raw.clone());
        let published: Vec<(String, Value, CalcQuality)> = raw
            .into_iter()
            .map(|(kks, val, valid)| {
                let quality = self.classify_quality(&kks, valid);
                (kks, val, quality)
            })
            .collect();
        self.last_published = Some(published.clone());
        published
    }

    fn seed_statuses(&mut self, statuses: &[DeviceStatus], cached_keys: &HashSet<(String, u8)>) {
        self.global_vars.clear();
        self.valid_vars.clear();
        self.waiting_vars.clear();
        self.device_keys.clear();
        self.key_owner.clear();
        self.last_results = None;
        self.last_published = None;
        if self.engine.is_empty() {
            return;
        }
        let required = self.engine.required_base_variable_set();
        for status in statuses {
            let device_key = (status.com.clone(), status.device_id);
            let is_cached = cached_keys.contains(&device_key);
            let valid = is_cached && status.com_status && status.device_status;
            let mut owned_any = false;
            for (kks, val) in &status.value {
                if !required.contains(kks) {
                    continue;
                }
                owned_any = true;
                self.global_vars
                    .insert(kks.clone(), EvalValue::from_model_value(val));
                self.valid_vars.insert(kks.clone(), valid);
                if !is_cached {
                    self.waiting_vars.insert(kks.clone());
                }
                self.key_owner.insert(kks.clone(), device_key.clone());
            }
            if owned_any {
                let owned = self.device_keys.entry(device_key).or_default();
                for kks in status.value.keys() {
                    if required.contains(kks) {
                        owned.insert(kks.clone());
                    }
                }
            }
        }
    }

    fn classify_quality(&self, kks_calc: &str, valid: bool) -> CalcQuality {
        if valid {
            return CalcQuality::Good;
        }
        let Some(deps) = self.rule_base_deps.get(kks_calc) else {
            return CalcQuality::NoCommunication;
        };
        let mut has_waiting = false;
        for dep in deps {
            if self.waiting_vars.contains(dep) {
                has_waiting = true;
            } else if !self.valid_vars.contains_key(dep)
                || self.valid_vars.get(dep) == Some(&false)
            {
                return CalcQuality::NoCommunication;
            }
        }
        if has_waiting {
            CalcQuality::WaitingForInitialData
        } else {
            CalcQuality::NoCommunication
        }
    }

    fn apply_status_update(&mut self, status: &DeviceStatus) -> bool {
        let required = self.engine.required_base_variable_set();
        let valid = status.com_status && status.device_status;
        let device_key = (status.com.clone(), status.device_id);
        let mut changed = false;
        let mut present_required: Vec<&String> = Vec::new();

        for (kks, val) in &status.value {
            if !required.contains(kks) {
                continue;
            }
            present_required.push(kks);
            if self.waiting_vars.remove(kks) {
                changed = true;
            }
            let next_val = EvalValue::from_model_value(val);
            let value_changed = self
                .global_vars
                .get(kks)
                .is_none_or(|prev| !eval_value_same(prev, &next_val));
            if value_changed {
                self.global_vars.insert(kks.clone(), next_val);
                changed = true;
            }
            if self.valid_vars.get(kks) != Some(&valid) {
                self.valid_vars.insert(kks.clone(), valid);
                changed = true;
            }
            self.key_owner.insert(kks.clone(), device_key.clone());
        }

        if let Some(prev_keys) = self.device_keys.get(&device_key) {
            for old_kks in prev_keys {
                if !status.value.contains_key(old_kks)
                    && self.key_owner.get(old_kks) == Some(&device_key)
                {
                    if self.waiting_vars.remove(old_kks) {
                        changed = true;
                    }
                    if self.valid_vars.get(old_kks) != Some(&false) {
                        self.valid_vars.insert(old_kks.clone(), false);
                        changed = true;
                    }
                }
            }
        }

        if !present_required.is_empty() {
            let owned = self.device_keys.entry(device_key).or_default();
            for kks in present_required {
                owned.insert(kks.clone());
            }
        }

        changed
    }

    /// 处理一次设备状态更新，返回本轮所有公式的计算结果。
    ///
    /// 空引擎情况下返回空 `Vec`，不进行任何累加，避免无谓分配。
    pub fn on_update(&mut self, status: &DeviceStatus) -> Vec<(String, Value)> {
        self.on_update_with_quality(status)
            .into_iter()
            .map(|(kks, value, _valid)| (kks, value))
            .collect()
    }

    /// 处理设备状态更新，并返回计算值及其输入有效性。
    pub fn on_update_with_quality(&mut self, status: &DeviceStatus) -> Vec<(String, Value, bool)> {
        if self.engine.is_empty() {
            return Vec::new();
        }
        let changed = self.apply_status_update(status);

        if !changed {
            if let Some(cached) = &self.last_results {
                return cached.clone();
            }
        }

        let results = self.run_with_quality();
        self.last_results = Some(results.clone());
        let published = results
            .iter()
            .map(|(kks, val, valid)| (kks.clone(), val.clone(), self.classify_quality(kks, *valid)))
            .collect();
        self.last_published = Some(published);
        results
    }

    /// 增量处理设备状态更新：仅返回相对上次发布结果发生值或质量变化的计算点，
    /// 避免每帧全量重写未变化的 OPC UA 计算节点，并保留未首采依赖的 `WaitingForInitialData` 语义。
    pub fn on_update_delta(&mut self, status: &DeviceStatus) -> Vec<(String, Value, CalcQuality)> {
        if self.engine.is_empty() {
            return Vec::new();
        }
        let changed = self.apply_status_update(status);
        if !changed && self.last_published.is_some() {
            return Vec::new();
        }

        let raw = self.run_with_quality();
        self.last_results = Some(raw.clone());
        let next_published: Vec<(String, Value, CalcQuality)> = raw
            .into_iter()
            .map(|(kks, val, valid)| {
                let quality = self.classify_quality(&kks, valid);
                (kks, val, quality)
            })
            .collect();

        let delta = match &self.last_published {
            Some(prev) => next_published
                .iter()
                .zip(prev.iter())
                .filter(|((nk, nv, nq), (pk, pv, pq))| {
                    nk != pk || !value_same(nv, pv) || nq != pq
                })
                .map(|(next, _)| next.clone())
                .collect(),
            None => next_published.clone(),
        };
        self.last_published = Some(next_published);
        delta
    }

    fn run_with_quality(&self) -> Vec<(String, Value, bool)> {
        self.engine
            .run_cycle_with_quality(&self.global_vars, &self.valid_vars)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::calc_engine::config::CalcRule;

    fn make_rule(kks: &str, dtype: &str, expr: &str) -> CalcRule {
        CalcRule {
            kks_calc: kks.to_string(),
            data_type: dtype.to_string(),
            expression: expr.to_string(),
            max_limit: f64::MAX,
            min_limit: f64::MIN,
            default_value: 0.0,
        }
    }

    fn status(com: &str, device_id: u8, pairs: &[(&str, Value)]) -> DeviceStatus {
        DeviceStatus {
            id: 1,
            device_id,
            com: com.to_string(),
            com_status: true,
            device_status: true,
            value: pairs
                .iter()
                .map(|(k, v)| (k.to_string(), v.clone()))
                .collect(),
            raw_data: vec![],
        }
    }

    #[test]
    fn on_update_computes_simple_formula() {
        let engine = CalcEngine::new(vec![make_rule("out", "float", "a + 1")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let results = runner.on_update(&status("COM1", 1, &[("a", Value::Float(5.0))]));

        assert_eq!(results.len(), 1);
        assert_eq!(results[0], ("out".to_string(), Value::Float(6.0)));
    }

    #[test]
    fn empty_engine_returns_empty_no_accumulation() {
        let engine = CalcEngine::new(vec![]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));
        assert!(runner
            .on_update(&status("COM1", 1, &[("a", Value::UInt(10))]))
            .is_empty());
    }

    #[test]
    fn cross_device_formula_accumulates_vars() {
        // total = a + b，a 和 b 来自不同设备的两次广播
        let engine = CalcEngine::new(vec![make_rule("total", "uint", "a + b")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        // 第 1 次只带 a，b 缺失 → 公式 Fail-Fast 回退到 default_value(0)
        let r1 = runner.on_update(&status("COM1", 1, &[("a", Value::UInt(3))]));
        assert_eq!(r1[0].1, Value::UInt(0));

        // 第 2 次带 b，a 仍在累加表里 → total = 3 + 7 = 10
        let r2 = runner.on_update(&status("COM2", 2, &[("b", Value::UInt(7))]));
        assert_eq!(r2[0].1, Value::UInt(10));
    }

    #[test]
    fn later_update_overrides_earlier_same_kks() {
        let engine = CalcEngine::new(vec![make_rule("out", "uint", "a + 1")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        runner.on_update(&status("COM1", 1, &[("a", Value::UInt(1))]));
        let r = runner.on_update(&status("COM1", 1, &[("a", Value::UInt(100))]));
        assert_eq!(r[0].1, Value::UInt(101));
    }

    #[test]
    fn rebuild_from_statuses_resets_old_variables() {
        let engine = CalcEngine::new(vec![make_rule("total", "uint", "a + b")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let r1 = runner.rebuild_from_statuses(&[
            status("COM1", 1, &[("a", Value::UInt(3))]),
            status("COM2", 2, &[("b", Value::UInt(7))]),
        ]);
        assert_eq!(r1[0].1, Value::UInt(10));

        let r2 = runner.rebuild_from_statuses(&[status("COM1", 1, &[("a", Value::UInt(3))])]);
        assert_eq!(r2[0].1, Value::UInt(0));
    }

    #[test]
    fn offline_input_marks_dependent_calculation_invalid_until_recovery() {
        let engine = CalcEngine::new(vec![make_rule("out", "uint", "a + 1")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));
        let mut offline = status("COM1", 1, &[("a", Value::UInt(0))]);
        offline.device_status = false;

        let failed = runner.on_update_with_quality(&offline);
        assert_eq!(failed[0], ("out".to_string(), Value::UInt(1), false));

        let recovered = runner.on_update_with_quality(&status("COM1", 1, &[("a", Value::UInt(5))]));
        assert_eq!(recovered[0], ("out".to_string(), Value::UInt(6), true));
    }

    #[test]
    fn unused_if_branch_does_not_invalidate_deterministic_output() {
        let engine =
            CalcEngine::new(vec![make_rule("out", "uint", "IF(ready == 0, 4, sl3)")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));
        runner.on_update_with_quality(&status("COM1", 1, &[("ready", Value::UInt(0))]));
        let mut offline_sl3 = status("COM2", 2, &[("sl3", Value::UInt(99))]);
        offline_sl3.device_status = false;

        let result = runner.on_update_with_quality(&offline_sl3);

        assert_eq!(result[0], ("out".to_string(), Value::UInt(4), true));
    }

    #[test]
    fn filters_irrelevant_variables_and_reuses_cached_results_on_unchanged_inputs() {
        let engine = CalcEngine::new(vec![make_rule("out", "uint", "a + 1")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let r1 = runner.on_update_with_quality(&status(
            "COM1",
            1,
            &[("a", Value::UInt(5)), ("unused_1", Value::UInt(99))],
        ));
        assert_eq!(r1, vec![("out".to_string(), Value::UInt(6), true)]);
        assert_eq!(runner.global_vars.len(), 1);
        assert!(runner.global_vars.contains_key("a"));

        // 无关设备更新不应膨胀内存，且返回一致结果
        let r2 = runner.on_update_with_quality(&status("COM2", 2, &[("unused_2", Value::UInt(7))]));
        assert_eq!(r2, r1);
        assert_eq!(runner.global_vars.len(), 1);
        assert!(!runner.device_keys.contains_key(&("COM2".to_string(), 2)));
    }

    #[test]
    fn omitted_required_key_from_same_device_marks_output_invalid_until_restored() {
        let engine = CalcEngine::new(vec![make_rule("out", "uint", "a + b")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let r1 = runner.on_update_with_quality(&status(
            "COM1",
            1,
            &[("a", Value::UInt(3)), ("b", Value::UInt(4))],
        ));
        assert_eq!(r1, vec![("out".to_string(), Value::UInt(7), true)]);

        // 同一设备短帧/空帧漏报 b → b 质量置为 false，触发计算结果降质
        let r2 = runner.on_update_with_quality(&status("COM1", 1, &[("a", Value::UInt(3))]));
        assert_eq!(r2, vec![("out".to_string(), Value::UInt(7), false)]);

        // 恢复后重新回到 valid = true
        let r3 = runner.on_update_with_quality(&status(
            "COM1",
            1,
            &[("a", Value::UInt(3)), ("b", Value::UInt(4))],
        ));
        assert_eq!(r3, vec![("out".to_string(), Value::UInt(7), true)]);
    }

    #[test]
    fn rebuild_clears_device_key_ownership() {
        let engine = CalcEngine::new(vec![make_rule("out", "uint", "a + 1")]).unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        runner.on_update_with_quality(&status("COM1", 1, &[("a", Value::UInt(5))]));
        assert!(runner.device_keys.contains_key(&("COM1".to_string(), 1)));

        let rebuilt = runner.rebuild_from_statuses_with_quality(&[status(
            "COM2",
            2,
            &[("a", Value::UInt(8))],
        )]);
        assert_eq!(rebuilt, vec![("out".to_string(), Value::UInt(9), true)]);
        assert!(!runner.device_keys.contains_key(&("COM1".to_string(), 1)));

        // COM1 空帧不再影响已被 COM2 接管的变量 a
        let after = runner.on_update_with_quality(&status("COM1", 1, &[]));
        assert_eq!(after, vec![("out".to_string(), Value::UInt(9), true)]);
    }

    #[test]
    fn incremental_delta_skips_unchanged_outputs_and_preserves_waiting_until_dependency_reports() {
        let engine = CalcEngine::new(vec![
            make_rule("out_a", "uint", "a + 1"),
            make_rule("out_b", "uint", "b + 1"),
        ])
        .unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let mut base_a = status("COM1", 1, &[("a", Value::UInt(0))]);
        base_a.com_status = false;
        base_a.device_status = false;
        let mut base_b = status("COM2", 2, &[("b", Value::UInt(0))]);
        base_b.com_status = false;
        base_b.device_status = false;

        let initial = runner.rebuild_from_initial_statuses(&[base_a, base_b], &HashSet::new());
        assert_eq!(
            initial,
            vec![
                (
                    "out_a".to_string(),
                    Value::UInt(1),
                    CalcQuality::WaitingForInitialData
                ),
                (
                    "out_b".to_string(),
                    Value::UInt(1),
                    CalcQuality::WaitingForInitialData
                ),
            ]
        );

        // Unrelated device update must produce zero calc delta updates.
        assert!(runner
            .on_update_delta(&status("COM3", 3, &[("x", Value::UInt(99))]))
            .is_empty());

        // Device 2 reports first valid frame: only out_b changes; out_a stays WaitingForInitialData (not emitted as BadNoCommunication).
        let d1 = runner.on_update_delta(&status("COM2", 2, &[("b", Value::UInt(10))]));
        assert_eq!(
            d1,
            vec![("out_b".to_string(), Value::UInt(11), CalcQuality::Good)]
        );

        // Duplicate Device 2 frame produces zero calc delta updates.
        assert!(runner
            .on_update_delta(&status("COM2", 2, &[("b", Value::UInt(10))]))
            .is_empty());

        // Device 1 actually fails communication: out_a transitions from WaitingForInitialData -> NoCommunication.
        let mut dev1_offline = status("COM1", 1, &[("a", Value::UInt(0))]);
        dev1_offline.device_status = false;
        let d2 = runner.on_update_delta(&dev1_offline);
        assert_eq!(
            d2,
            vec![(
                "out_a".to_string(),
                Value::UInt(1),
                CalcQuality::NoCommunication
            )]
        );

        // Repeated Device 1 offline frame produces zero calc delta updates.
        assert!(runner.on_update_delta(&dev1_offline).is_empty());

        // Device 1 recovers: only out_a transitions to Good.
        let d3 = runner.on_update_delta(&status("COM1", 1, &[("a", Value::UInt(5))]));
        assert_eq!(
            d3,
            vec![("out_a".to_string(), Value::UInt(6), CalcQuality::Good)]
        );
    }

    #[test]
    fn unconfigured_base_variable_reports_no_communication_not_waiting() {
        let engine = CalcEngine::new(vec![
            make_rule("out_missing", "uint", "missing_kks + 1"),
            make_rule("out_mixed", "uint", "a + missing_kks"),
            make_rule("out_waiting", "uint", "a + 1"),
        ])
        .unwrap();
        let mut runner = CalcRunner::new(Arc::new(engine));

        let mut base_a = status("COM1", 1, &[("a", Value::UInt(0))]);
        base_a.com_status = false;
        base_a.device_status = false;

        let initial = runner.rebuild_from_initial_statuses(&[base_a], &HashSet::new());
        assert_eq!(
            initial,
            vec![
                (
                    "out_missing".to_string(),
                    Value::UInt(0),
                    CalcQuality::NoCommunication
                ),
                (
                    "out_mixed".to_string(),
                    Value::UInt(0),
                    CalcQuality::NoCommunication
                ),
                (
                    "out_waiting".to_string(),
                    Value::UInt(1),
                    CalcQuality::WaitingForInitialData
                ),
            ]
        );

        let d1 = runner.on_update_delta(&status("COM1", 1, &[("a", Value::UInt(5))]));
        assert_eq!(
            d1,
            vec![("out_waiting".to_string(), Value::UInt(6), CalcQuality::Good)]
        );
    }
}
