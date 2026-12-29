use std::collections::HashSet;
use std::ffi::{CStr, CString};
use std::{mem, ptr};

use regex::Regex;
use winapi::shared::guiddef::*;
use winapi::shared::minwindef::*;
use winapi::shared::winerror::*;
use winapi::um::cfgmgr32::*;
use winapi::um::cguid::GUID_NULL;
use winapi::um::errhandlingapi::GetLastError;
use winapi::um::handleapi::INVALID_HANDLE_VALUE;
use winapi::um::setupapi::*;
use winapi::um::winnt::{KEY_READ, REG_SZ};
use winapi::um::winreg::*;

use crate::{Error, ErrorKind, Result, SerialPortInfo, SerialPortType, UsbPortInfo};

/// According to the MSDN docs, we should use SetupDiGetClassDevs, SetupDiEnumDeviceInfo
/// and SetupDiGetDeviceInstanceId in order to enumerate devices.
/// https://msdn.microsoft.com/en-us/windows/hardware/drivers/install/enumerating-installed-devices
fn get_ports_guids() -> Result<Vec<GUID>> {
    // SetupDiGetClassDevs returns the devices associated with a particular class of devices.
    // We want the list of devices which are listed as COM ports (generally those that show up in the
    // Device Manager as "Ports (COM & LPT)" which is otherwise known as the "Ports" class).
    //
    // The list of system defined classes can be found here:
    // https://learn.microsoft.com/en-us/windows-hardware/drivers/install/system-defined-device-setup-classes-available-to-vendors
    let class_names = [
        // Note; since names are valid UTF-8, unwrap can't fail
        CString::new("Ports").unwrap(),
        CString::new("Modem").unwrap(),
    ];
    let mut guids: Vec<GUID> = Vec::new();
    for class_name in class_names {
        let mut num_guids: DWORD = 1; // Initially assume that there is only 1 guid per name.
        let class_start_idx = guids.len(); // start idx for this name (for potential resize with multiple guids)

        // first attempt with size == 1, second with the size returned from the first try
        for _ in 0..2 {
            guids.resize(class_start_idx + num_guids as usize, GUID_NULL);
            let guid_buffer = &mut guids[class_start_idx..];
            // Find out how many GUIDs are associated with this class name.  num_guids will tell us how many there actually are.
            let res = unsafe {
                SetupDiClassGuidsFromNameA(
                    class_name.as_ptr(),
                    guid_buffer.as_mut_ptr(),
                    guid_buffer.len() as DWORD,
                    &mut num_guids,
                )
            };
            if res == FALSE {
                let err = unsafe { GetLastError() };
                if err == ERROR_INSUFFICIENT_BUFFER && (num_guids as usize) > guid_buffer.len() {
                    continue; // retry with resized buffer
                }
                return Err(Error::new(
                    ErrorKind::Unknown,
                    "Unable to determine number of Ports GUIDs",
                ));
            }
            let len_cmp = guid_buffer.len().cmp(&(num_guids as usize));
            // under allocated
            if len_cmp == std::cmp::Ordering::Less {
                continue; // retry
            }
            // allocation > required len
            else if len_cmp == std::cmp::Ordering::Greater {
                guids.truncate(class_start_idx + num_guids as usize);
            }
            break; // next name
        }
    }
    Ok(guids)
}

