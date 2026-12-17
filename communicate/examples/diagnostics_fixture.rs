//! Isolated browser/API acceptance only. Replays a captured frame in memory;
//! never owns a serial transport or sends hardware data. Never install this binary.
use rcd_communicate::{
    config,
    frame::{FrameDecoder, Limits},
    opc,
    operations::Operations,
    points::{PointStore, Quality},
    unit_report::Layout,
};
use std::{path::PathBuf, sync::Arc, time::Duration};
use tokio_util::sync::CancellationToken;

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let root = PathBuf::from(args.next().ok_or("isolated root required")?);
    let mode = args.next().ok_or("empty or captured required")?;
    if args.next().is_some() || !matches!(mode.as_str(), "empty" | "captured") {
        return Err("invalid fixture mode".into());
    }
    let loaded = config::load(&root.join("config.toml"))?;
    if !loaded
        .config
        .instance_id
        .starts_with("communication-diagnostics-fixture-")
        || !loaded.config.opc.bind_ip.is_loopback()
        || loaded.config.opc.port < 10000
        || loaded.config.ports.iter().any(|p| {
            p.enabled
                || p.tasks.iter().any(|t| t.enabled)
                || p.synchronization
                    .as_ref()
                    .is_some_and(|s| s.transmit_enabled)
        })
    {
        return Err(
            "fixture requires loopback, isolated identity and all serial switches disabled".into(),
        );
    }
    let store = Arc::new(PointStore::new(&loaded.config, &loaded.points));
    if mode == "captured" {
        let text = include_str!("../tests/fixtures/unit9-to2-received-20261030.hex").trim();
        let wire = (0..text.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&text[i..i + 2], 16))
            .collect::<Result<Vec<_>, _>>()?;
        let mut decoder = FrameDecoder::new(Limits {
            frame: 4096,
            payload: 4096,
        })?;
        let result = decoder.feed(&wire)?;
        let p = loaded.config.ports.first().ok_or("fixture port missing")?;
        for payload in result.payloads {
            let error = Layout::Unit1To9
                .decode(&p.tasks[0].id, &payload)
                .expect_err("wrong direction must never produce business points")
                .to_string();
            store.diagnostics.received(&p.id, wire.len());
            store
                .diagnostics
                .record(&p.id, "rx", "decode_error", &wire, &payload, &error);
            store.fail(&p.tasks[0].id, Quality::Configuration, &error)?;
        }
    }
    let operations = Operations::open(&root.join("config.toml"), &root.join("state"), &loaded)?;
    let cancel = CancellationToken::new();
    let timer = cancel.clone();
    tokio::spawn(async move {
        tokio::time::sleep(Duration::from_secs(600)).await;
        timer.cancel();
    });
    opc::serve(
        &loaded.config,
        store,
        &root.join("pki"),
        cancel,
        None,
        Some(operations),
    )
    .await?;
    Ok(())
}
