use rcd_communicate::{
    config,
    frame::{self, FrameDecoder, Limits},
    points::{DataType, PointStore, Quality, Value},
    protocol::{DeviceProtocol, Response},
    unit_report::{Layout, ReportProtocol},
};

const LIMITS: Limits = Limits {
    frame: 4096,
    payload: 4096,
};

#[test]
fn unit1_default_preserves_the_entire_received_payload_and_reencodes_crc() {
    let hex = include_str!("fixtures/unit1-to9-field-rx-20261030.hex").trim();
    let wire: Vec<u8> = (0..hex.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
        .collect();
    let received = frame::decode(&wire, LIMITS).unwrap();
    let default = Layout::Unit1To9.default_transmit_payload();
    assert_eq!(default, received);
    assert_eq!(&default[973..981], &[1, 0, 0, 0, 4, 14, 10, 1]);
    assert_eq!(&default[1141..1146], &[0, 0x85, 0, 3, 0]);
    let encoded = Layout::Unit1To9.encode(&default, LIMITS).unwrap();
    assert_eq!(frame::decode(&encoded, LIMITS).unwrap(), received);

    let mut modified = default.clone();
    Layout::Unit1To9
        .write_transmit_field(
            "sync",
            "DATA.Buildings.11UBE.Fire",
            &Value::UInt32(10),
            &mut modified,
        )
        .unwrap();
    assert_eq!(&modified[981..986], &[10, 0x82, 0, 0x12, 0]);
    Layout::Unit1To9
        .write_transmit_field(
            "sync",
            "DATA.Buildings.11UBE.Fire_01",
            &Value::UInt32(0x8500_0600),
            &mut modified,
        )
        .unwrap();
    assert_eq!(&modified[981..986], &[10, 0x85, 0, 6, 0]);
    assert_eq!(&modified[..981], &received[..981]);
    assert_eq!(&modified[986..], &received[986..]);
    assert_eq!(Layout::Unit1To9.default_transmit_payload(), received);
}

#[test]
fn original_document_names_are_exact_for_receive_and_transmit() {
    for (layout, document, rx_count, tx_count) in [
        (
            Layout::Unit1To9,
            include_str!("../test_data/FromUnit1ToUnit9.Txt"),
            75,
            74,
        ),
        (
            Layout::Unit9To1,
            include_str!("../test_data/FromUnit9ToUnit1.Txt"),
            26,
            25,
        ),
    ] {
        let names: Vec<String> = document
            .lines()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .flat_map(|name| {
                if name.ends_with(".Fire") {
                    vec![name.to_string(), format!("{name}_01")]
                } else {
                    vec![name.to_string()]
                }
            })
            .collect();
        assert_eq!(names.len(), rx_count);
        let receive = layout.definitions("any-internal-task-name");
        assert_eq!(receive.len(), rx_count);
        assert_eq!(
            receive.iter().map(|p| p.name.as_str()).collect::<Vec<_>>(),
            names.iter().map(String::as_str).collect::<Vec<_>>()
        );
        let transmit = layout.transmit_definitions("any-internal-port-name");
        assert_eq!(transmit.len(), tx_count);
        assert_eq!(
            transmit.iter().map(|p| p.name.as_str()).collect::<Vec<_>>(),
            names[1..].iter().map(String::as_str).collect::<Vec<_>>()
        );
        assert!(receive
            .iter()
            .filter(|p| p.name.ends_with(".Fire"))
            .all(|p| p.data_type == DataType::UInt32
                && p.description.contains("0..255")
                && p.description.contains("10(0x0A)=正常")));
        assert!(receive
            .iter()
            .filter(|p| p.name.ends_with(".Fire_01"))
            .all(|p| p.data_type == DataType::UInt32
                && p.description.contains("0x85000600")
                && p.description.contains("大端")));
    }
    let unit9 = Layout::Unit9To1.definitions("rx9");
    let sgc = unit9
        .iter()
        .find(|p| p.name == "DATA.AES.SGC85.State")
        .unwrap();
    assert_eq!(sgc.data_type, DataType::String);
    assert!(!unit9
        .iter()
        .any(|p| p.name == "DATA.AES.SGC85.State_01"));
    // The supplied 9->2 list has different fields. It must never be silently
    // interpreted using 9->1 byte offsets while its full layout is unavailable.
    assert!(Layout::from_protocol("unit9-to2-v1").is_none());
}

#[test]
fn fire_split_encodes_and_decodes_byte0_and_big_endian_extra_bytes() {
    let cases = [
        ([0x0a, 0x85, 0x00, 0x06, 0x00], 10u32, 0x8500_0600u32),
        ([0x01, 0x88, 0x00, 0x07, 0x00], 1, 0x8800_0700),
        ([0x01, 0xc8, 0x00, 0x07, 0x00], 1, 0xC800_0700),
        ([0x05, 0x86, 0x00, 0x0c, 0x00], 5, 0x8600_0C00),
        ([0x05, 0xa6, 0x00, 0x0c, 0x00], 5, 0xA600_0C00),
        ([0x06, 0x82, 0x00, 0x12, 0x00], 6, 0x8200_1200),
        ([0x06, 0xc2, 0x00, 0x12, 0x00], 6, 0xC200_1200),
        ([0x09, 0x85, 0x00, 0x04, 0x00], 9, 0x8500_0400),
        ([0x00, 0x85, 0x00, 0x03, 0x00], 0, 0x8500_0300),
        ([0x00, 0x00, 0x00, 0x00, 0x00], 0, 0),
        ([0xff, 0xff, 0xff, 0xff, 0xff], 255, u32::MAX),
        ([0xab, 0x12, 0x34, 0x56, 0x78], 0xab, 0x1234_5678),
    ];
    for (bytes, fire_byte, fire_extra) in cases {
        for (layout, base_name, offset) in [
            (Layout::Unit1To9, "DATA.Buildings.11UBE.Fire", 981),
            (Layout::Unit9To1, "DATA.Buildings.91UBH.Fire", 50),
        ] {
            let extra_name = format!("{base_name}_01");
            let mut payload = layout.empty_transmit_payload();
            layout
                .write_transmit_field("sync", base_name, &Value::UInt32(fire_byte), &mut payload)
                .unwrap();
            assert_eq!(payload[offset], bytes[0]);
            assert_eq!(&payload[offset + 1..offset + 5], &[0, 0, 0, 0]);
            layout
                .write_transmit_field(
                    "sync",
                    &extra_name,
                    &Value::UInt32(fire_extra),
                    &mut payload,
                )
                .unwrap();
            assert_eq!(payload[offset..offset + 5], bytes);
            let decoded = layout.decode("rx", &payload).unwrap();
            assert_eq!(
                decoded.iter().find(|p| p.name == base_name).unwrap().value,
                Value::UInt32(fire_byte)
            );
            assert_eq!(
                decoded.iter().find(|p| p.name == extra_name).unwrap().value,
                Value::UInt32(fire_extra)
            );
            let accepted = payload.clone();
            for bad in [256, 512, u32::MAX] {
                assert!(layout
                    .write_transmit_field("sync", base_name, &Value::UInt32(bad), &mut payload)
                    .is_err());
                assert_eq!(payload, accepted);
            }
            assert!(layout
                .write_transmit_field("sync", base_name, &Value::String("10".into()), &mut payload)
                .is_err());
            assert!(layout
                .write_transmit_field(
                    "sync",
                    &extra_name,
                    &Value::String("85000600".into()),
                    &mut payload
                )
                .is_err());
            assert_eq!(payload, accepted);
        }
    }
    let mut unit9 = Layout::Unit9To1.empty_transmit_payload();
    Layout::Unit9To1
        .write_transmit_field(
            "sync",
            "DATA.AES.SGC85.State",
            &Value::String("0285000000".into()),
            &mut unit9,
        )
        .unwrap();
    assert_eq!(&unit9[2..7], &[0x02, 0x85, 0x00, 0x00, 0x00]);
    assert!(Layout::Unit9To1
        .write_transmit_field("sync", "DATA.AES.SGC85.State", &Value::UInt32(2), &mut unit9)
        .is_err());
    assert_eq!(
        Layout::Unit9To1
            .decode("rx", &unit9)
            .unwrap()
            .iter()
            .find(|p| p.name == "DATA.AES.SGC85.State")
            .unwrap()
            .value,
        Value::String("0285000000".into())
    );
}

#[test]
fn client_document_complete_json_example_encodes_original_fields() {
    let document = include_str!("../docs/opc-client-guide.md").replace("\r\n", "\n");
    let json = document
        .split("<!-- example: unit9-to1 -->")
        .nth(1)
        .unwrap()
        .split("```json\n")
        .nth(1)
        .unwrap()
        .split("```")
        .next()
        .unwrap();
    let request: serde_json::Value = serde_json::from_str(json).unwrap();
    let fields = request["fields"].as_object().unwrap();
    assert_eq!(fields.len(), 25);
    let mut payload = Layout::Unit9To1.empty_transmit_payload();
    for field in Layout::Unit9To1.transmit_definitions("sync") {
        let raw = &fields[&field.name];
        let value = if field.data_type == DataType::UInt32 {
            Value::UInt32(raw.as_u64().unwrap().try_into().unwrap())
        } else {
            Value::String(raw.as_str().unwrap().into())
        };
        Layout::Unit9To1
            .write_transmit_field("sync", &field.name, &value, &mut payload)
            .unwrap();
    }
    assert_eq!(payload[2..7], [0x02, 0x85, 0x00, 0x00, 0x00]);
    assert_eq!(payload[50..55], [1, 0x88, 0, 7, 0]);
    assert_eq!(payload[55..60], [0x0a, 0x85, 0, 6, 0]);
}

#[test]
fn client_document_unit1_complete_json_example_encodes_all_74_inputs() {
    let document = include_str!("../docs/opc-client-guide.md").replace("\r\n", "\n");
    let json = document
        .split("<!-- example: unit1-to9 -->")
        .nth(1)
        .unwrap()
        .split("```json\n")
        .nth(1)
        .unwrap()
        .split("```")
        .next()
        .unwrap();
    let request: serde_json::Value = serde_json::from_str(json).unwrap();
    let fields = request["fields"].as_object().unwrap();
    assert_eq!(fields.len(), 74);
    assert!(!fields.contains_key("DATA.Header.nBlock.z"));
    let mut payload = Layout::Unit1To9.empty_transmit_payload();
    for field in Layout::Unit1To9.transmit_definitions("sync") {
        let raw = &fields[&field.name];
        let value = if field.data_type == DataType::UInt32 {
            Value::UInt32(raw.as_u64().unwrap().try_into().unwrap())
        } else {
            Value::String(raw.as_str().unwrap().into())
        };
        Layout::Unit1To9
            .write_transmit_field("sync", &field.name, &value, &mut payload)
            .unwrap();
    }
    assert_eq!(payload.len(), 1156);
    assert_eq!(payload[..4], [1, 0, 20, 21]);
    assert_eq!(payload[981..986], [1, 0x88, 0, 7, 0]);
    assert_eq!(payload[986..991], [0x0a, 0x85, 0, 6, 0]);
}
fn bytes(hex: &str) -> Vec<u8> {
    (0..hex.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
        .collect()
}

// Verbatim wire bytes from 91BAOWEIFENXI.xls Sheet1 columns A,D,G,J,M,P,S,AN.
const UNIT9: &[(&str,&str)] = &[
    ("2c00690022007801e364606a650082a52002ccc2051881122c7c5c8c5cad0c6c0ca4130068a4084007f654d5", "正常"),
    ("3000690026007801e364606a650082a52002ccc2051881122c7c5c8c8c1d0cec0c5cad0c6ca41100678b083b647f7321", "红色报警"),
    ("3000690026007801e364606a650082a52002ccc2051881122c7c5c8c8c2718d819b85a19d8482300750b087be63a6297", "红色报警闪"),
    ("3100690027007801e364606a650082a52002ccc2059899181898f8b81859db187818b85a19d8482300698308442d4ab785", "黄色报警"),
    ("3200690028007801e364606a650082a52002ccc2059899181898f8b818599731f03070b532b091460000704308644a2cf9f9", "黄色报警闪"),
    ("3200690028007801e364606a650082a52002ccc2059899181898f8b818d90e31083170b532b091460000779a0887c6248b85", "故障报警闪（细分原因未定义）"),
    ("3100690027007801e364606a650082a52002ccc2059899181898f8b818d99a188418b85a19d84823006a1a08470f9a1053", "故障报警（细分原因未定义）"),
    ("3100690027007801e364606a650082a52002ccc2059899181898f8b818395b195818b85a19d84823006889083f95d7fcae", "闭锁"),
];
// 01BAOWEIFENXI.xlsx Sheet1 column E: 11UBE HJS.
const UNIT1: &str="5e0084045400785e6364606038c9ccc5c0c7f0929d1dc86666e0626067e0669061fef77f148e86009610f8870b00930fd1009719234a9ce8d022522133130303131f1723e309601ee66a65601ba404432bb09c411000b3d84879f854c1df";

#[test]
fn workbook_golden_frames_decode_all_alarm_states_and_offsets() {
    let expected_91ubh = [
        (10u32, 0x8500_0600u32),
        (1, 0x8800_0700),
        (1, 0xC800_0700),
        (5, 0x8600_0C00),
        (5, 0xA600_0C00),
        (6, 0xC200_1200),
        (6, 0x8200_1200),
        (9, 0x8500_0400),
    ];
    for (index, (hex, _state)) in UNIT9.iter().enumerate() {
        let raw = frame::decode(&bytes(hex), LIMITS).unwrap();
        let values = Layout::Unit9To1.decode("rx9", &raw).unwrap();
        assert_eq!(values.len(), 26);
        assert_eq!(
            values
                .iter()
                .find(|p| p.name == "DATA.Buildings.91UBH.Fire")
                .unwrap()
                .value,
            Value::UInt32(expected_91ubh[index].0)
        );
        assert_eq!(
            values
                .iter()
                .find(|p| p.name == "DATA.Buildings.91UBH.Fire_01")
                .unwrap()
                .value,
            Value::UInt32(expected_91ubh[index].1)
        );
        assert_eq!(
            values
                .iter()
                .find(|p| p.name == "DATA.Buildings.91UGM.Fire")
                .unwrap()
                .value,
            Value::UInt32(10)
        );
        assert_eq!(
            values
                .iter()
                .find(|p| p.name == "DATA.Buildings.91UGM.Fire_01")
                .unwrap()
                .value,
            Value::UInt32(0x8500_0600)
        );
        assert!(matches!(
            &values
                .iter()
                .find(|p| p.name == "DATA.AES.SGC85.State")
                .unwrap()
                .value,
            Value::String(s) if s.len() == 10
        ));
        assert_eq!(
            frame::decode(&Layout::Unit9To1.encode(&raw, LIMITS).unwrap(), LIMITS).unwrap(),
            raw
        );
    }
    let raw = frame::decode(&bytes(UNIT1), LIMITS).unwrap();
    let values = Layout::Unit1To9.decode("rx1", &raw).unwrap();
    assert_eq!(values.len(), 75);
    assert_eq!(
        values
            .iter()
            .find(|p| p.name == "DATA.Buildings.11UBE.Fire")
            .unwrap()
            .value,
        Value::UInt32(1)
    );
    assert_eq!(
        values
            .iter()
            .find(|p| p.name == "DATA.Buildings.11UBE.Fire_01")
            .unwrap()
            .value,
        Value::UInt32(0xC800_0700)
    );
    assert_eq!(
        values
            .iter()
            .find(|p| p.name == "DATA.Buildings.1JMF34.Fire")
            .unwrap()
            .value,
        Value::UInt32(0)
    );
    assert_eq!(
        values
            .iter()
            .find(|p| p.name == "DATA.Buildings.1JMF34.Fire_01")
            .unwrap()
            .value,
        Value::UInt32(0x8500_0300)
    );
}

#[test]
fn workbook_uncompressed_prefix_frames_are_transport_valid_but_not_full_snapshots() {
    for hex in [
        "0c00020002000900ef188e04",
        "110007000700090002850000002d11601e",
        "0c00020002000100e79257cc",
        "0d000300030001000083f9cc60",
        "0e0004000400010000004c73245a",
    ] {
        let wire = bytes(hex);
        let raw = frame::decode(&wire, LIMITS).unwrap();
        assert_eq!(frame::encode(&raw, LIMITS).unwrap(), wire);
        assert!(Layout::Unit1To9.decode("rx1", &raw).is_err());
        assert!(Layout::Unit9To1.decode("rx9", &raw).is_err());
    }
}

#[test]
fn all_golden_frame_split_boundaries_crc_and_concatenation() {
    for hex in UNIT9.iter().map(|r| r.0).chain([UNIT1]) {
        let wire = bytes(hex);
        let raw = frame::decode(&wire, LIMITS).unwrap();
        for split in 0..=wire.len() {
            let mut decoder = FrameDecoder::new(LIMITS).unwrap();
            let mut got = decoder.feed(&wire[..split]).unwrap().payloads;
            got.extend(decoder.feed(&wire[split..]).unwrap().payloads);
            assert_eq!(got, vec![raw.clone()]);
        }
        let mut corrupt = wire.clone();
        corrupt[7] ^= 1;
        assert!(frame::decode(&corrupt, LIMITS).is_err());
        let joined = [wire.clone(), wire].concat();
        assert_eq!(
            FrameDecoder::new(LIMITS)
                .unwrap()
                .feed(&joined)
                .unwrap()
                .payloads
                .len(),
            2
        );
    }
}

#[test]
fn identity_length_unknown_state_and_point_table_are_strict() {
    let mut raw = frame::decode(&bytes(UNIT9[0].0), LIMITS).unwrap();
    for n in 0..raw.len() {
        assert!(Layout::Unit9To1.decode("rx9", &raw[..n]).is_err());
    }
    raw[0] = 1;
    assert!(Layout::Unit9To1.decode("rx9", &raw).is_err());
    raw[0] = 9;
    raw[50..55].copy_from_slice(&[0xff, 0x12, 0x34, 0x56, 0x78]);
    let values = Layout::Unit9To1.decode("rx9", &raw).unwrap();
    let state = values
        .iter()
        .find(|p| p.name == "DATA.Buildings.91UBH.Fire")
        .unwrap();
    assert_eq!(state.quality, Quality::Good);
    assert_eq!(state.value, Value::UInt32(0xff));
    let extra = values
        .iter()
        .find(|p| p.name == "DATA.Buildings.91UBH.Fire_01")
        .unwrap();
    assert_eq!(extra.quality, Quality::Good);
    assert_eq!(extra.value, Value::UInt32(0x1234_5678));
    for name in ["unit1-receiver", "unit9-receiver"] {
        let path =
            std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(format!("examples/{name}.toml"));
        let loaded = config::load(&path).unwrap();
        config::validate_adapters(&loaded.config).unwrap();
        let missing = loaded
            .points_text
            .lines()
            .take(2)
            .collect::<Vec<_>>()
            .join("\n");
        assert!(config::parse(&loaded.config_text, &missing).is_err());
    }
}

#[test]
fn unsolicited_protocol_has_no_query_and_opc_preserves_alarm_vs_quality() {
    let path =
        std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml");
    let loaded = config::load(&path).unwrap();
    let store = PointStore::new(&loaded.config, &loaded.points);
    let task = &loaded.config.ports[0].tasks[0];
    let mut protocol = ReportProtocol(Layout::Unit9To1);
    assert!(protocol.unsolicited());
    assert!(protocol.request(task).is_err());
    let raw = frame::decode(&bytes(UNIT9[2].0), LIMITS).unwrap();
    let Response::Matched(values) = protocol.response(task, &raw).unwrap() else {
        panic!("not matched")
    };
    store
        .publish(&task.id, &values, chrono::Utc::now())
        .unwrap();
    let name = "DATA.Buildings.91UBH.Fire";
    let extra_name = "DATA.Buildings.91UBH.Fire_01";
    let sample = store.sample(name).unwrap();
    assert_eq!(sample.value, Value::UInt32(1));
    assert_eq!(sample.quality, Quality::Good);
    let extra_sample = store.sample(extra_name).unwrap();
    assert_eq!(extra_sample.value, Value::UInt32(0xC800_0700));
    assert_eq!(extra_sample.quality, Quality::Good);
    assert_eq!(
        rcd_communicate::opc::data_value(&sample).status,
        Some(opcua::types::StatusCode::Good)
    );
    store
        .fail(&task.id, Quality::NoCommunication, "peer silent")
        .unwrap();
    let failed = store.sample(name).unwrap();
    assert_eq!(failed.value, Value::UInt32(0));
    assert_eq!(failed.source_timestamp, sample.source_timestamp);
    let failed_extra = store.sample(extra_name).unwrap();
    assert_eq!(failed_extra.value, Value::UInt32(0));
    assert_eq!(failed_extra.source_timestamp, extra_sample.source_timestamp);
}