/// Windows usb port information can be determined by the port's HWID string.
///
/// This function parses the HWID string using regex, and returns the USB port
/// information if the hardware ID can be parsed correctly. The manufacturer
/// and product names cannot be determined from the HWID string, so those are
/// set as None.
///
/// For composite USB devices, the HWID string will be for the interface. In
/// this case, the parent HWID string must be provided so that the correct
/// serial number can be determined.
///
/// Some HWID examples are:
///   - MicroPython pyboard:    USB\VID_F055&PID_9802\385435603432
///   - BlackMagic GDB Server:  USB\VID_1D50&PID_6018&MI_00\6&A694CA9&0&0000
///   - BlackMagic UART port:   USB\VID_1D50&PID_6018&MI_02\6&A694CA9&0&0002
///   - FTDI Serial Adapter:    FTDIBUS\VID_0403+PID_6001+A702TB52A\0000
fn parse_usb_port_info(hardware_id: &str, parent_hardware_id: Option<&str>) -> Option<UsbPortInfo> {
    let re = Regex::new(concat!(
        r"VID_(?P<vid>[[:xdigit:]]{4})",
        r"[&+]PID_(?P<pid>[[:xdigit:]]{4})",
        r"(?:[&+]MI_(?P<iid>[[:xdigit:]]{2})){0,1}",
        r"([\\+](?P<serial>\w+))?"
    ))
    .unwrap();

    let mut caps = re.captures(hardware_id)?;

    let interface = caps
        .name("iid")
        .and_then(|m| u8::from_str_radix(m.as_str(), 16).ok());

    if interface.is_some() {
        // If this is a composite device, we need to parse the parent's HWID to get the correct information.
        caps = re.captures(parent_hardware_id?)?;
    }

    Some(UsbPortInfo {
        vid: u16::from_str_radix(&caps[1], 16).ok()?,
        pid: u16::from_str_radix(&caps[2], 16).ok()?,
        serial_number: caps.name("serial").map(|m| {
            let m = m.as_str();
            if m.contains('&') {
                m.split('&').nth(1).unwrap().to_string()
            } else {
                m.to_string()
            }
        }),
        manufacturer: None,
        product: None,
        #[cfg(feature = "usbportinfo-interface")]
        interface: interface,
    })
}

fn is_reg_success(status: LSTATUS) -> bool {
    status == ERROR_SUCCESS as LSTATUS
}

fn utf16_from_byte_len(buf: &[u16], byte_len: DWORD) -> String {
    let code_units = (byte_len as usize / mem::size_of::<u16>()).min(buf.len());
    let slice = &buf[..code_units];
    let end = slice.iter().position(|&c| c == 0).unwrap_or(slice.len());
    String::from_utf16_lossy(&slice[..end])
}

fn merge_registry_ports(ports: &mut Vec<SerialPortInfo>, mut raw_ports_set: HashSet<String>) {
    // remove any duplicates. HashSet makes this relatively cheap
    for port in ports.iter() {
        raw_ports_set.remove(&port.port_name);
    }
    // add remaining ports as "unknown" type
    for raw_port in raw_ports_set {
        if !raw_port.is_empty() {
            ports.push(SerialPortInfo {
                port_name: raw_port,
                port_type: SerialPortType::Unknown,
            });
        }
    }
}

struct PortDevices {
    /// Handle to a device information set.
    hdi: HDEVINFO,

    /// Index used by iterator.
    dev_idx: DWORD,
}

impl PortDevices {
    // Creates PortDevices object which represents the set of devices associated with a particular
    // Ports class (given by `guid`).
    pub fn new(guid: &GUID) -> Option<Self> {
        let hdi =
            unsafe { SetupDiGetClassDevsW(guid, ptr::null(), ptr::null_mut(), DIGCF_PRESENT) };
        if hdi == INVALID_HANDLE_VALUE {
            None
        } else {
            Some(PortDevices { hdi, dev_idx: 0 })
        }
    }
}

impl Iterator for PortDevices {
    type Item = PortDevice;

    /// Iterator which returns a PortDevice from the set of PortDevices associated with a
    /// particular PortDevices class (guid).
    fn next(&mut self) -> Option<PortDevice> {
        if self.hdi == INVALID_HANDLE_VALUE {
            return None;
        }
        let mut port_dev = PortDevice {
            hdi: self.hdi,
            devinfo_data: SP_DEVINFO_DATA {
                cbSize: mem::size_of::<SP_DEVINFO_DATA>() as DWORD,
                ClassGuid: GUID_NULL,
                DevInst: 0,
                Reserved: 0,
            },
        };
        let res =
            unsafe { SetupDiEnumDeviceInfo(self.hdi, self.dev_idx, &mut port_dev.devinfo_data) };
        if res == FALSE {
            None
        } else {
            self.dev_idx += 1;
            Some(port_dev)
        }
    }
}

impl Drop for PortDevices {
    fn drop(&mut self) {
        if self.hdi != INVALID_HANDLE_VALUE {
            // Release the PortDevices object allocated in the constructor.
            unsafe {
                SetupDiDestroyDeviceInfoList(self.hdi);
            }
        }
    }
}

