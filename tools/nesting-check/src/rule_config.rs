//! 读取 calc.toml、解析表达式变量、构建规则引用图并计算最长链条。
//!
//! 复用 `rcd_server::calc_engine` 的 tokenizer / parser，确保表达式语义
//! 与主项目 100% 一致（包括对数字开头的 KKS 标识符的支持）。

use std::collections::{HashMap, HashSet, VecDeque};
use std::fs;
use std::path::Path;

use anyhow::Context;
use rcd_server::calc_engine::config::{normalize_data_type, CalcRule};
use rcd_server::calc_engine::parser::{extract_variables as parser_extract, parse};
use rcd_server::calc_engine::tokenizer::tokenize;
use rcd_server::csv_parser::Config as CsvConfig;
use serde::Deserialize;

use crate::metrics::{GlobalSummary, RuleReport};

#[derive(Deserialize, Debug, Default)]
struct StateInputEntry {
    #[serde(default)]
    name: String,
}

#[derive(Deserialize, Debug, Default)]
struct CalcFile {
    #[serde(default)]
    rules: Vec<CalcRule>,
    #[serde(default)]
    state_inputs: Vec<StateInputEntry>,
}

fn load_calc_file(path: &Path) -> anyhow::Result<CalcFile> {
    if !path.is_file() {
        anyhow::bail!("calc.toml 文件不存在或不是文件: {}", path.display());
    }
    let content = fs::read_to_string(path).with_context(|| format!("读取 {:?} 失败", path))?;
    toml::from_str(&content).with_context(|| format!("解析 {:?} TOML 失败", path))
}

fn collect_state_input_names(entries: &[StateInputEntry]) -> HashSet<String> {
    entries
        .iter()
        .filter(|entry| !entry.name.trim().is_empty())
        .map(|entry| entry.name.clone())
        .collect()
}

/// 加载结果：每条规则的报告 + 全局摘要。
pub struct AnalyzeResult {
    pub reports: Vec<RuleReport>,
    pub summary: GlobalSummary,
}

/// CSV 交叉校验索引。
///
/// - `real_kks` 只包含 CSV 真实数据点名 (`Pre + KKS`)，用于判断 `kks_calc` 是否与采集点重名。
/// - `match_names` 仅包含运行期真实可识别的 CSV 点名 (`Pre + KKS`)；不再静默放行
///   `COM_DeviceID_PreKKS` 派生别名（Rust 下级与 Go 中央计算运行期均不识别该别名）。
/// - `non_runtime_aliases` 记录 `COM_DeviceID_PreKKS -> 真实 KKS`，用于精准告警提示。
#[derive(Debug, Clone, Default)]
pub struct CsvCrossCheckIndex {
    pub real_kks: HashSet<String>,
    pub match_names: HashSet<String>,
    pub non_runtime_aliases: HashMap<String, String>,
    pub total_records: usize,
}

/// 从指定路径加载 calc.toml，返回每条规则的分析报告。
pub fn load_and_analyze(path: &Path) -> anyhow::Result<AnalyzeResult> {
    let cfg = load_calc_file(path)?;
    let state_inputs = collect_state_input_names(&cfg.state_inputs);
    let lines = read_rule_lines(path).unwrap_or_default();
    Ok(analyze_rules_with_state_inputs(
        cfg.rules,
        &state_inputs,
        None,
        &lines,
    ))
}

/// 加载 calc.toml + CSV 目录，返回每条规则的分析报告（含交叉校验）。
pub fn load_and_analyze_with_csv(
    calc_path: &Path,
    csv_index: &CsvCrossCheckIndex,
) -> anyhow::Result<AnalyzeResult> {
    let cfg = load_calc_file(calc_path)?;
    let state_inputs = collect_state_input_names(&cfg.state_inputs);
    let lines = read_rule_lines(calc_path).unwrap_or_default();
    Ok(analyze_rules_with_state_inputs(
        cfg.rules,
        &state_inputs,
        Some(csv_index),
        &lines,
    ))
}

/// 扫描 calc.toml 文本，返回每个 `[[rules]]` 块的起始行号（1-based）。
/// 顺序与 toml 反序列化得到的 `rules` 数组一致。
fn read_rule_lines(path: &Path) -> Option<Vec<usize>> {
    let content = fs::read_to_string(path).ok()?;
    let lines = content
        .lines()
        .enumerate()
        .filter_map(|(i, line)| {
            let trimmed = line.trim_start();
            // 排除注释行；`[[rules]]` 必须为一行的有效起始（toml 数组表头格式）
            if !trimmed.starts_with('#') && trimmed.starts_with("[[rules]]") {
                Some(i + 1)
            } else {
                None
            }
        })
        .collect();
    Some(lines)
}

/// 扫描指定目录第一层中的 `rcd*.csv`，返回 CSV 交叉校验索引。
///
/// 这里必须与主程序 `read_and_process_files` 保持一致：不递归扫描子目录。
pub fn scan_csv_dir(dir: &Path) -> anyhow::Result<CsvCrossCheckIndex> {
    use rcd_server::csv_parser::parse_csv;
    use rcd_server::file_scanner::read_and_process_files;

    let files = read_and_process_files(dir, r"^rcd.*\.csv$")
        .with_context(|| format!("扫描目录失败: {:?}", dir))?;
    if files.is_empty() {
        anyhow::bail!(
            "未找到 rcd*.csv（只扫描当前目录，不扫描子目录；与主程序一致）: {}",
            dir.display()
        );
    }

    let mut index = CsvCrossCheckIndex::default();
    let mut errors = Vec::new();
    for f in files {
        match parse_csv(&f) {
            Ok((conf, recs)) => {
                for r in recs {
                    let kks = r.kks;
                    if let Some(scoped) = scoped_csv_variable_name(&conf, &kks) {
                        if scoped != kks {
                            index
                                .non_runtime_aliases
                                .entry(scoped)
                                .or_insert_with(|| kks.clone());
                        }
                    }
                    index.real_kks.insert(kks.clone());
                    index.match_names.insert(kks);
                    index.total_records += 1;
                }
            }
            Err(e) => errors.push(format!("{:?}: {}", f, e)),
        }
    }
    // 若某条真实 CSV 点名恰好与派生别名相同，则以真实点名为准，不误标为非运行期别名。
    index
        .non_runtime_aliases
        .retain(|alias, _| !index.real_kks.contains(alias));
    if !errors.is_empty() {
        anyhow::bail!("CSV 解析失败：{}", errors.join("；"));
    }
    Ok(index)
}

