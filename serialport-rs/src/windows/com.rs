use std::mem::MaybeUninit;
use std::os::windows::prelude::*;
use std::time::Duration;
use std::{io, ptr};

use winapi::shared::minwindef::*;
use winapi::um::commapi::*;
use winapi::um::fileapi::*;
use winapi::um::handleapi::*;
use winapi::um::processthreadsapi::GetCurrentProcess;
use winapi::um::winbase::*;
use winapi::um::winnt::{
    DUPLICATE_SAME_ACCESS, FILE_ATTRIBUTE_NORMAL, GENERIC_READ, GENERIC_WRITE, HANDLE, MAXDWORD,
};

use crate::windows::dcb;
use crate::{
    ClearBuffer, DataBits, Error, ErrorKind, FlowControl, Parity, Result, SerialPort,
    SerialPortBuilder, StopBits,
};

/// A serial port implementation for Windows COM ports
///
/// The port will be closed when the value is dropped. However, this struct
/// should not be instantiated directly by using `COMPort::open()`, instead use
/// the cross-platform `serialport::open()` or
/// `serialport::open_with_settings()`.
#[derive(Debug)]
pub struct COMPort {
    handle: HANDLE,
    timeout: Duration,
    port_name: Option<String>,
}

unsafe impl Send for COMPort {}