struct PortDevice {
    /// Handle to a device information set.
    hdi: HDEVINFO,

    /// Information associated with this device.
    pub devinfo_data: SP_DEVINFO_DATA,
}

impl PortDevice {
    // Retrieves the device instance id string associated with this device's parent.
    // This is useful for determining the serial number of a composite USB device.
    fn parent_instance_id(&mut self) -> Option<String> {
        let mut result_buf = [0i8; MAX_PATH];
        let mut parent_device_instance_id = 0;

        let res =
            unsafe { CM_Get_Parent(&mut parent_device_instance_id, self.devinfo_data.DevInst, 0) };
        if res == CR_SUCCESS {
            let res = unsafe {
                CM_Get_Device_IDA(
                    parent_device_instance_id,
                    result_buf.as_mut_ptr(),
                    (result_buf.len() - 1) as ULONG,
                    0,
                )
            };

            if res == CR_SUCCESS {
                let end_of_buffer = result_buf.len() - 1;
                result_buf[end_of_buffer] = 0;
                Some(unsafe {
                    CStr::from_ptr(result_buf.as_ptr())
                        .to_string_lossy()
                        .into_owned()
                })
            } else {
                None
            }
        } else {
            None
        }
    }

    // Retrieves the device instance id string associated with this device. Some examples of
    // instance id strings are:
    //  MicroPython Board:  USB\VID_F055&PID_9802\385435603432
    //  FTDI USB Adapter:   FTDIBUS\VID_0403+PID_6001+A702TB52A\0000
    //  Black Magic Probe (Composite device with 2 UARTS):
    //      GDB Port:       USB\VID_1D50&PID_6018&MI_00\6&A694CA9&0&0000
    //      UART Port:      USB\VID_1D50&PID_6018&MI_02\6&A694CA9&0&0002
    fn instance_id(&mut self) -> Option<String> {
        let mut result_buf = [0i8; MAX_PATH];
        let res = unsafe {
            SetupDiGetDeviceInstanceIdA(
                self.hdi,
                &mut self.devinfo_data,
                result_buf.as_mut_ptr(),
                (result_buf.len() - 1) as DWORD,
                ptr::null_mut(),
            )
        };
        if res == FALSE {
            // Try to retrieve hardware id property.
            self.property(SPDRP_HARDWAREID)
        } else {
            let end_of_buffer = result_buf.len() - 1;
            result_buf[end_of_buffer] = 0;
            Some(unsafe {
                CStr::from_ptr(result_buf.as_ptr())
                    .to_string_lossy()
                    .into_owned()
            })
        }
    }

    /// Retrieves the problem status of this device. For example, `CM_PROB_DISABLED` indicates
    /// the device has been disabled in Device Manager.
    fn problem(&mut self) -> Option<ULONG> {
        let mut status = 0;
        let mut problem_number = 0;
        let res = unsafe {
            CM_Get_DevNode_Status(
                &mut status,
                &mut problem_number,
                self.devinfo_data.DevInst,
                0,
            )
        };
        if res == CR_SUCCESS {
            Some(problem_number)
        } else {
            None
        }
    }

    // Retrieves the port name (i.e. COM6) associated with this device.
    pub fn name(&mut self) -> Option<String> {
        let hkey = unsafe {
            SetupDiOpenDevRegKey(
                self.hdi,
                &mut self.devinfo_data,
                DICS_FLAG_GLOBAL,
                0,
                DIREG_DEV,
                KEY_READ,
            )
        };
        if hkey == INVALID_HANDLE_VALUE as HKEY || hkey.is_null() {
            return None;
        }

        let mut port_name_buffer = [0u16; MAX_PATH];
        let mut port_name_byte_len = mem::size_of_val(&port_name_buffer) as DWORD;
        let value_name: Vec<u16> = "PortName".encode_utf16().chain(Some(0)).collect();

        let res = unsafe {
            RegQueryValueExW(
                hkey,
                value_name.as_ptr(),
                ptr::null_mut(),
                ptr::null_mut(),
                port_name_buffer.as_mut_ptr() as *mut u8,
                &mut port_name_byte_len,
            )
        };
        unsafe { RegCloseKey(hkey) };

        if !is_reg_success(res) {
            return None;
        }

        let port_name = utf16_from_byte_len(&port_name_buffer, port_name_byte_len);
        if port_name.is_empty() {
            None
        } else {
            Some(port_name)
        }
    }