fn scoped_csv_variable_name(conf: &CsvConfig, kks: &str) -> Option<String> {
    let port = normalize_port_name(&conf.com)?;
    Some(format!("{}_{}_{}", port, conf.device_id, kks))
}

fn normalize_port_name(com: &str) -> Option<String> {
    let trimmed = com.trim();
    if trimmed.is_empty() {
        return None;
    }
    let last = trimmed
        .rsplit(['/', '\\'])
        .find(|part| !part.is_empty())
        .unwrap_or(trimmed);
    let normalized: String = last
        .chars()
        .filter_map(|ch| {
            if ch.is_ascii_alphanumeric() || ch == '_' {
                Some(ch)
            } else if ch == '-' {
                Some('_')
            } else {
                None
            }
        })
        .collect();
    (!normalized.is_empty()).then_some(normalized)
}

struct PrelimRule {
    rule: CalcRule,
    deps: Vec<String>,
    compile_error: Option<String>,
    data_type_invalid: bool,
    limits_inconsistent: bool,
    is_self_ref: bool,
}

#[cfg(test)]
fn analyze_rules(
    raw: Vec<CalcRule>,
    csv_index: Option<&CsvCrossCheckIndex>,
    source_lines: &[usize],
) -> AnalyzeResult {
    analyze_rules_with_state_inputs(raw, &HashSet::new(), csv_index, source_lines)
}