fn encode_port_name(path: &str) -> Vec<u16> {
    let has_device_prefix = path.starts_with(r"\\.\") || path.starts_with(r"\\?\");
    let prefix = if has_device_prefix { "" } else { r"\\.\" };
    let mut name = Vec::<u16>::with_capacity(prefix.len() + path.len() + 1);
    name.extend(prefix.encode_utf16());
    name.extend(path.encode_utf16());
    name.push(0);
    name
}

fn comm_timeouts_for_duration(timeout: Duration) -> COMMTIMEOUTS {
    if timeout.is_zero() {
        // Immediate non-blocking read with whatever bytes are already buffered.
        // Win32 treats WriteTotalTimeoutMultiplier=0 && WriteTotalTimeoutConstant=0 as
        // infinite write blocking, so clamp write timeout to the minimum non-zero 1 ms.
        COMMTIMEOUTS {
            ReadIntervalTimeout: MAXDWORD,
            ReadTotalTimeoutMultiplier: 0,
            ReadTotalTimeoutConstant: 0,
            WriteTotalTimeoutMultiplier: 0,
            WriteTotalTimeoutConstant: 1,
        }
    } else {
        // Clamp sub-millisecond non-zero timeouts up to 1 ms so Win32 never treats 0 as
        // infinite blocking, and cap at MAXDWORD - 1 because MAXDWORD has special meaning
        // in ReadTotalTimeoutConstant.
        let milliseconds = timeout.as_millis();
        let ms = if milliseconds == 0 {
            1
        } else {
            milliseconds.min(u128::from(MAXDWORD - 1)) as DWORD
        };

        // Return immediately as soon as at least one byte is available, or wait up to `ms`
        // milliseconds for the first byte to arrive.
        COMMTIMEOUTS {
            ReadIntervalTimeout: MAXDWORD,
            ReadTotalTimeoutMultiplier: MAXDWORD,
            ReadTotalTimeoutConstant: ms,
            WriteTotalTimeoutMultiplier: 0,
            WriteTotalTimeoutConstant: ms,
        }
    }
}

impl COMPort {
    /// Opens a COM port as a serial device.
    ///
    /// `port` should be the name of a COM port, e.g., `COM1`.
    ///
    /// If the COM port handle needs to be opened with special flags, use
    /// `from_raw_handle` method to create the `COMPort`. Note that you should
    /// set the different settings before using the serial port using `set_all`.
    ///
    /// ## Errors
    ///
    /// * `NoDevice` if the device could not be opened. This could indicate that
    ///   the device is already in use.
    /// * `InvalidInput` if `port` is not a valid device name.
    /// * `Io` for any other I/O error while opening or initializing the device.
    pub fn open(builder: &SerialPortBuilder) -> Result<COMPort> {
        let name = encode_port_name(&builder.path);

        let handle = unsafe {
            CreateFileW(
                name.as_ptr(),
                GENERIC_READ | GENERIC_WRITE,
                0,
                ptr::null_mut(),
                OPEN_EXISTING,
                FILE_ATTRIBUTE_NORMAL,
                0 as HANDLE,
            )
        };

        if handle == INVALID_HANDLE_VALUE {
            return Err(super::error::last_os_error());
        }

        // create the COMPort here so the handle is getting closed
        // if one of the calls to `get_dcb()` or `set_dcb()` fails
        let mut com = COMPort::open_from_raw_handle(handle as RawHandle);

        let mut dcb = dcb::get_dcb(handle)?;
        dcb::init(&mut dcb);
        dcb::set_baud_rate(&mut dcb, builder.baud_rate);
        dcb::set_data_bits(&mut dcb, builder.data_bits);
        dcb::set_parity(&mut dcb, builder.parity);
        dcb::set_stop_bits(&mut dcb, builder.stop_bits);
        dcb::set_flow_control(&mut dcb, builder.flow_control);
        dcb::set_dcb(handle, dcb)?;

        com.set_timeout(builder.timeout)?;
        com.port_name = Some(builder.path.clone());
        Ok(com)
    }

    /// Attempts to clone the `SerialPort`. This allow you to write and read simultaneously from the
    /// same serial connection. Please note that if you want a real asynchronous serial port you
    /// should look at [mio-serial](https://crates.io/crates/mio-serial) or
    /// [tokio-serial](https://crates.io/crates/tokio-serial).
    ///
    /// Also, you must be very careful when changing the settings of a cloned `SerialPort` : since
    /// the settings are cached on a per object basis, trying to modify them from two different
    /// objects can cause some nasty behavior.
    ///
    /// This is the same as `SerialPort::try_clone()` but returns the concrete type instead.
    ///
    /// # Errors
    ///
    /// This function returns an error if the serial port couldn't be cloned.
    pub fn try_clone_native(&self) -> Result<COMPort> {
        let process_handle: HANDLE = unsafe { GetCurrentProcess() };
        let mut cloned_handle: HANDLE = INVALID_HANDLE_VALUE;
        unsafe {
            let duplicated = DuplicateHandle(
                process_handle,
                self.handle,
                process_handle,
                &mut cloned_handle,
                0,
                FALSE,
                DUPLICATE_SAME_ACCESS,
            );
            if duplicated != 0 && cloned_handle != INVALID_HANDLE_VALUE && !cloned_handle.is_null()
            {
                Ok(COMPort {
                    handle: cloned_handle,
                    port_name: self.port_name.clone(),
                    timeout: self.timeout,
                })
            } else {
                Err(super::error::last_os_error())
            }
        }
    }

    fn escape_comm_function(&mut self, function: DWORD) -> Result<()> {
        match unsafe { EscapeCommFunction(self.handle, function) } {
            0 => Err(super::error::last_os_error()),
            _ => Ok(()),
        }
    }

    fn read_pin(&mut self, pin: DWORD) -> Result<bool> {
        let mut status: DWORD = 0;

        match unsafe { GetCommModemStatus(self.handle, &mut status) } {
            0 => Err(super::error::last_os_error()),
            _ => Ok(status & pin != 0),
        }
    }

    fn open_from_raw_handle(handle: RawHandle) -> Self {
        // It is not trivial to get the file path corresponding to a handle.
        // We'll punt and set it `None` here.
        COMPort {
            handle: handle as HANDLE,
            timeout: Duration::from_millis(100),
            port_name: None,
        }
    }
}

impl Drop for COMPort {
    fn drop(&mut self) {
        unsafe {
            CloseHandle(self.handle);
        }
    }
}

impl AsRawHandle for COMPort {
    fn as_raw_handle(&self) -> RawHandle {
        self.handle as RawHandle
    }
}

impl FromRawHandle for COMPort {
    unsafe fn from_raw_handle(handle: RawHandle) -> Self {
        COMPort::open_from_raw_handle(handle)
    }
}

impl io::Read for COMPort {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if buf.is_empty() {
            return Ok(0);
        }

        let mut len: DWORD = 0;
        let to_read = buf.len().min(DWORD::MAX as usize) as DWORD;

        match unsafe {
            ReadFile(
                self.handle,
                buf.as_mut_ptr() as LPVOID,
                to_read,
                &mut len,
                ptr::null_mut(),
            )
        } {
            0 => Err(io::Error::last_os_error()),
            _ => {
                if len != 0 {
                    Ok(len as usize)
                } else {
                    Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "Operation timed out",
                    ))
                }
            }
        }
    }
}

impl io::Write for COMPort {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if buf.is_empty() {
            return Ok(0);
        }

