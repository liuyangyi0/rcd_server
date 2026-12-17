//! Read-only draft preparation: a role switch regenerates its complete point table.
//! Existing addresses, identity, timings and comments remain caller-owned.
use super::{config_set, Error, Result};
use crate::unit_report::Layout;
use rcd_config_form::{Edit, Profile, Segment};
use serde_json::{json, Value};
use toml_edit::{value, DocumentMut};

fn receive(role: &str) -> Result<Layout> {
    match role {
        "unit1" => Ok(Layout::Unit9To1),
        "unit9" => Ok(Layout::Unit1To9),
        _ => Err(Error::new(
            "unsupported",
            "角色布局尚未确认，未生成或保存配置",
        )),
    }
}
fn selected(contents: &config_set::Contents) -> Result<String> {
    let c: crate::config::Config = toml::from_str(&contents.config_toml)
        .map_err(|e| Error::new("invalid_request", e.to_string()))?;
    if c.ports.len() != 1 || c.ports[0].tasks.len() != 1 || c.ports[0].synchronization.is_none() {
        return Err(Error::new(
            "unsupported",
            "角色表单要求一个串口、一个接收任务和同步配置；复杂配置请使用原文编辑",
        ));
    }
    let port = &c.ports[0];
    Ok(match (
        port.tasks[0].protocol.as_str(),
        port.synchronization
            .as_ref()
            .unwrap()
            .transmit_protocol
            .as_str(),
    ) {
        ("unit9-to1-v1", "unit1-to9-v1") => "unit1",
        ("unit1-to9-v1", "unit9-to1-v1") => "unit9",
        _ => "custom",
    }
    .into())
}
fn switch(contents: &mut config_set::Contents, role: &str) -> Result<()> {
    let layout = receive(role)?;
    let mut doc: DocumentMut = contents
        .config_toml
        .parse()
        .map_err(|e: toml_edit::TomlError| Error::new("invalid_request", e.to_string()))?;
    let ports = doc["ports"]
        .as_array_of_tables_mut()
        .ok_or_else(|| Error::new("invalid_request", "缺少串口"))?;
    let port = ports
        .get_mut(0)
        .ok_or_else(|| Error::new("invalid_request", "缺少串口"))?;
    port["enabled"] = value(true);
    let task = port["tasks"]
        .as_array_of_tables_mut()
        .and_then(|v| v.get_mut(0))
        .ok_or_else(|| Error::new("invalid_request", "缺少任务"))?;
    let id = task["id"]
        .as_str()
        .ok_or_else(|| Error::new("invalid_request", "缺少任务标识"))?
        .to_owned();
    task["enabled"] = value(true);
    task["protocol"] = value(if role == "unit1" {
        "unit9-to1-v1"
    } else {
        "unit1-to9-v1"
    });
    port["synchronization"]["transmit_protocol"] = value(if role == "unit1" {
        "unit1-to9-v1"
    } else {
        "unit9-to1-v1"
    });
    port["synchronization"]["transmit_enabled"] = value(true);
    let mut writer = csv::Writer::from_writer(Vec::new());
    writer
        .write_record(["name", "task_id", "data_type", "description"])
        .map_err(|e| Error::new("invalid_request", e.to_string()))?;
    for point in layout.definitions(&id) {
        let typ = match point.data_type {
            crate::points::DataType::UInt32 => "UInt32",
            _ => "String",
        };
        writer
            .write_record([
                point.name.as_str(),
                id.as_str(),
                typ,
                point.description.as_str(),
            ])
            .map_err(|e| Error::new("invalid_request", e.to_string()))?;
    }
    contents.points_csv = String::from_utf8(
        writer
            .into_inner()
            .map_err(|e| Error::new("invalid_request", e.to_string()))?,
    )
    .map_err(|e| Error::new("invalid_request", e.to_string()))?;
    contents.config_toml = doc.to_string();
    Ok(())
}
pub(super) fn prepare(content: &str, edits: Vec<Edit>) -> Result<Value> {
    let mut contents = config_set::Contents::parse(content)?;
    let previous_role = selected(&contents)?; // Preserve custom point metadata on a no-op.
    let mut role = None;
    let mut parameters = Vec::new();
    for edit in edits {
        if edit.path == [Segment::Key("communication_role".into())] {
            if role.is_some() {
                return Err(Error::new("invalid_request", "角色重复修改"));
            }
            role = Some(
                edit.value
                    .as_str()
                    .ok_or_else(|| Error::new("invalid_request", "角色必须为字符串"))?
                    .to_owned(),
            );
        } else {
            if matches!(edit.path.last(), Some(Segment::Key(v)) if v == "protocol" || v == "transmit_protocol")
            {
                return Err(Error::new(
                    "invalid_request",
                    "收发方向请通过角色选项一起修改",
                ));
            }
            parameters.push(edit);
        }
    }
    if let Some(role) = role.filter(|r| r != &previous_role || r == "custom") {
        switch(&mut contents, &role)?;
    }
    // Apply explicit switch edits after installing defaults for the new role.
    contents.config_toml =
        rcd_config_form::prepare(&contents.config_toml, &parameters, Profile::Communicate)
            .map_err(|e| Error::new("invalid_request", e))?
            .content;
    let current = selected(&contents)?;
    let form = rcd_config_form::prepare(&contents.config_toml, &[], Profile::Communicate)
        .map_err(|e| Error::new("invalid_request", e))?;
    let mut form =
        serde_json::to_value(form).map_err(|e| Error::new("invalid_request", e.to_string()))?;
    let fields = form["fields"].as_array_mut().unwrap();
    fields.retain(|f| {
        !f["key"]
            .as_str()
            .is_some_and(|k| k.ends_with(".protocol") || k.ends_with(".transmit_protocol"))
    });
    fields.insert(0,json!({"path":["communication_role"],"key":"communication_role","label":"本方通信角色","hint":"切换角色会自动替换接收点表，并默认开启串口、接收和发送；保存并明确重启后生效。9→2布局已确认，本轮暂不开放2号侧；2→9发送布局尚未定义。","kind":"string","value":current,"options":["unit1","unit9","unit2"],"disabled_options":["unit2"],"readonly":false,"inherited":false}));
    form["content"] = json!(contents.render()?);
    Ok(form)
}