fn analyze_rules_with_state_inputs(
    raw: Vec<CalcRule>,
    state_inputs: &HashSet<String>,
    csv_index: Option<&CsvCrossCheckIndex>,
    source_lines: &[usize],
) -> AnalyzeResult {
    // 1) 与 `rcd_server::calc_engine::CalcEngine::new` 100% 对齐：
    //    校验 kks_calc 非空、data_type（含别名）、数值字段有限性、上下限关系与表达式语法。
    let raw_name_set: HashSet<String> = raw
        .iter()
        .filter(|r| !r.kks_calc.trim().is_empty())
        .map(|r| r.kks_calc.clone())
        .collect();

    // 重复 kks_calc 检测（忽略空白 kks_calc）
    let mut seen_count: HashMap<String, usize> = HashMap::new();
    for r in &raw {
        if !r.kks_calc.trim().is_empty() {
            *seen_count.entry(r.kks_calc.clone()).or_default() += 1;
        }
    }

    let prelim: Vec<PrelimRule> = raw
        .into_iter()
        .map(|r| {
            let empty_kks = r.kks_calc.trim().is_empty();
            let data_type_invalid = normalize_data_type(&r.data_type).is_none();
            let non_finite_numeric = !r.max_limit.is_finite()
                || !r.min_limit.is_finite()
                || !r.default_value.is_finite();
            let limits_inconsistent = r.min_limit > r.max_limit;
            let (deps, expr_err) = extract_variables_via_engine(&r.expression);
            let is_self_ref = !empty_kks && deps.iter().any(|v| v == &r.kks_calc);

            let mut compile_errors = Vec::new();
            if empty_kks {
                compile_errors.push("输出变量名 kks_calc 不能为空".to_string());
            }
            if non_finite_numeric {
                compile_errors.push(format!(
                    "上下限或默认值必须为有限数: min={}, max={}, default={}",
                    r.min_limit, r.max_limit, r.default_value
                ));
            }
            if let Some(err) = expr_err {
                compile_errors.push(err);
            }
            let compile_error = if compile_errors.is_empty() {
                None
            } else {
                Some(compile_errors.join("；"))
            };

            PrelimRule {
                rule: r,
                deps,
                compile_error,
                data_type_invalid,
                limits_inconsistent,
                is_self_ref,
            }
        })
        .collect();

    // 主引擎按配置顺序编译，每条通过 compile_rule 的规则才进入 compiled，
    // 且重复 kks_calc 采用 first-wins（首个有效规则生效，后续同名规则跳过）。
    let mut active_idx_by_name: HashMap<String, usize> = HashMap::new();
    let mut active_indices_ordered: Vec<usize> = Vec::new();
    let mut active_indices: HashSet<usize> = HashSet::new();
    for (idx, p) in prelim.iter().enumerate() {
        let valid_for_compile = p.compile_error.is_none()
            && !p.data_type_invalid
            && !p.limits_inconsistent
            && !p.is_self_ref;
        if !valid_for_compile {
            continue;
        }
        if active_idx_by_name.contains_key(&p.rule.kks_calc) {
            continue;
        }
        active_idx_by_name.insert(p.rule.kks_calc.clone(), idx);
        active_indices_ordered.push(idx);
        active_indices.insert(idx);
    }

    let topology_skipped = find_topology_skipped(&prelim, &active_indices_ordered);

    // 主引擎只会输出通过编译、去重（first-wins）与拓扑排序的规则。
    // 后续“基础变量”判断必须基于最终仍会输出的规则集合，避免无效/跳过规则污染 surviving_names。
    let surviving_names: HashSet<String> = active_indices_ordered
        .iter()
        .filter(|idx| !topology_skipped.contains(*idx))
        .map(|&idx| prelim[idx].rule.kks_calc.clone())
        .collect();

    // 2) 反向依赖映射（按字典序稳定去重）
    let mut dependents_map: HashMap<String, Vec<String>> = HashMap::new();
    for p in &prelim {
        if p.rule.kks_calc.trim().is_empty() {
            continue;
        }
        for d in &p.deps {
            if raw_name_set.contains(d) && d != &p.rule.kks_calc {
                dependents_map
                    .entry(d.clone())
                    .or_default()
                    .push(p.rule.kks_calc.clone());
            }
        }
    }
    for deps in dependents_map.values_mut() {
        deps.sort();
        deps.dedup();
    }

    // 3) 构建有效规则邻接表（first-wins 生效集合），用确定性 Tarjan SCC 检测循环
    let mut adj: HashMap<String, Vec<String>> =
        HashMap::with_capacity(active_indices_ordered.len());
    for &idx in &active_indices_ordered {
        let p = &prelim[idx];
        let mut rule_deps: Vec<String> = p
            .deps
            .iter()
            .filter(|d| active_idx_by_name.contains_key(d.as_str()) && *d != &p.rule.kks_calc)
            .cloned()
            .collect();
        rule_deps.sort();
        rule_deps.dedup();
        adj.insert(p.rule.kks_calc.clone(), rule_deps);
    }
    let cyclic: HashSet<String> = find_cyclic_nodes(&adj);

    // 4) 深度备忘（仅计算最终可运行的有效规则）
    let mut depth_cache: HashMap<String, (usize, Vec<String>)> = HashMap::new();
    for &idx in &active_indices_ordered {
        let rule = &prelim[idx].rule;
        if cyclic.contains(&rule.kks_calc) || topology_skipped.contains(&idx) {
            continue;
        }
        longest_chain(&rule.kks_calc, &adj, &cyclic, &mut depth_cache);
    }

    // 5) 组装 RuleReport
    let mut reports: Vec<RuleReport> = prelim
        .into_iter()
        .enumerate()
        .map(|(idx, p)| {
            let PrelimRule {
                rule,
                deps,
                compile_error: compile_err,
                data_type_invalid,
                limits_inconsistent,
                is_self_ref,
            } = p;
            let is_active = active_indices.contains(&idx);
            let in_cycle = is_active && cyclic.contains(&rule.kks_calc);
            let blocked_by_cycle = is_active && topology_skipped.contains(&idx) && !in_cycle;
            let can_run = is_active && !topology_skipped.contains(&idx);
            let rule_deps: Vec<String> = deps
                .iter()
                .filter(|d| raw_name_set.contains(*d) && *d != &rule.kks_calc)
                .cloned()
                .collect();
            let base_deps: Vec<String> = deps
                .iter()
                .filter(|d| {
                    if can_run {
                        !surviving_names.contains(*d)
                    } else {
                        !raw_name_set.contains(*d)
                    }
                })
                .cloned()
                .collect();
            let (max_chain_depth, chain_example) = if compile_err.is_some() {
                (0, vec![rule.kks_calc.clone()])
            } else if is_self_ref {
                (0, vec![rule.kks_calc.clone(), "…[自引用]".into()])
            } else if data_type_invalid {
                (0, vec![rule.kks_calc.clone(), "…[data_type 非法]".into()])
            } else if limits_inconsistent {
                (0, vec![rule.kks_calc.clone(), "…[上下限矛盾]".into()])
            } else if !is_active {
                (0, vec![rule.kks_calc.clone(), "…[重复被跳过]".into()])
            } else if in_cycle {
                (0, vec![rule.kks_calc.clone(), "…[循环]".into()])
            } else if blocked_by_cycle {
                (0, vec![rule.kks_calc.clone(), "…[依赖循环]".into()])
            } else {
                depth_cache
                    .get(&rule.kks_calc)
                    .cloned()
                    .unwrap_or((0, vec![rule.kks_calc.clone()]))
            };
            let dependents = dependents_map
                .get(&rule.kks_calc)
                .cloned()
                .unwrap_or_default();

            let duplicate_kks = !rule.kks_calc.trim().is_empty()
                && seen_count.get(&rule.kks_calc).copied().unwrap_or(0) > 1;

            let (collides_with_csv, missing_in_csv, non_runtime_aliases) =
                if let Some(csv) = csv_index {
                    let collides = csv.real_kks.contains(&rule.kks_calc);
                    let mut missing = Vec::new();
                    let mut alias_hits = Vec::new();
                    if can_run {
                        for v in &base_deps {
                            if csv.match_names.contains(v.as_str())
                                || state_inputs.contains(v.as_str())
                            {
                                continue;
                            }
                            if let Some(real_kks) = csv.non_runtime_aliases.get(v.as_str()) {
                                alias_hits.push(format!("{} -> {}", v, real_kks));
                            }
                            missing.push(v.clone());
                        }
                    }
                    (collides, missing, alias_hits)
                } else {
                    (false, Vec::new(), Vec::new())
                };

            let source_line = source_lines.get(idx).copied().unwrap_or(0);
            RuleReport {
                name: rule.kks_calc,
                expression: rule.expression,
                data_type: rule.data_type,
                default_value: rule.default_value,
                max_limit: rule.max_limit,
                min_limit: rule.min_limit,
                direct_deps: deps,
                rule_deps,
                base_deps,
                max_chain_depth,
                chain_example,
                dependents,
                in_cycle,
                blocked_by_cycle,
                is_self_ref,
                compile_error: compile_err,
                data_type_invalid,
                limits_inconsistent,
                duplicate_kks,
                collides_with_csv,
                missing_in_csv,
                non_runtime_aliases,
                source_line,
            }
        })
        .collect();

    // 排序：先按名字稳定（GUI 还会按严重度重排）
    reports.sort_by(|a, b| a.name.cmp(&b.name));

    // 6) 全局摘要
    let mut summary = GlobalSummary {
        total_rules: reports.len(),
        state_inputs_count: state_inputs.len(),
        ..Default::default()
    };
    for r in &reports {
        if r.compile_error.is_some() {
            summary.compile_failed += 1;
        }
        if r.in_cycle {
            summary.in_cycle += 1;
        }
        if r.blocked_by_cycle {
            summary.blocked_by_cycle += 1;
        }
        if r.is_self_ref {
            summary.self_ref += 1;
        }
        if r.data_type_invalid {
            summary.data_type_invalid += 1;
        }
        if r.limits_inconsistent {
            summary.limits_inconsistent += 1;
        }
        if r.duplicate_kks {
            summary.duplicate_kks += 1;
        }
    }
    if let Some(csv) = csv_index {
        summary.csv_loaded = true;
        summary.csv_real_kks = csv.real_kks.len();
        summary.csv_match_names = csv.match_names.len();
        summary.csv_collisions = reports.iter().filter(|r| r.collides_with_csv).count();
        summary.non_runtime_alias_vars = reports
            .iter()
            .flat_map(|r| r.non_runtime_aliases.iter())
            .collect::<HashSet<_>>()
            .len();
        summary.base_vars_missing = reports
            .iter()
            .flat_map(|r| r.missing_in_csv.iter())
            .collect::<HashSet<_>>()
            .len();
    }

    AnalyzeResult { reports, summary }
}

/// 用 rcd_server 的 tokenizer + parser 抽取变量，并捕获编译错误。
///
/// 与原始正则方案的区别：
/// - 支持以数字开头的标识符（如 `9CYE91GH201_SL1`），这是真实业务表达式的常态。
/// - 真正 parse 一遍，能检测语法错误（缺括号、`a = b` 这种非法 token 等）。
fn extract_variables_via_engine(expr: &str) -> (Vec<String>, Option<String>) {
    let trimmed = expr.trim();
    if trimmed.is_empty() {
        return (Vec::new(), Some("表达式为空".into()));
    }
    let tokens = match tokenize(trimmed) {
        Ok(t) => t,
        Err(e) => return (Vec::new(), Some(format!("tokenize 失败：{}", e))),
    };
    let ast = match parse(tokens) {
        Ok(a) => a,
        Err(e) => return (Vec::new(), Some(format!("parse 失败：{}", e))),
    };
    let mut vars = parser_extract(&ast);
    vars.sort();
    vars.dedup();
    (vars, None)
}