        let mut len: DWORD = 0;
        let to_write = buf.len().min(DWORD::MAX as usize) as DWORD;

        match unsafe {
            WriteFile(
                self.handle,
                buf.as_ptr() as LPVOID,
                to_write,
                &mut len,
                ptr::null_mut(),
            )
        } {
            0 => Err(io::Error::last_os_error()),
            _ => {
                if len != 0 {
                    Ok(len as usize)
                } else {
                    Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "Operation timed out",
                    ))
                }
            }
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match unsafe { FlushFileBuffers(self.handle) } {
            0 => Err(io::Error::last_os_error()),
            _ => Ok(()),
        }
    }
}

impl SerialPort for COMPort {
    fn name(&self) -> Option<String> {
        self.port_name.clone()
    }

    fn timeout(&self) -> Duration {
        self.timeout
    }

    fn set_timeout(&mut self, timeout: Duration) -> Result<()> {
        let mut timeouts = comm_timeouts_for_duration(timeout);

        if unsafe { SetCommTimeouts(self.handle, &mut timeouts) } == 0 {
            return Err(super::error::last_os_error());
        }

        self.timeout = timeout;
        Ok(())
    }

    fn write_request_to_send(&mut self, level: bool) -> Result<()> {
        if level {
            self.escape_comm_function(SETRTS)
        } else {
            self.escape_comm_function(CLRRTS)
        }
    }

    fn write_data_terminal_ready(&mut self, level: bool) -> Result<()> {
        if level {
            self.escape_comm_function(SETDTR)
        } else {
            self.escape_comm_function(CLRDTR)
        }
    }

    fn read_clear_to_send(&mut self) -> Result<bool> {
        self.read_pin(MS_CTS_ON)
    }

    fn read_data_set_ready(&mut self) -> Result<bool> {
        self.read_pin(MS_DSR_ON)
    }

    fn read_ring_indicator(&mut self) -> Result<bool> {
        self.read_pin(MS_RING_ON)
    }

    fn read_carrier_detect(&mut self) -> Result<bool> {
        self.read_pin(MS_RLSD_ON)
    }

    fn baud_rate(&self) -> Result<u32> {
        let dcb = dcb::get_dcb(self.handle)?;
        Ok(dcb.BaudRate as u32)
    }

    fn data_bits(&self) -> Result<DataBits> {
        let dcb = dcb::get_dcb(self.handle)?;
        match dcb.ByteSize {
            5 => Ok(DataBits::Five),
            6 => Ok(DataBits::Six),
            7 => Ok(DataBits::Seven),
            8 => Ok(DataBits::Eight),
            _ => Err(Error::new(
                ErrorKind::Unknown,
                "Invalid data bits setting encountered",
            )),
        }
    }

    fn parity(&self) -> Result<Parity> {
        let dcb = dcb::get_dcb(self.handle)?;
        match dcb.Parity {
            ODDPARITY => Ok(Parity::Odd),
            EVENPARITY => Ok(Parity::Even),
            MARKPARITY => Ok(Parity::Mark),
            SPACEPARITY => Ok(Parity::Space),
            NOPARITY => Ok(Parity::None),
            _ => Err(Error::new(
                ErrorKind::Unknown,
                "Invalid parity bits setting encountered",
            )),
        }
    }

    fn stop_bits(&self) -> Result<StopBits> {
        let dcb = dcb::get_dcb(self.handle)?;
        match dcb.StopBits {
            TWOSTOPBITS => Ok(StopBits::Two),
            ONESTOPBIT => Ok(StopBits::One),
            _ => Err(Error::new(
                ErrorKind::Unknown,
                "Invalid stop bits setting encountered",
            )),
        }
    }

    fn flow_control(&self) -> Result<FlowControl> {
        let dcb = dcb::get_dcb(self.handle)?;
        if dcb.fOutxCtsFlow() != 0 || dcb.fRtsControl() != 0 {
            Ok(FlowControl::Hardware)
        } else if dcb.fOutX() != 0 || dcb.fInX() != 0 {
            Ok(FlowControl::Software)
        } else {
            Ok(FlowControl::None)
        }
    }

    fn set_baud_rate(&mut self, baud_rate: u32) -> Result<()> {
        let mut dcb = dcb::get_dcb(self.handle)?;
        dcb::set_baud_rate(&mut dcb, baud_rate);
        dcb::set_dcb(self.handle, dcb)
    }

