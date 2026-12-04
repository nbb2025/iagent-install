use std::fs::OpenOptions;
use std::ptr::null_mut;
use std::slice;

use windows_sys::Win32::Foundation::{HWND, RECT};
use windows_sys::Win32::Graphics::Gdi::{
    CreateCompatibleDC, CreateDIBSection, DeleteDC, DeleteObject, GdiFlush, SelectObject,
    BITMAPINFO, BITMAPINFOHEADER, BI_RGB, DIB_RGB_COLORS, HBITMAP, HDC,
};
use windows_sys::Win32::Storage::Xps::PrintWindow;
use windows_sys::Win32::UI::WindowsAndMessaging::{GetWindowRect, GetWindowThreadProcessId};

use crate::computer::{ComputerResult, Refusal, TargetRef};

const MAX_PIXELS: i64 = 12_000_000;
const PW_RENDERFULLCONTENT: u32 = 2;

struct Surface {
    dc: HDC,
    bitmap: HBITMAP,
}

impl Drop for Surface {
    fn drop(&mut self) {
        // Destroy the context before deleting the selected bitmap.
        unsafe {
            DeleteDC(self.dc);
            if !self.bitmap.is_null() {
                DeleteObject(self.bitmap);
            }
        }
    }
}

fn owns_window(window: HWND, target: &TargetRef) -> bool {
    let mut pid = 0;
    unsafe { GetWindowThreadProcessId(window, &mut pid) != 0 && pid == target.pid as u32 }
}

pub(crate) fn capture_window(target: &TargetRef, path: &str) -> ComputerResult<()> {
    let window = target.window as usize as HWND;
    let mut rect = RECT::default();
    if !owns_window(window, target) || unsafe { GetWindowRect(window, &mut rect) } == 0 {
        return Err(Refusal::ScopeViolation);
    }
    let width = i64::from(rect.right) - i64::from(rect.left);
    let height = i64::from(rect.bottom) - i64::from(rect.top);
    if width < 1 || height < 1 || width.saturating_mul(height) > MAX_PIXELS {
        return Err(Refusal::ActionRejected(
            "window dimensions exceed screenshot limit".into(),
        ));
    }

    // Render only this HWND into a private top-down bitmap. Reading the desktop
    // device context would also capture overlapping windows.
    let dc = unsafe { CreateCompatibleDC(null_mut()) };
    if dc.is_null() {
        return Err(Refusal::Internal(
            "creating window capture context failed".into(),
        ));
    }
    let mut surface = Surface {
        dc,
        bitmap: null_mut(),
    };
    let mut info = BITMAPINFO::default();
    info.bmiHeader = BITMAPINFOHEADER {
        biSize: std::mem::size_of::<BITMAPINFOHEADER>() as u32,
        biWidth: width as i32,
        biHeight: -(height as i32),
        biPlanes: 1,
        biBitCount: 32,
        biCompression: BI_RGB,
        ..Default::default()
    };
    let mut pixels = null_mut();
    surface.bitmap =
        unsafe { CreateDIBSection(dc, &info, DIB_RGB_COLORS, &mut pixels, null_mut(), 0) };
    if surface.bitmap.is_null()
        || pixels.is_null()
        || unsafe { SelectObject(dc, surface.bitmap) }.is_null()
    {
        return Err(Refusal::Internal(
            "creating window capture bitmap failed".into(),
        ));
    }
    let count = (width * height) as usize;
    unsafe { pixels.cast::<u8>().write_bytes(0, count * 4) };
    if unsafe { PrintWindow(window, dc, PW_RENDERFULLCONTENT) } == 0 {
        return Err(Refusal::ActionRejected(
            "window does not provide a screenshot".into(),
        ));
    }
    if !owns_window(window, target) {
        return Err(Refusal::StaleRevision);
    }
    unsafe { GdiFlush() };
    let raw = unsafe { slice::from_raw_parts(pixels.cast::<u8>(), count * 4) };
    let mut rgb = Vec::with_capacity(count * 3);
    for pixel in raw.chunks_exact(4) {
        rgb.extend_from_slice(&[pixel[2], pixel[1], pixel[0]]);
    }

    let write_png = || -> Result<(), png::EncodingError> {
        let file = OpenOptions::new().write(true).create_new(true).open(path)?;
        let mut encoder = png::Encoder::new(file, width as u32, height as u32);
        encoder.set_color(png::ColorType::Rgb);
        let mut writer = encoder.write_header()?;
        writer.write_image_data(&rgb)?;
        writer.finish()
    };
    write_png()
        .map_err(|error| Refusal::Internal(format!("writing window screenshot failed: {error}")))
}