// ============================================================
//  图算法
// ============================================================

/// 使用确定性排序的迭代 Tarjan SCC 算法检测所有循环节点：
/// 节点名与出边均先字典序排序；任何大小 > 1 的强连通分量或含自环的节点均属于循环。
fn find_cyclic_nodes(adj: &HashMap<String, Vec<String>>) -> HashSet<String> {
    let mut nodes: Vec<&str> = adj.keys().map(String::as_str).collect();
    nodes.sort_unstable();
    let n = nodes.len();
    if n == 0 {
        return HashSet::new();
    }

    let id_of: HashMap<&str, usize> = nodes
        .iter()
        .enumerate()
        .map(|(idx, &name)| (name, idx))
        .collect();
    let mut edges: Vec<Vec<usize>> = vec![Vec::new(); n];
    for (u, &name) in nodes.iter().enumerate() {
        if let Some(neighbors) = adj.get(name) {
            let row = &mut edges[u];
            for target in neighbors {
                if let Some(&v) = id_of.get(target.as_str()) {
                    row.push(v);
                }
            }
            row.sort_unstable();
            row.dedup();
        }
    }

    let mut index_counter: usize = 0;
    let mut indices: Vec<Option<usize>> = vec![None; n];
    let mut lowlink: Vec<usize> = vec![0; n];
    let mut on_stack: Vec<bool> = vec![false; n];
    let mut tarjan_stack: Vec<usize> = Vec::with_capacity(n);
    let mut in_cycle: HashSet<String> = HashSet::new();

    for start in 0..n {
        if indices[start].is_some() {
            continue;
        }
        let mut call_stack: Vec<(usize, usize)> = vec![(start, 0)];
        indices[start] = Some(index_counter);
        lowlink[start] = index_counter;
        index_counter += 1;
        tarjan_stack.push(start);
        on_stack[start] = true;

        while let Some((v, edge_idx)) = call_stack.last_mut() {
            let v = *v;
            if *edge_idx < edges[v].len() {
                let w = edges[v][*edge_idx];
                *edge_idx += 1;
                if indices[w].is_none() {
                    indices[w] = Some(index_counter);
                    lowlink[w] = index_counter;
                    index_counter += 1;
                    tarjan_stack.push(w);
                    on_stack[w] = true;
                    call_stack.push((w, 0));
                } else if on_stack[w] {
                    let w_idx = indices[w].expect("visited node must have index");
                    if w_idx < lowlink[v] {
                        lowlink[v] = w_idx;
                    }
                }
            } else {
                call_stack.pop();
                if let Some(&(parent, _)) = call_stack.last() {
                    if lowlink[v] < lowlink[parent] {
                        lowlink[parent] = lowlink[v];
                    }
                }
                if lowlink[v] == indices[v].expect("visited node must have index") {
                    let mut component = Vec::new();
                    while let Some(w) = tarjan_stack.pop() {
                        on_stack[w] = false;
                        component.push(w);
                        if w == v {
                            break;
                        }
                    }
                    let has_self_loop = component.len() == 1
                        && edges[component[0]].binary_search(&component[0]).is_ok();
                    if component.len() > 1 || has_self_loop {
                        for member in component {
                            in_cycle.insert(nodes[member].to_string());
                        }
                    }
                }
            }
        }
    }

    in_cycle
}

/// 复刻 `CalcEngine::topological_sort` 的跳过规则：仅已通过编译、去重（first-wins）
/// 且非自引用的规则进入 Kahn 排序，最终仍有入度的规则都会被主引擎丢弃。
/// 这些规则包括循环本身，也包括依赖循环节点的下游规则。
fn find_topology_skipped(
    prelim: &[PrelimRule],
    active_indices_ordered: &[usize],
) -> HashSet<usize> {
    let n = active_indices_ordered.len();
    if n == 0 {
        return HashSet::new();
    }

    let name_to_idx: HashMap<&str, usize> = active_indices_ordered
        .iter()
        .enumerate()
        .map(|(i, &orig_idx)| (prelim[orig_idx].rule.kks_calc.as_str(), i))
        .collect();
    let mut adj: Vec<Vec<usize>> = vec![Vec::new(); n];
    let mut in_degree = vec![0usize; n];
    for (i, &orig_idx) in active_indices_ordered.iter().enumerate() {
        for dep in &prelim[orig_idx].deps {
            if let Some(&dep_idx) = name_to_idx.get(dep.as_str()) {
                adj[dep_idx].push(i);
                in_degree[i] += 1;
            }
        }
    }

    let mut queue = VecDeque::new();
    for (i, degree) in in_degree.iter().enumerate() {
        if *degree == 0 {
            queue.push_back(i);
        }
    }
    while let Some(idx) = queue.pop_front() {
        for &next in &adj[idx] {
            in_degree[next] -= 1;
            if in_degree[next] == 0 {
                queue.push_back(next);
            }
        }
    }

    in_degree
        .iter()
        .enumerate()
        .filter_map(|(i, degree)| (*degree > 0).then_some(active_indices_ordered[i]))
        .collect()
}

fn longest_chain(
    node: &str,
    adj: &HashMap<String, Vec<String>>,
    cyclic: &HashSet<String>,
    cache: &mut HashMap<String, (usize, Vec<String>)>,
) -> (usize, Vec<String>) {
    if let Some(cached) = cache.get(node) {
        return cached.clone();
    }
    let children = adj.get(node).cloned().unwrap_or_default();
    let mut best_depth = 1;
    let mut best_path = vec![node.to_string()];

    for child in &children {
        if cyclic.contains(child) {
            continue;
        }
        let (d, p) = longest_chain(child, adj, cyclic, cache);
        if d + 1 > best_depth {
            best_depth = d + 1;
            let mut new_path = vec![node.to_string()];
            new_path.extend(p);
            best_path = new_path;
        }
    }

    cache.insert(node.to_string(), (best_depth, best_path.clone()));
    (best_depth, best_path)
}

// ============================================================
//  单元测试
// ============================================================

#[cfg(test)]
mod tests {
    use super::*;

    fn rule(kks: &str, expr: &str) -> CalcRule {
        CalcRule {
            kks_calc: kks.into(),
            data_type: "float".into(),
            expression: expr.into(),
            default_value: 0.0,
            max_limit: f64::MAX,
            min_limit: f64::MIN,
        }
    }