    fn set_data_bits(&mut self, data_bits: DataBits) -> Result<()> {
        let mut dcb = dcb::get_dcb(self.handle)?;
        dcb::set_data_bits(&mut dcb, data_bits);
        dcb::set_dcb(self.handle, dcb)
    }

    fn set_parity(&mut self, parity: Parity) -> Result<()> {
        let mut dcb = dcb::get_dcb(self.handle)?;
        dcb::set_parity(&mut dcb, parity);
        dcb::set_dcb(self.handle, dcb)
    }

    fn set_stop_bits(&mut self, stop_bits: StopBits) -> Result<()> {
        let mut dcb = dcb::get_dcb(self.handle)?;
        dcb::set_stop_bits(&mut dcb, stop_bits);
        dcb::set_dcb(self.handle, dcb)
    }

    fn set_flow_control(&mut self, flow_control: FlowControl) -> Result<()> {
        let mut dcb = dcb::get_dcb(self.handle)?;
        dcb::set_flow_control(&mut dcb, flow_control);
        dcb::set_dcb(self.handle, dcb)
    }

    fn bytes_to_read(&self) -> Result<u32> {
        let mut errors: DWORD = 0;
        let mut comstat = MaybeUninit::uninit();

        if unsafe { ClearCommError(self.handle, &mut errors, comstat.as_mut_ptr()) != 0 } {
            unsafe { Ok(comstat.assume_init().cbInQue) }
        } else {
            Err(super::error::last_os_error())
        }
    }

    fn bytes_to_write(&self) -> Result<u32> {
        let mut errors: DWORD = 0;
        let mut comstat = MaybeUninit::uninit();

        if unsafe { ClearCommError(self.handle, &mut errors, comstat.as_mut_ptr()) != 0 } {
            unsafe { Ok(comstat.assume_init().cbOutQue) }
        } else {
            Err(super::error::last_os_error())
        }
    }

    fn clear(&self, buffer_to_clear: ClearBuffer) -> Result<()> {
        let buffer_flags = match buffer_to_clear {
            ClearBuffer::Input => PURGE_RXABORT | PURGE_RXCLEAR,
            ClearBuffer::Output => PURGE_TXABORT | PURGE_TXCLEAR,
            ClearBuffer::All => PURGE_RXABORT | PURGE_RXCLEAR | PURGE_TXABORT | PURGE_TXCLEAR,
        };

        if unsafe { PurgeComm(self.handle, buffer_flags) != 0 } {
            Ok(())
        } else {
            Err(super::error::last_os_error())
        }
    }

    fn try_clone(&self) -> Result<Box<dyn SerialPort>> {
        match self.try_clone_native() {
            Ok(p) => Ok(Box::new(p)),
            Err(e) => Err(e),
        }
    }

    fn set_break(&self) -> Result<()> {
        if unsafe { SetCommBreak(self.handle) != 0 } {
            Ok(())
        } else {
            Err(super::error::last_os_error())
        }
    }