    // Determines the port_type for this device, and if it's a USB port populate the various fields.
    pub fn port_type(&mut self) -> SerialPortType {
        self.instance_id()
            .map(|s| (s, self.parent_instance_id())) // Get parent instance id if it exists.
            .and_then(|(d, p)| parse_usb_port_info(&d, p.as_deref()))
            .map(|mut info: UsbPortInfo| {
                info.manufacturer = self.property(SPDRP_MFG);
                info.product = self.property(SPDRP_FRIENDLYNAME);
                SerialPortType::UsbPort(info)
            })
            .unwrap_or(SerialPortType::Unknown)
    }

    // Retrieves a device property and returns it, if it exists. Returns None if the property
    // doesn't exist.
    fn property(&mut self, property_id: DWORD) -> Option<String> {
        let mut property_buf = vec![0u16; MAX_PATH];
        let mut required_size: DWORD = 0;

        let mut res = unsafe {
            SetupDiGetDeviceRegistryPropertyW(
                self.hdi,
                &mut self.devinfo_data,
                property_id,
                ptr::null_mut(),
                property_buf.as_mut_ptr() as PBYTE,
                (property_buf.len() * mem::size_of::<u16>()) as DWORD,
                &mut required_size,
            )
        };

        if res == FALSE {
            if unsafe { GetLastError() } != ERROR_INSUFFICIENT_BUFFER || required_size == 0 {
                return None;
            }
            let needed_units = (required_size as usize).saturating_add(mem::size_of::<u16>() - 1)
                / mem::size_of::<u16>();
            property_buf.resize(needed_units, 0);
            let mut actual_size: DWORD = 0;
            res = unsafe {
                SetupDiGetDeviceRegistryPropertyW(
                    self.hdi,
                    &mut self.devinfo_data,
                    property_id,
                    ptr::null_mut(),
                    property_buf.as_mut_ptr() as PBYTE,
                    (property_buf.len() * mem::size_of::<u16>()) as DWORD,
                    &mut actual_size,
                )
            };
            if res == FALSE {
                return None;
            }
            required_size = actual_size;
        }

        // Using the unicode version of 'SetupDiGetDeviceRegistryProperty' seems to report the
        // entire mfg registry string. This typically includes some driver information that we should discard.
        // Example string: 'FTDI5.inf,%ftdi%;FTDI'
        let byte_len = if required_size > 0 {
            required_size
        } else {
            (property_buf.len() * mem::size_of::<u16>()) as DWORD
        };
        utf16_from_byte_len(&property_buf, byte_len)
            .split(';')
            .next_back()
            .map(str::to_string)
    }
}