    fn csv_index(real: &[&str], non_runtime_aliases: &[(&str, &str)]) -> CsvCrossCheckIndex {
        let mut index = CsvCrossCheckIndex::default();
        for name in real {
            index.real_kks.insert((*name).to_string());
            index.match_names.insert((*name).to_string());
            index.total_records += 1;
        }
        for (alias, target) in non_runtime_aliases {
            index
                .non_runtime_aliases
                .insert((*alias).to_string(), (*target).to_string());
        }
        index
    }

    /// 测试辅助：用 `analyze_rules` 的简化签名（不关心 source_line）。
    fn analyze(rules: Vec<CalcRule>, csv: Option<&CsvCrossCheckIndex>) -> AnalyzeResult {
        analyze_rules(rules, csv, &[])
    }

    #[test]
    fn depth_linear_chain() {
        let res = analyze(
            vec![
                rule("A", "B + 1"),
                rule("B", "C * 2"),
                rule("C", "base + 1"),
            ],
            None,
        );
        let m: HashMap<_, _> = res.reports.iter().map(|r| (r.name.as_str(), r)).collect();
        assert_eq!(m["C"].max_chain_depth, 1);
        assert_eq!(m["B"].max_chain_depth, 2);
        assert_eq!(m["A"].max_chain_depth, 3);
        assert_eq!(m["A"].chain_example, vec!["A", "B", "C"]);
    }

    #[test]
    fn extracts_base_vs_rule_deps() {
        let res = analyze(vec![rule("A", "B + x"), rule("B", "y * 2")], None);
        let a = res.reports.iter().find(|r| r.name == "A").unwrap();
        assert_eq!(a.rule_deps, vec!["B"]);
        assert_eq!(a.base_deps, vec!["x"]);
    }

    #[test]
    fn valid_calc_output_is_legal_reference_with_csv_loaded() {
        let csv = CsvCrossCheckIndex::default();
        let res = analyze(vec![rule("A", "B + 1"), rule("B", "base")], Some(&csv));
        let a = res.reports.iter().find(|r| r.name == "A").unwrap();
        let b = res.reports.iter().find(|r| r.name == "B").unwrap();
        assert!(a.missing_in_csv.is_empty());
        assert_eq!(b.missing_in_csv, vec!["base"]);
    }

    #[test]
    fn self_reference_flagged() {
        let res = analyze(vec![rule("C", "B + C")], None);
        let c = &res.reports[0];
        assert!(c.is_self_ref);
    }

    #[test]
    fn simple_cycle_detected() {
        let res = analyze(vec![rule("A", "B + 1"), rule("B", "A + 1")], None);
        assert!(res.reports.iter().all(|r| r.in_cycle));
    }

    #[test]
    fn downstream_of_cycle_is_flagged_as_skipped() {
        let res = analyze(
            vec![rule("A", "B + 1"), rule("B", "C + 1"), rule("C", "B + 1")],
            None,
        );
        let a = res.reports.iter().find(|r| r.name == "A").unwrap();
        let b = res.reports.iter().find(|r| r.name == "B").unwrap();
        let c = res.reports.iter().find(|r| r.name == "C").unwrap();
        assert!(a.blocked_by_cycle);
        assert!(!a.in_cycle);
        assert!(b.in_cycle);
        assert!(c.in_cycle);
        assert_eq!(res.summary.blocked_by_cycle, 1);
    }

    #[test]
    fn dependency_on_compile_failed_rule_is_runtime_base_var() {
        let csv = CsvCrossCheckIndex::default();
        let res = analyze(vec![rule("A", "B + 1"), rule("B", "x = y")], Some(&csv));
        let a = res.reports.iter().find(|r| r.name == "A").unwrap();
        let b = res.reports.iter().find(|r| r.name == "B").unwrap();
        assert!(b.compile_error.is_some());
        assert!(a.base_deps.contains(&"B".to_string()));
        assert_eq!(a.missing_in_csv, vec!["B"]);
    }

    #[test]
    fn dependents_populated() {
        let res = analyze(
            vec![rule("A", "B + 1"), rule("X", "B * 2"), rule("B", "base")],
            None,
        );
        let b = res.reports.iter().find(|r| r.name == "B").unwrap();
        assert!(b.dependents.contains(&"A".to_string()));
        assert!(b.dependents.contains(&"X".to_string()));
    }

    /// 关键修复：以数字开头的 KKS（业务真实命名）现在能被正确识别。
    #[test]
    fn kks_with_leading_digit_is_recognized() {
        let res = analyze(
            vec![rule(
                "91UGM91110_Fire",
                "9CYE91CB001XQ01 + 9CYE91GH201_READY",
            )],
            None,
        );
        let r = &res.reports[0];
        assert!(
            r.direct_deps.contains(&"9CYE91CB001XQ01".to_string()),
            "应识别为单一标识符，而非被旧正则切成 'CYE91CB001XQ01'"
        );
        assert!(r.direct_deps.contains(&"9CYE91GH201_READY".to_string()));
        assert!(r.compile_error.is_none(), "合法表达式不应有编译错误");
    }

    #[test]
    fn syntax_error_recorded_as_compile_error() {
        // `a = b` 在主项目 tokenizer 里会报错（必须用 `==`）
        let res = analyze(vec![rule("X", "a = b")], None);
        let x = &res.reports[0];
        assert!(x.compile_error.is_some());
    }

    #[test]
    fn empty_expression_recorded_as_compile_error() {
        let res = analyze(vec![rule("X", "")], None);
        let x = &res.reports[0];
        assert!(x.compile_error.is_some());
    }

    #[test]
    fn pure_literal_expression_is_valid() {
        // 用户提到的"表达式直接写 2 4 不认"——本工具应能识别为合法
        let res = analyze(vec![rule("X", "2"), rule("Y", "4")], None);
        for r in &res.reports {
            assert!(
                r.compile_error.is_none(),
                "纯数字字面量应是合法表达式：{}",
                r.expression
            );
            // 没有依赖任何变量
            assert!(r.direct_deps.is_empty());
        }
    }

    #[test]
    fn duplicate_kks_flagged() {
        let res = analyze(
            vec![rule("X", "a + 1"), rule("X", "b + 2"), rule("Y", "c + 3")],
            None,
        );
        let xs: Vec<_> = res.reports.iter().filter(|r| r.name == "X").collect();
        assert!(xs.len() == 2 && xs.iter().all(|r| r.duplicate_kks));
        let y = res.reports.iter().find(|r| r.name == "Y").unwrap();
        assert!(!y.duplicate_kks);
    }

    #[test]
    fn invalid_data_type_flagged() {
        let mut r = rule("X", "a + 1");
        r.data_type = "string".into();
        let res = analyze(vec![r], None);
        assert!(res.reports[0].data_type_invalid);
    }