    fn clear_break(&self) -> Result<()> {
        if unsafe { ClearCommBreak(self.handle) != 0 } {
            Ok(())
        } else {
            Err(super::error::last_os_error())
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::mem::ManuallyDrop;

    fn decode_nul_utf16(buf: &[u16]) -> String {
        assert_eq!(buf.last().copied(), Some(0));
        String::from_utf16(&buf[..buf.len() - 1]).expect("valid UTF-16")
    }

    #[test]
    fn encode_port_name_adds_prefix_only_when_missing() {
        assert_eq!(decode_nul_utf16(&encode_port_name("COM1")), r"\\.\COM1");
        assert_eq!(decode_nul_utf16(&encode_port_name("COM10")), r"\\.\COM10");
        assert_eq!(
            decode_nul_utf16(&encode_port_name(r"\\.\COM10")),
            r"\\.\COM10"
        );
        assert_eq!(
            decode_nul_utf16(&encode_port_name(r"\\?\COM10")),
            r"\\?\COM10"
        );
        assert_eq!(
            decode_nul_utf16(&encode_port_name(r"\\?\USB#VID_1234&PID_5678")),
            r"\\?\USB#VID_1234&PID_5678"
        );
    }

    #[test]
    fn comm_timeouts_zero_is_immediate_non_blocking() {
        let timeouts = comm_timeouts_for_duration(Duration::ZERO);
        assert_eq!(timeouts.ReadIntervalTimeout, MAXDWORD);
        assert_eq!(timeouts.ReadTotalTimeoutMultiplier, 0);
        assert_eq!(timeouts.ReadTotalTimeoutConstant, 0);
        assert_eq!(timeouts.WriteTotalTimeoutMultiplier, 0);
        assert_eq!(timeouts.WriteTotalTimeoutConstant, 1);
    }

    #[test]
    fn comm_timeouts_sub_millisecond_rounds_up_to_one_ms() {
        for sub_ms in [
            Duration::from_nanos(1),
            Duration::from_nanos(500),
            Duration::from_micros(999),
        ] {
            let timeouts = comm_timeouts_for_duration(sub_ms);
            assert_eq!(timeouts.ReadIntervalTimeout, MAXDWORD);
            assert_eq!(timeouts.ReadTotalTimeoutMultiplier, MAXDWORD);
            assert_eq!(timeouts.ReadTotalTimeoutConstant, 1);
            assert_eq!(timeouts.WriteTotalTimeoutMultiplier, 0);
            assert_eq!(timeouts.WriteTotalTimeoutConstant, 1);
        }
    }

    #[test]
    fn comm_timeouts_standard_duration() {
        let timeouts = comm_timeouts_for_duration(Duration::from_millis(50));
        assert_eq!(timeouts.ReadIntervalTimeout, MAXDWORD);
        assert_eq!(timeouts.ReadTotalTimeoutMultiplier, MAXDWORD);
        assert_eq!(timeouts.ReadTotalTimeoutConstant, 50);
        assert_eq!(timeouts.WriteTotalTimeoutMultiplier, 0);
        assert_eq!(timeouts.WriteTotalTimeoutConstant, 50);
    }

    #[test]
    fn comm_timeouts_clamps_large_durations_without_truncation() {
        for huge in [
            Duration::from_millis(u64::from(MAXDWORD)),
            Duration::from_millis(1u64 << 32),
            Duration::MAX,
        ] {
            let timeouts = comm_timeouts_for_duration(huge);
            assert_eq!(timeouts.ReadIntervalTimeout, MAXDWORD);
            assert_eq!(timeouts.ReadTotalTimeoutMultiplier, MAXDWORD);
            assert_eq!(timeouts.ReadTotalTimeoutConstant, MAXDWORD - 1);
            assert_eq!(timeouts.WriteTotalTimeoutMultiplier, 0);
            assert_eq!(timeouts.WriteTotalTimeoutConstant, MAXDWORD - 1);
        }
    }

    #[test]
    fn read_empty_buffer_returns_ok_zero_immediately() {
        let mut port = ManuallyDrop::new(COMPort {
            handle: ptr::null_mut(),
            timeout: Duration::ZERO,
            port_name: Some("COM1".to_string()),
        });
        assert_eq!(port.read(&mut []).unwrap(), 0);
        assert_eq!(port.write(&[]).unwrap(), 0);
    }

    #[test]
    fn try_clone_native_sets_non_inheritable_and_checks_duplicate_handle_result() {
        let nul_name: Vec<u16> = r"\\.\NUL".encode_utf16().chain(Some(0)).collect();
        let handle = unsafe {
            CreateFileW(
                nul_name.as_ptr(),
                GENERIC_READ | GENERIC_WRITE,
                0,
                ptr::null_mut(),
                OPEN_EXISTING,
                FILE_ATTRIBUTE_NORMAL,
                ptr::null_mut(),
            )
        };
        assert_ne!(handle, INVALID_HANDLE_VALUE);

        let port = COMPort {
            handle,
            timeout: Duration::from_millis(25),
            port_name: Some("NUL".to_string()),
        };
        let cloned = port
            .try_clone_native()
            .expect("cloning valid handle should succeed");
        assert_eq!(cloned.timeout(), Duration::from_millis(25));
        assert_eq!(cloned.name().as_deref(), Some("NUL"));

        let mut flags: DWORD = 0;
        let ok = unsafe { GetHandleInformation(cloned.as_raw_handle() as HANDLE, &mut flags) };
        assert_ne!(ok, 0);
        assert_eq!(flags & HANDLE_FLAG_INHERIT, 0);

        let invalid = ManuallyDrop::new(COMPort {
            handle: ptr::null_mut(),
            timeout: Duration::ZERO,
            port_name: None,
        });
        assert!(invalid.try_clone_native().is_err());
    }
}