/// Not all COM ports are listed under the "Ports" device class
/// The full list of COM ports is available from the registry at
/// HKEY_LOCAL_MACHINE\HARDWARE\DEVICEMAP\SERIALCOMM
///
/// port of https://learn.microsoft.com/en-us/windows/win32/sysinfo/enumerating-registry-subkeys
fn get_registry_com_ports() -> HashSet<String> {
    let mut ports_list = HashSet::new();

    let reg_key: Vec<u16> = r"HARDWARE\DEVICEMAP\SERIALCOMM"
        .encode_utf16()
        .chain(Some(0))
        .collect();
    let mut ports_key: HKEY = ptr::null_mut();

    // SAFETY: ffi, all inputs are correct
    let open_res = unsafe {
        RegOpenKeyExW(
            HKEY_LOCAL_MACHINE,
            reg_key.as_ptr(),
            0,
            KEY_READ,
            &mut ports_key,
        )
    };
    if is_reg_success(open_res) && !ports_key.is_null() && ports_key != INVALID_HANDLE_VALUE as HKEY
    {
        let mut num_key_values: DWORD = 0;
        let mut longest_value_name: DWORD = 0;
        let mut longest_value_data: DWORD = 0;
        // SAFETY: ffi, all inputs are correct
        let query_res = unsafe {
            RegQueryInfoKeyW(
                ports_key,
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                &mut num_key_values,
                &mut longest_value_name,
                &mut longest_value_data,
                ptr::null_mut(),
                ptr::null_mut(),
            )
        };
        if is_reg_success(query_res) {
            let name_units = (longest_value_name as usize)
                .saturating_add(1)
                .max(MAX_PATH);
            let data_units = ((longest_value_data as usize)
                .saturating_add(mem::size_of::<u16>() - 1)
                / mem::size_of::<u16>())
            .max(100);
            let mut val_name_buff = vec![0u16; name_units];
            let mut val_data = vec![0u16; data_units];

            for idx in 0..num_key_values {
                let mut val_name_size = val_name_buff.len() as DWORD;
                let mut value_type: DWORD = 0;
                let mut data_byte_size = (val_data.len() * mem::size_of::<u16>()) as DWORD;
                // SAFETY: ffi, all inputs are correct
                let res = unsafe {
                    RegEnumValueW(
                        ports_key,
                        idx,
                        val_name_buff.as_mut_ptr(),
                        &mut val_name_size,
                        ptr::null_mut(),
                        &mut value_type,
                        val_data.as_mut_ptr() as LPBYTE,
                        &mut data_byte_size,
                    )
                };
                if res == ERROR_NO_MORE_ITEMS as LSTATUS {
                    break;
                }
                if !is_reg_success(res) || value_type != REG_SZ {
                    continue;
                }

                let port = utf16_from_byte_len(&val_data, data_byte_size);
                if !port.is_empty() {
                    ports_list.insert(port);
                }
            }
        }
        // SAFETY: ffi, all inputs are correct
        unsafe { RegCloseKey(ports_key) };
    }
    ports_list
}

/// List available serial ports on the system.
pub fn available_ports() -> Result<Vec<SerialPortInfo>> {
    let mut ports = Vec::new();
    for guid in get_ports_guids()? {
        if let Some(port_devices) = PortDevices::new(&guid) {
            for mut port_device in port_devices {
                // Ignore nonfunctional devices
                if port_device.problem() != Some(0) {
                    continue;
                }

                let port_name = match port_device.name() {
                    Some(name) => name,
                    None => continue,
                };

                debug_assert!(
                    port_name.as_bytes().last().map_or(true, |c| *c != b'\0'),
                    "port_name has a trailing nul: {:?}",
                    port_name
                );

                // This technique also returns parallel ports, so we filter these out.
                if port_name.starts_with("LPT") {
                    continue;
                }

                ports.push(SerialPortInfo {
                    port_name,
                    port_type: port_device.port_type(),
                });
            }
        }
    }
    // Unconditionally merge registry-only ports (e.g. virtual or PCIe serial ports
    // not listed under the SetupAPI Ports/Modem classes).
    merge_registry_ports(&mut ports, get_registry_com_ports());
    Ok(ports)
}