    #[test]
    fn inconsistent_limits_flagged() {
        let mut r = rule("X", "a + 1");
        r.max_limit = 0.0;
        r.min_limit = 100.0;
        let res = analyze(vec![r], None);
        assert!(res.reports[0].limits_inconsistent);
    }

    #[test]
    fn csv_cross_check_missing_and_collision() {
        let csv = csv_index(&["sensor_a", "X"], &[]);
        let res = analyze(
            vec![
                rule("X", "sensor_a + 1"),        // X 与 CSV 重名 → collides
                rule("Y", "sensor_a + sensor_b"), // sensor_b 不在 CSV → missing
            ],
            Some(&csv),
        );
        let x = res.reports.iter().find(|r| r.name == "X").unwrap();
        let y = res.reports.iter().find(|r| r.name == "Y").unwrap();
        assert!(x.collides_with_csv);
        assert!(!y.collides_with_csv);
        assert_eq!(y.missing_in_csv, vec!["sensor_b"]);
        assert!(x.missing_in_csv.is_empty());
    }

    #[test]
    fn scoped_csv_alias_is_flagged_as_non_runtime_and_missing() {
        let alias = "ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV";
        let real = "9CYE94GH254_PUMP1_M_TEST_04KV";
        let csv = csv_index(&[real], &[(alias, real)]);
        let res = analyze(vec![rule("OUT", alias)], Some(&csv));
        let r = res.reports.iter().find(|r| r.name == "OUT").unwrap();
        assert_eq!(r.missing_in_csv, vec![alias]);
        assert_eq!(r.non_runtime_aliases, vec![format!("{} -> {}", alias, real)]);
        assert_eq!(res.summary.non_runtime_alias_vars, 1);

        let alias_output = analyze(vec![rule(alias, "1")], Some(&csv));
        let r = alias_output
            .reports
            .iter()
            .find(|r| r.name == alias)
            .unwrap();
        assert!(!r.collides_with_csv);

        let real_output = analyze(vec![rule(real, "1")], Some(&csv));
        assert!(real_output.reports[0].collides_with_csv);
    }

    #[test]
    fn missing_calc_file_returns_error() {
        let path = std::env::temp_dir().join(format!(
            "nesting-check-missing-{}-{}.toml",
            std::process::id(),
            "calc"
        ));
        let _ = std::fs::remove_file(&path);
        assert!(load_and_analyze(&path).is_err());
    }

