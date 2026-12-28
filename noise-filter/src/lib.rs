use df::tract::*;
use ndarray::prelude::*;

/// One mono 48 kHz noise filter. Frames are 480 samples.
#[no_mangle]
pub extern "C" fn cn_create() -> *mut DfTract {
    let p = RuntimeParams::default_with_ch(1).with_atten_lim(100.).with_thresholds(-15., 35., 35.);
    match DfTract::new(DfParams::default(), &p) {
        Ok(m) if m.hop_size == 480 => Box::into_raw(Box::new(m)),
        _ => std::ptr::null_mut(),
    }
}
#[no_mangle]
pub unsafe extern "C" fn cn_free(s: *mut DfTract) {
    if !s.is_null() { drop(Box::from_raw(s)) }
}
/// Limit is the most noise removed, in tenths of a decibel.
#[no_mangle]
pub unsafe extern "C" fn cn_limit(s: *mut DfTract, tenths: u32) {
    (*s).set_atten_lim(tenths as f32 / 10.)
}
#[no_mangle]
pub unsafe extern "C" fn cn_process(s: *mut DfTract, input: *const f32, output: *mut f32) -> i32 {
    let i = ArrayView2::from_shape_ptr((1, 480), input);
    let o = ArrayViewMut2::from_shape_ptr((1, 480), output);
    match (*s).process(i, o) { Ok(_) => 0, Err(_) => 1 }
}