#[test]
fn test_parsing_usb_port_information() {
    let bm_uart_hwid = r"USB\VID_1D50&PID_6018&MI_02\6&A694CA9&0&0000";
    let bm_parent_hwid = r"USB\VID_1D50&PID_6018\85A12F01";
    let info = parse_usb_port_info(bm_uart_hwid, Some(bm_parent_hwid)).unwrap();

    assert_eq!(info.vid, 0x1D50);
    assert_eq!(info.pid, 0x6018);
    assert_eq!(info.serial_number, Some("85A12F01".to_string()));
    #[cfg(feature = "usbportinfo-interface")]
    assert_eq!(info.interface, Some(2));

    let ftdi_serial_hwid = r"FTDIBUS\VID_0403+PID_6001+A702TB52A\0000";
    let info = parse_usb_port_info(ftdi_serial_hwid, None).unwrap();

    assert_eq!(info.vid, 0x0403);
    assert_eq!(info.pid, 0x6001);
    assert_eq!(info.serial_number, Some("A702TB52A".to_string()));
    #[cfg(feature = "usbportinfo-interface")]
    assert_eq!(info.interface, None);

    let pyboard_hwid = r"USB\VID_F055&PID_9802\385435603432";
    let info = parse_usb_port_info(pyboard_hwid, None).unwrap();

    assert_eq!(info.vid, 0xF055);
    assert_eq!(info.pid, 0x9802);
    assert_eq!(info.serial_number, Some("385435603432".to_string()));
    #[cfg(feature = "usbportinfo-interface")]
    assert_eq!(info.interface, None);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn is_reg_success_rejects_positive_win32_error_codes() {
        assert!(is_reg_success(ERROR_SUCCESS as LSTATUS));
        assert!(!is_reg_success(ERROR_FILE_NOT_FOUND as LSTATUS));
        assert!(!is_reg_success(ERROR_ACCESS_DENIED as LSTATUS));
        assert!(!is_reg_success(ERROR_MORE_DATA as LSTATUS));
        assert!(!is_reg_success(ERROR_NO_MORE_ITEMS as LSTATUS));
        assert!(!is_reg_success(-1));
    }

    #[test]
    fn utf16_from_byte_len_handles_byte_counts_and_clamping() {
        let mut buf = [b'X' as u16; 16];
        let encoded: Vec<u16> = "COM10".encode_utf16().chain(Some(0)).collect();
        buf[..encoded.len()].copy_from_slice(&encoded);
        // 6 UTF-16 code units = 12 bytes
        assert_eq!(utf16_from_byte_len(&buf, 12), "COM10");

        // Exact byte length without trailing NUL must stop at byte_len / 2, not bleed into 'X'.
        let no_nul: Vec<u16> = "COM3".encode_utf16().collect();
        buf[..no_nul.len()].copy_from_slice(&no_nul);
        assert_eq!(utf16_from_byte_len(&buf, 8), "COM3");

        // Odd byte length truncates cleanly to whole UTF-16 code units without panic.
        assert_eq!(utf16_from_byte_len(&buf, 7), "COM");

        // Oversized byte length clamps to buffer length without panic.
        assert_eq!(utf16_from_byte_len(&encoded, 1024), "COM10");

        // Zero byte length returns empty string.
        assert_eq!(utf16_from_byte_len(&buf, 0), "");
    }

    #[test]
    fn merge_registry_ports_merges_unconditionally_even_when_fewer_or_equal() {
        let usb_type = SerialPortType::UsbPort(UsbPortInfo {
            vid: 0x0403,
            pid: 0x6001,
            serial_number: None,
            manufacturer: None,
            product: None,
            #[cfg(feature = "usbportinfo-interface")]
            interface: None,
        });

        // Case 1: raw_ports_set.len() == ports.len(), with a distinct registry-only port
        let mut ports = vec![
            SerialPortInfo {
                port_name: "COM1".to_string(),
                port_type: usb_type.clone(),
            },
            SerialPortInfo {
                port_name: "COM2".to_string(),
                port_type: SerialPortType::Unknown,
            },
        ];
        let raw_ports: HashSet<String> = ["COM1", "COM10", ""]
            .into_iter()
            .map(str::to_string)
            .collect();
        merge_registry_ports(&mut ports, raw_ports);

        assert_eq!(ports.len(), 3);
        assert_eq!(ports[0].port_name, "COM1");
        assert_eq!(ports[0].port_type, usb_type);
        assert!(ports
            .iter()
            .any(|p| p.port_name == "COM10" && p.port_type == SerialPortType::Unknown));

        // Case 2: raw_ports_set.len() < ports.len(), with a distinct registry-only port
        let raw_ports_smaller: HashSet<String> =
            ["COM20"].into_iter().map(str::to_string).collect();
        merge_registry_ports(&mut ports, raw_ports_smaller);
        assert_eq!(ports.len(), 4);
        assert!(ports
            .iter()
            .any(|p| p.port_name == "COM20" && p.port_type == SerialPortType::Unknown));
    }

    #[test]
    fn available_ports_returns_valid_non_empty_names() {
        let ports = available_ports().expect("available_ports should succeed on Windows");
        for port in ports {
            assert!(!port.port_name.is_empty());
            assert!(!port.port_name.ends_with('\0'));
            assert!(!port.port_name.starts_with("LPT"));
        }
    }
}