    #[test]
    fn scan_csv_dir_records_scoped_alias_as_non_runtime_warning_not_valid_match() {
        let dir =
            std::env::temp_dir().join(format!("nesting-check-scoped-csv-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("创建临时 CSV 目录");
        std::fs::write(
            dir.join("rcd_alias.csv"),
            "\
COM,/dev/ttyAP3,,,,,,,
BaudRate,28800,,,,,,,
IsSpecial,FALSE,,,,,,,
ComIndex,1,,,,,,,
DeviceID,64,,,,,,,
DataLen,18,,,,,,,
Pre,9CYE94GH254_,,,,,,,
KKS,Type,F_Type,byte_index,bit_index,Def,Max,Min,LH
PUMP1_M_TEST_04KV,bool,I,5,3,0,1,0,1
",
        )
        .expect("写入 CSV");

        let csv = scan_csv_dir(&dir).expect("扫描 CSV 目录");
        assert_eq!(csv.total_records, 1);
        assert!(
            csv.real_kks.contains("9CYE94GH254_PUMP1_M_TEST_04KV"),
            "got: {:?}",
            csv.real_kks
        );
        assert!(
            !csv.match_names
                .contains("ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV"),
            "non-runtime alias must not be silently accepted in match_names: {:?}",
            csv.match_names
        );
        assert_eq!(
            csv.non_runtime_aliases
                .get("ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV")
                .map(String::as_str),
            Some("9CYE94GH254_PUMP1_M_TEST_04KV")
        );
        let res = analyze(
            vec![rule("OUT", "ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV")],
            Some(&csv),
        );
        assert_eq!(
            res.reports[0].missing_in_csv,
            vec!["ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV"]
        );
        assert_eq!(
            res.reports[0].non_runtime_aliases,
            vec!["ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV -> 9CYE94GH254_PUMP1_M_TEST_04KV"]
        );
        let alias_collision = analyze(
            vec![rule("ttyAP3_64_9CYE94GH254_PUMP1_M_TEST_04KV", "1")],
            Some(&csv),
        );
        assert!(!alias_collision.reports[0].collides_with_csv);
        let real_collision = analyze(vec![rule("9CYE94GH254_PUMP1_M_TEST_04KV", "1")], Some(&csv));
        assert!(real_collision.reports[0].collides_with_csv);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn central_calc_state_inputs_do_not_report_false_base_missing() {
        let dir =
            std::env::temp_dir().join(format!("nesting-check-state-inputs-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("创建临时目录");
        let calc_path = dir.join("calc.toml");
        std::fs::write(
            &calc_path,
            r#"
[[state_inputs]]
name = "9CYE91_COMM_STATE"
mode = "fixed"
[[state_inputs.targets]]
source_id = "rcd-46"
port_id = "/dev/ttyWCH0"
device_id = "11"

[[state_inputs]]
name = "GROUP_A_COMM_STATE"
mode = "group_default"
group_id = "group-a"
[[state_inputs.targets]]
source_id = "rcd-46"
port_id = "/dev/ttyWCH0"
device_id = "12"

[[rules]]
kks_calc = "VALID_CENTRAL"
data_type = "bool"
expression = "(9CYE91_COMM_STATE == 1) && (GROUP_A_COMM_STATE == 1) && (REAL_POINT > 0)"

[[rules]]
kks_calc = "MISSING_CENTRAL"
data_type = "bool"
expression = "(9CYE91_COMM_STATE == 1) && (UNKNOWN_POINT > 0)"
"#,
        )
        .expect("写入中央 calc.toml");

        let csv = csv_index(&["REAL_POINT"], &[]);
        let res = load_and_analyze_with_csv(&calc_path, &csv).expect("解析中央 calc.toml");
        assert_eq!(res.summary.state_inputs_count, 2);
        let by_name: HashMap<&str, &RuleReport> =
            res.reports.iter().map(|r| (r.name.as_str(), r)).collect();
        assert!(
            by_name["VALID_CENTRAL"].missing_in_csv.is_empty(),
            "state_inputs 应被识别为有效运行期输入，不应误报 base_missing: {:?}",
            by_name["VALID_CENTRAL"].missing_in_csv
        );
        assert_eq!(
            by_name["MISSING_CENTRAL"].missing_in_csv,
            vec!["UNKNOWN_POINT"]
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn scan_csv_dir_does_not_scan_child_dirs() {
        let dir = std::env::temp_dir().join(format!(
            "nesting-check-nonrecursive-csv-{}",
            std::process::id()
        ));
        let nested = dir.join("nested");
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&nested).expect("创建临时 CSV 子目录");
        std::fs::write(
            nested.join("rcd_child.csv"),
            "\
com,COM3,,,,,,,
baud_rate,9600,,,,,,,
is_special,false,,,,,,,
com_index,1,,,,,,,
device_id,2,,,,,,,
data_len,8,,,,,,,
kks_prefix,PX_,,,,,,,
kks,type_,f_type,byte_index,bit_index,def,max,min,lh
A,bool,,1,0,0,1,0,1
",
        )
        .expect("写入 CSV");

        let err = scan_csv_dir(&dir).unwrap_err().to_string();
        assert!(err.contains("不扫描子目录"), "got: {err}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn scan_csv_dir_ignores_bad_child_dir_when_direct_files_exist() {
        let dir =
            std::env::temp_dir().join(format!("nesting-check-direct-csv-{}", std::process::id()));
        let nested = dir.join("backup");
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&nested).expect("创建临时 CSV 子目录");
        std::fs::write(
            dir.join("rcd_root.csv"),
            "\
com,COM3,,,,,,,
baud_rate,9600,,,,,,,
is_special,false,,,,,,,
com_index,1,,,,,,,
device_id,2,,,,,,,
data_len,8,,,,,,,
kks_prefix,ROOT_,,,,,,,
kks,type_,f_type,byte_index,bit_index,def,max,min,lh
A,bool,,1,0,0,1,0,1
",
        )
        .expect("写入根目录 CSV");
        std::fs::write(nested.join("rcd_bad.csv"), "not,enough\n").expect("写入子目录坏 CSV");

        let csv = scan_csv_dir(&dir).expect("扫描 CSV 目录");
        assert_eq!(csv.total_records, 1);
        assert!(csv.real_kks.contains("ROOT_A"), "got: {:?}", csv.real_kks);
        assert!(
            csv.match_names.contains("ROOT_A"),
            "got: {:?}",
            csv.match_names
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn bad_csv_file_returns_error() {
        let dir =
            std::env::temp_dir().join(format!("nesting-check-bad-csv-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("创建临时 CSV 目录");
        std::fs::write(dir.join("rcd_bad.csv"), "not,enough\n").expect("写入坏 CSV");

        let err = scan_csv_dir(&dir).unwrap_err().to_string();
        assert!(err.contains("CSV 解析失败"), "got: {err}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn smoke_fixture_file() {
        let path = std::path::Path::new("test_fixtures/sample_calc.toml");
        if !path.exists() {
            eprintln!("跳过：test_fixtures/sample_calc.toml 不存在");
            return;
        }
        let res = load_and_analyze(path).expect("加载 fixture 失败");
        let by_name: HashMap<&str, &RuleReport> =
            res.reports.iter().map(|r| (r.name.as_str(), r)).collect();

        assert_eq!(by_name["mid"].max_chain_depth, 1);
        assert_eq!(by_name["sum"].max_chain_depth, 2);
        assert_eq!(by_name["total"].max_chain_depth, 3);
        assert!(by_name["C"].is_self_ref);
        assert!(by_name["B"].in_cycle);
        assert_eq!(by_name["rate_usv"].dependents, vec!["alarm_rate"]);
    }

    #[test]
    fn data_type_aliases_align_with_calc_engine() {
        let aliases = [
            "uint", "u32", "uint32", "UINT32", "bool", "boolean", "BOOLEAN", "float", "f32",
            "double", "f64", "Double",
        ];
        let rules: Vec<CalcRule> = aliases
            .iter()
            .enumerate()
            .map(|(i, dt)| {
                let mut r = rule(&format!("R{}", i), "base + 1");
                r.data_type = (*dt).into();
                r
            })
            .collect();
        let engine = rcd_server::calc_engine::engine::CalcEngine::new(rules.clone()).unwrap();
        let res = analyze(rules, None);
        assert_eq!(engine.output_names().len(), aliases.len());
        assert_eq!(res.summary.data_type_invalid, 0);
        assert!(res
            .reports
            .iter()
            .all(|r| !r.data_type_invalid && r.max_chain_depth == 1));
    }

    #[test]
    fn non_finite_numeric_fields_and_empty_kks_are_rejected_and_excluded_from_surviving() {
        let mut r_nan_default = rule("BAD_DEF", "base + 1");
        r_nan_default.default_value = f64::NAN;
        let mut r_inf_max = rule("BAD_MAX", "base + 1");
        r_inf_max.max_limit = f64::INFINITY;
        let mut r_inf_min = rule("BAD_MIN", "base + 1");
        r_inf_min.min_limit = f64::NEG_INFINITY;
        let r_empty_kks = rule("   ", "base + 1");
        let r_downstream = rule("DOWN", "BAD_DEF + BAD_MAX + BAD_MIN");

        let rules = vec![
            r_nan_default,
            r_inf_max,
            r_inf_min,
            r_empty_kks,
            r_downstream,
        ];
        let engine = rcd_server::calc_engine::engine::CalcEngine::new(rules.clone()).unwrap();
        assert_eq!(engine.output_names(), vec!["DOWN"]);
        assert_eq!(
            engine.required_base_variables(),
            vec!["BAD_DEF", "BAD_MAX", "BAD_MIN"]
        );

        let csv = CsvCrossCheckIndex::default();
        let res = analyze(rules, Some(&csv));
        let by_name: HashMap<&str, &RuleReport> =
            res.reports.iter().map(|r| (r.name.as_str(), r)).collect();
        assert!(by_name["BAD_DEF"].compile_error.is_some());
        assert!(by_name["BAD_MAX"].compile_error.is_some());
        assert!(by_name["BAD_MIN"].compile_error.is_some());
        assert!(by_name["   "].compile_error.is_some());
        assert_eq!(
            by_name["DOWN"].missing_in_csv,
            vec!["BAD_DEF", "BAD_MAX", "BAD_MIN"]
        );
        assert_eq!(by_name["DOWN"].max_chain_depth, 1);
    }

    #[test]
    fn invalid_data_type_and_bad_limits_do_not_pollute_surviving_names() {
        let mut bad_dt = rule("BAD_DT", "base + 1");
        bad_dt.data_type = "string".into();
        let mut bad_lim = rule("BAD_LIM", "base + 2");
        bad_lim.min_limit = 10.0;
        bad_lim.max_limit = 5.0;
        let consumer = rule("CONSUMER", "BAD_DT + BAD_LIM");

        let rules = vec![bad_dt, bad_lim, consumer];
        let engine = rcd_server::calc_engine::engine::CalcEngine::new(rules.clone()).unwrap();
        assert_eq!(engine.output_names(), vec!["CONSUMER"]);
        assert_eq!(engine.required_base_variables(), vec!["BAD_DT", "BAD_LIM"]);

        let csv = CsvCrossCheckIndex::default();
        let res = analyze(rules, Some(&csv));
        let by_name: HashMap<&str, &RuleReport> =
            res.reports.iter().map(|r| (r.name.as_str(), r)).collect();
        assert!(by_name["BAD_DT"].data_type_invalid);
        assert_eq!(by_name["BAD_DT"].max_chain_depth, 0);
        assert!(by_name["BAD_LIM"].limits_inconsistent);
        assert_eq!(by_name["BAD_LIM"].max_chain_depth, 0);
        assert_eq!(by_name["CONSUMER"].max_chain_depth, 1);
        assert_eq!(
            by_name["CONSUMER"].missing_in_csv,
            vec!["BAD_DT", "BAD_LIM"]
        );
    }

    #[test]
    fn duplicate_kks_uses_first_valid_rule_wins_matching_calc_engine() {
        // 场景 1：首条有效 X 与 Y 成环，第二条重复 X 试图打破环 → CalcEngine 按首条生效，X/Y 仍应成环！
        let rules_cycle = vec![
            rule("X", "Y + 1"),
            rule("Y", "X + 1"),
            rule("X", "base + 1"),
            rule("Z", "X + 1"),
        ];
        let engine = rcd_server::calc_engine::engine::CalcEngine::new(rules_cycle.clone()).unwrap();
        assert!(engine.output_names().is_empty());

        let res = analyze(rules_cycle, None);
        let xs: Vec<&RuleReport> = res.reports.iter().filter(|r| r.name == "X").collect();
        assert_eq!(xs.len(), 2);
        assert!(xs[0].in_cycle, "首条生效的 X 应被判定在循环中");
        assert!(xs[0].duplicate_kks);
        assert!(!xs[1].in_cycle, "被跳过的重复 X 不应污染拓扑图");
        assert!(xs[1].duplicate_kks);
        let y = res.reports.iter().find(|r| r.name == "Y").unwrap();
        let z = res.reports.iter().find(|r| r.name == "Z").unwrap();
        assert!(y.in_cycle);
        assert!(z.blocked_by_cycle);

        // 场景 2：首条 X 编译失败，第二条 X 有效 → 第二条 X 成为生效规则，下游 W 正常链接。
        let mut invalid_x = rule("X", "a + 1");
        invalid_x.data_type = "invalid_type".into();
        let valid_x = rule("X", "b + 2");
        let w = rule("W", "X + 1");
        let rules_fallback = vec![invalid_x, valid_x, w];
        let engine2 =
            rcd_server::calc_engine::engine::CalcEngine::new(rules_fallback.clone()).unwrap();
        assert_eq!(engine2.output_names(), vec!["X", "W"]);
        assert_eq!(engine2.required_base_variables(), vec!["b"]);

        let csv = csv_index(&["b"], &[]);
        let res2 = analyze(rules_fallback, Some(&csv));
        let xs2: Vec<&RuleReport> = res2.reports.iter().filter(|r| r.name == "X").collect();
        assert_eq!(xs2.len(), 2);
        assert!(xs2[0].data_type_invalid);
        assert_eq!(xs2[0].max_chain_depth, 0);
        assert!(!xs2[1].data_type_invalid);
        assert_eq!(xs2[1].max_chain_depth, 1);
        assert!(xs2[1].missing_in_csv.is_empty());
        let w_rep = res2.reports.iter().find(|r| r.name == "W").unwrap();
        assert_eq!(w_rep.max_chain_depth, 2);
        assert!(w_rep.missing_in_csv.is_empty());
    }

    #[test]
    fn tarjan_scc_detects_all_nodes_in_overlapping_multi_cycle_scc() {
        // 经典 3-color DFS 失效案例：
        // A -> B, A -> C, B -> A, C -> D, D -> B
        // 强连通分量 {A, B, C, D} 包含两条重叠环 (A->B->A 与 A->C->D->B->A)。
        // 另加下游 E -> A（依赖循环但不属于环）以及无关正常节点 F -> base。
        let res = analyze(
            vec![
                rule("A", "B + C"),
                rule("B", "A + 1"),
                rule("C", "D + 1"),
                rule("D", "B + 1"),
                rule("E", "A + 1"),
                rule("F", "base + 1"),
            ],
            None,
        );
        let by_name: HashMap<&str, &RuleReport> =
            res.reports.iter().map(|r| (r.name.as_str(), r)).collect();
        for cyclic_name in ["A", "B", "C", "D"] {
            assert!(
                by_name[cyclic_name].in_cycle,
                "重叠多环 SCC 中的节点 {} 必须被标记为 in_cycle",
                cyclic_name
            );
            assert!(!by_name[cyclic_name].blocked_by_cycle);
        }
        assert!(!by_name["E"].in_cycle);
        assert!(by_name["E"].blocked_by_cycle);
        assert!(!by_name["F"].in_cycle);
        assert!(!by_name["F"].blocked_by_cycle);
        assert_eq!(by_name["F"].max_chain_depth, 1);
        assert_eq!(res.summary.in_cycle, 4);
        assert_eq!(res.summary.blocked_by_cycle, 1);
    }

    #[test]
    fn find_cyclic_nodes_handles_self_loops_and_disjoint_sccs_deterministically() {
        let mut adj: HashMap<String, Vec<String>> = HashMap::new();
        adj.insert("S".into(), vec!["S".into()]); // 自环
        adj.insert("T".into(), vec!["S".into()]); // 指向自环但不在环内
        adj.insert("N1".into(), vec!["N2".into(), "N3".into()]);
        adj.insert("N2".into(), vec!["N1".into(), "N4".into()]);
        adj.insert("N3".into(), vec!["N4".into()]);
        adj.insert("N4".into(), vec!["N2".into()]);
        adj.insert("LEAF".into(), vec![]);
        adj.insert("PRE".into(), vec!["N1".into(), "LEAF".into()]);

        let cyclic = find_cyclic_nodes(&adj);
        let expected: HashSet<String> = ["S", "N1", "N2", "N3", "N4"]
            .into_iter()
            .map(String::from)
            .collect();
        assert_eq!(cyclic, expected);
    }
}
