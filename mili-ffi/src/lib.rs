//! Native C ABI wrapper for mili-tts v0.3.3 (bilingual zh-en trunk, FiLM voices, yomi).
//!
//! `bilingual.rs` is copied from mili-tts v0.3.3 (Apache-2.0) `web/wasm/src/bilingual.rs`;
//! synthesis and model loading here follow that crate's `web/wasm/src/lib.rs` but avoid
//! `wasm-bindgen` and keep owned aligned model storage with explicit drop order.

mod bilingual;

use std::alloc::{Layout, alloc, dealloc};
use std::collections::HashMap;
use std::ffi::{CStr, c_char};
use std::fs;
use std::mem::{ManuallyDrop, drop as drop_value};
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::path::Path;
use std::ptr::{self, NonNull};
use std::slice;
use std::sync::atomic::{AtomicBool, Ordering};

use chibi_tts::film::FilmAdapter;
use chibi_tts::model::{Model, Options};
use en_frontend::EnFrontend;
use zh_frontend::{MiliYomiZh, ZhFrontend};

use crate::bilingual::{BilingualSentence, read_sentences};

pub const MILI_ABI_VERSION: u32 = 1;
const SAMPLE_RATE: u32 = 24_000;
const PEAK_LIMIT: f32 = 0.99;
const VOICES: [&str; 3] = ["suqing", "linxi", "luchuan"];
const FILM_FILES: [&str; 3] = ["suqing.film.gguf", "linxi.film.gguf", "luchuan.film.gguf"];

pub const MILI_OK: i32 = 0;
pub const MILI_ERR_INVALID: i32 = 1;
pub const MILI_ERR_MODEL: i32 = 2;
pub const MILI_ERR_SYNTH: i32 = 3;
pub const MILI_ERR_PANIC: i32 = 4;
pub const MILI_ERR_CANCELLED: i32 = 5;

#[repr(i32)]
#[derive(Clone, Copy)]
enum Code {
    Invalid = MILI_ERR_INVALID,
    Model = MILI_ERR_MODEL,
    Synth = MILI_ERR_SYNTH,
    Panic = MILI_ERR_PANIC,
    Cancelled = MILI_ERR_CANCELLED,
}

struct EngineError {
    code: Code,
    msg: String,
}

impl std::fmt::Debug for EngineError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}: {}", self.code as i32, self.msg)
    }
}

impl EngineError {
    fn invalid(m: impl Into<String>) -> Self {
        Self { code: Code::Invalid, msg: m.into() }
    }
    fn model(m: impl Into<String>) -> Self {
        Self { code: Code::Model, msg: m.into() }
    }
    fn synth(m: impl Into<String>) -> Self {
        Self { code: Code::Synth, msg: m.into() }
    }
    fn cancelled() -> Self {
        Self { code: Code::Cancelled, msg: "cancelled".into() }
    }
    fn panic(m: impl Into<String>) -> Self {
        Self { code: Code::Panic, msg: m.into() }
    }
}

/// Owned, 32-byte-aligned GGUF storage. GGUF tensors borrow this memory for the engine lifetime;
/// `LoadedTrunk`/`LoadedFilm` drop models strictly before dropping their storage.
struct AlignedBytes {
    ptr: NonNull<u8>,
    len: usize,
    layout: Layout,
}

// SAFETY: AlignedBytes uniquely owns an immutable heap allocation; it is only read after load.
unsafe impl Send for AlignedBytes {}
unsafe impl Sync for AlignedBytes {}

impl AlignedBytes {
    const ALIGN: usize = 32;

    fn from_file(path: &Path) -> Result<Self, EngineError> {
        use std::io::Read;
        let mut file = fs::File::open(path)
            .map_err(|e| EngineError::model(format!("failed to read {}: {e}", path.display())))?;
        let len = file
            .metadata()
            .map_err(|e| EngineError::model(format!("failed to stat {}: {e}", path.display())))?
            .len() as usize;
        let alloc_size = len.max(1);
        let layout = Layout::from_size_align(alloc_size, Self::ALIGN)
            .map_err(|e| EngineError::model(format!("invalid model allocation layout: {e}")))?;
        let raw = unsafe { alloc(layout) };
        let ptr = NonNull::new(raw).ok_or_else(|| EngineError::model("out of memory loading model"))?;
        if len > 0 {
            let buf = unsafe { slice::from_raw_parts_mut(ptr.as_ptr(), len) };
            if let Err(e) = file.read_exact(buf) {
                unsafe { dealloc(ptr.as_ptr(), layout) };
                return Err(EngineError::model(format!("failed to read {}: {e}", path.display())));
            }
        }
        Ok(Self { ptr, len, layout })
    }

    unsafe fn as_static_slice(&self) -> &'static [u8] {
        unsafe { slice::from_raw_parts(self.ptr.as_ptr(), self.len) }
    }
}

impl Drop for AlignedBytes {
    fn drop(&mut self) {
        unsafe { dealloc(self.ptr.as_ptr(), self.layout) };
    }
}

struct LoadedTrunk {
    model: ManuallyDrop<Model<'static>>,
    symbols_to_id: HashMap<String, usize>,
    bytes: ManuallyDrop<AlignedBytes>,
}

impl LoadedTrunk {
    fn load(path: &Path) -> Result<Self, EngineError> {
        let bytes = AlignedBytes::from_file(path)?;
        let slice = unsafe { bytes.as_static_slice() };
        let gguf = chibi_core::gguf::read(slice)
            .map_err(|e| EngineError::model(format!("invalid trunk GGUF {}: {e}", path.display())))?;
        let model = Model::new(&gguf)
            .map_err(|e| EngineError::model(format!("failed to load trunk model: {e}")))?;
        let symbols_to_id = model
            .config
            .symbols
            .iter()
            .enumerate()
            .map(|(id, s)| (s.clone(), id))
            .collect();
        Ok(Self {
            model: ManuallyDrop::new(model),
            symbols_to_id,
            bytes: ManuallyDrop::new(bytes),
        })
    }
}

impl Drop for LoadedTrunk {
    fn drop(&mut self) {
        unsafe {
            ManuallyDrop::drop(&mut self.model);
            ManuallyDrop::drop(&mut self.bytes);
        }
    }
}

struct LoadedFilm {
    adapter: ManuallyDrop<FilmAdapter<'static>>,
    bytes: ManuallyDrop<AlignedBytes>,
}

impl LoadedFilm {
    fn load(path: &Path, trunk: &chibi_tts::config::Config) -> Result<Self, EngineError> {
        let bytes = AlignedBytes::from_file(path)?;
        let slice = unsafe { bytes.as_static_slice() };
        let gguf = chibi_core::gguf::read(slice)
            .map_err(|e| EngineError::model(format!("invalid film GGUF {}: {e}", path.display())))?;
        let adapter = FilmAdapter::new(&gguf, trunk)
            .map_err(|e| EngineError::model(format!("failed to load film adapter {}: {e}", path.display())))?;
        Ok(Self {
            adapter: ManuallyDrop::new(adapter),
            bytes: ManuallyDrop::new(bytes),
        })
    }
}

impl Drop for LoadedFilm {
    fn drop(&mut self) {
        unsafe {
            ManuallyDrop::drop(&mut self.adapter);
            ManuallyDrop::drop(&mut self.bytes);
        }
    }
}

struct EngineInner {
    zh_frontend: ZhFrontend,
    en_frontend: EnFrontend,
    yomi: Option<MiliYomiZh>,
    trunk: LoadedTrunk,
    films: Vec<LoadedFilm>,
    threads: usize,
}

impl Drop for EngineInner {
    fn drop(&mut self) {
        // Clear adapters before the trunk they were constructed against.
        self.films.clear();
    }
}

impl EngineInner {
    fn synthesize(
        &self,
        text: &str,
        voice: &str,
        user_speed: f32,
        pitch_shift: f32,
        seed: u32,
        cancel: &MiliCancel,
    ) -> Result<Vec<u8>, EngineError> {
        if cancel.flag.load(Ordering::Relaxed) {
            return Err(EngineError::cancelled());
        }
        let idx = voice_index(voice).ok_or_else(|| EngineError::invalid(format!("unknown voice {voice}")))?;
        if !user_speed.is_finite() || !(0.25..=4.0).contains(&user_speed) {
            return Err(EngineError::invalid("speed must be between 0.25 and 4.0"));
        }
        if !pitch_shift.is_finite() {
            return Err(EngineError::invalid("pitch_shift must be finite"));
        }
        let sentences = read_sentences(&self.zh_frontend, &self.en_frontend, self.yomi.as_ref(), text);
        if sentences.is_empty() {
            return Err(EngineError::invalid("text contains nothing pronounceable"));
        }
        let film = &self.films[idx];
        let threads = self.threads.max(1);
        let mut pcm: Vec<i16> = Vec::new();
        for batch in sentences.chunks(threads) {
            if cancel.flag.load(Ordering::Relaxed) {
                return Err(EngineError::cancelled());
            }
            if batch.len() == 1 {
                let sentence = &batch[0];
                let speed = effective_speed(user_speed, sentence);
                pcm.extend(synth_sentence(
                    &self.trunk,
                    film,
                    sentence,
                    speed,
                    pitch_shift,
                    seed,
                    cancel,
                )?);
            } else {
                let results: Vec<Result<Vec<i16>, EngineError>> = std::thread::scope(|scope| {
                    let mut handles = Vec::with_capacity(batch.len());
                    for sentence in batch {
                        let speed = effective_speed(user_speed, sentence);
                        let trunk = &self.trunk;
                        handles.push(scope.spawn(move || {
                            synth_sentence(trunk, film, sentence, speed, pitch_shift, seed, cancel)
                        }));
                    }
                    handles
                        .into_iter()
                        .map(|h| h.join().unwrap_or_else(|_| Err(EngineError::panic("worker thread panicked"))))
                        .collect()
                });
                for result in results {
                    pcm.extend(result?);
                }
            }
        }
        if cancel.flag.load(Ordering::Relaxed) {
            return Err(EngineError::cancelled());
        }
        wav_from_pcm(&pcm)
    }
}

fn effective_speed(user_speed: f32, sentence: &BilingualSentence) -> f32 {
    (user_speed * sentence.default_speed).clamp(0.25, 4.0)
}

fn synth_sentence(
    trunk: &LoadedTrunk,
    film: &LoadedFilm,
    sentence: &BilingualSentence,
    speed: f32,
    pitch_shift: f32,
    seed: u32,
    cancel: &MiliCancel,
) -> Result<Vec<i16>, EngineError> {
    if cancel.flag.load(Ordering::Relaxed) {
        return Err(EngineError::cancelled());
    }
    let ids: Vec<usize> = sentence
        .symbols
        .iter()
        .map(|s| {
            trunk
                .symbols_to_id
                .get(s)
                .copied()
                .ok_or_else(|| EngineError::invalid(format!("unknown symbol {s}")))
        })
        .collect::<Result<_, _>>()?;
    let stress: Vec<usize> = sentence.tones.iter().map(|&t| usize::from(t)).collect();
    let options = Options { voice: 0, speed, pitch_shift, pitch_range: 1.0, seed };
    let mut out = trunk
        .model
        .synthesize_with_film::<String>(&ids, &stress, &options, Some(&film.adapter), None, None, Ok)
        .map_err(EngineError::synth)?;
    limit_peak(&mut out.audio)?;
    if cancel.flag.load(Ordering::Relaxed) {
        return Err(EngineError::cancelled());
    }
    Ok(out.audio.into_iter().map(f32_to_pcm16).collect())
}

fn f32_to_pcm16(sample: f32) -> i16 {
    (sample.clamp(-1.0, 1.0) * 32767.0).round() as i16
}

fn limit_peak(audio: &mut [f32]) -> Result<(), EngineError> {
    let mut loudest = 0.0f32;
    for &sample in audio.iter() {
        if !sample.is_finite() {
            return Err(EngineError::synth("synthesized audio contained a non-finite sample"));
        }
        let abs = sample.abs();
        if abs > loudest {
            loudest = abs;
        }
    }
    if loudest > PEAK_LIMIT {
        let scale = PEAK_LIMIT / loudest;
        for sample in audio.iter_mut() {
            *sample *= scale;
        }
    }
    Ok(())
}

fn wav_from_pcm(pcm: &[i16]) -> Result<Vec<u8>, EngineError> {
    if pcm.is_empty() {
        return Err(EngineError::synth("synthesized audio is empty"));
    }
    let data_bytes = pcm
        .len()
        .checked_mul(2)
        .and_then(|n| u32::try_from(n).ok())
        .ok_or_else(|| EngineError::synth("audio exceeds WAV 32-bit size limit"))?;
    let riff_size = data_bytes
        .checked_add(36)
        .ok_or_else(|| EngineError::synth("audio exceeds WAV RIFF size limit"))?;
    let byte_rate = SAMPLE_RATE
        .checked_mul(2)
        .ok_or_else(|| EngineError::synth("sample rate overflow"))?;
    let mut wav = Vec::with_capacity(44 + data_bytes as usize);
    wav.extend_from_slice(b"RIFF");
    wav.extend_from_slice(&riff_size.to_le_bytes());
    wav.extend_from_slice(b"WAVE");
    wav.extend_from_slice(b"fmt ");
    wav.extend_from_slice(&16u32.to_le_bytes());
    wav.extend_from_slice(&1u16.to_le_bytes());
    wav.extend_from_slice(&1u16.to_le_bytes());
    wav.extend_from_slice(&SAMPLE_RATE.to_le_bytes());
    wav.extend_from_slice(&byte_rate.to_le_bytes());
    wav.extend_from_slice(&2u16.to_le_bytes());
    wav.extend_from_slice(&16u16.to_le_bytes());
    wav.extend_from_slice(b"data");
    wav.extend_from_slice(&data_bytes.to_le_bytes());
    for sample in pcm {
        wav.extend_from_slice(&sample.to_le_bytes());
    }
    Ok(wav)
}

pub struct MiliEngine {
    inner: EngineInner,
}

const _: () = {
    const fn assert_send_sync<T: Send + Sync>() {}
    assert_send_sync::<EngineInner>();
};

pub struct MiliCancel {
    flag: AtomicBool,
}

fn voice_index(voice: &str) -> Option<usize> {
    VOICES.iter().position(|v| *v == voice)
}

fn voices_csv() -> String {
    VOICES.join(",")
}

unsafe fn write_err(buf: *mut u8, cap: usize, msg: &str) {
    if buf.is_null() || cap == 0 {
        return;
    }
    let bytes = msg.as_bytes();
    let max = cap.saturating_sub(1);
    let mut n = bytes.len().min(max);
    while n > 0 && !msg.is_char_boundary(n) {
        n -= 1;
    }
    unsafe {
        ptr::copy_nonoverlapping(bytes.as_ptr(), buf, n);
        *buf.add(n) = 0;
    }
}

fn fail(buf: *mut u8, cap: usize, err: EngineError) -> i32 {
    unsafe { write_err(buf, cap, &err.msg) };
    err.code as i32
}

fn fail_ptr(buf: *mut u8, cap: usize, err: EngineError) -> *mut MiliEngine {
    unsafe { write_err(buf, cap, &err.msg) };
    ptr::null_mut()
}

fn read_cstr<'a>(ptr: *const c_char) -> Option<&'a str> {
    if ptr.is_null() {
        return None;
    }
    unsafe { CStr::from_ptr(ptr) }.to_str().ok()
}

fn path_arg(ptr: *const c_char, name: &str) -> Result<Option<String>, EngineError> {
    if ptr.is_null() {
        return Ok(None);
    }
    let value = unsafe { CStr::from_ptr(ptr) }
        .to_str()
        .map_err(|_| EngineError::invalid(format!("{name} is not valid UTF-8")))?;
    if value.is_empty() {
        return Ok(None);
    }
    Ok(Some(value.to_string()))
}

fn read_dict(path: &str, name: &str) -> Result<String, EngineError> {
    fs::read_to_string(path)
        .map_err(|e| EngineError::model(format!("failed to read {name} {path}: {e}")))
}

#[unsafe(no_mangle)]
pub extern "C" fn mili_abi_version() -> u32 {
    MILI_ABI_VERSION
}

#[unsafe(no_mangle)]
pub extern "C" fn mili_create(
    models_dir: *const c_char,
    user_dict_zh: *const c_char,
    user_dict_en: *const c_char,
    threads: u32,
    err_buf: *mut u8,
    err_cap: usize,
) -> *mut MiliEngine {
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<MiliEngine, EngineError> {
        let dir = read_cstr(models_dir).ok_or_else(|| EngineError::model("models_dir must not be null"))?;
        if dir.is_empty() {
            return Err(EngineError::model("models_dir must not be empty"));
        }
        if threads == 0 || threads > 64 {
            return Err(EngineError::invalid("threads must be between 1 and 64"));
        }
        let dir = Path::new(dir);
        let mut zh_frontend = ZhFrontend::new();
        if let Some(path) = path_arg(user_dict_zh, "user_dict_zh")? {
            let content = read_dict(&path, "zh user dict")?;
            zh_frontend
                .load_user_dict(&content)
                .map_err(|e| EngineError::model(format!("invalid zh user dict: {e}")))?;
        }
        let mut en_frontend = EnFrontend::new();
        if let Some(path) = path_arg(user_dict_en, "user_dict_en")? {
            let content = read_dict(&path, "en user dict")?;
            en_frontend
                .load_user_dict(&content)
                .map_err(|e| EngineError::model(format!("invalid en user dict: {e}")))?;
        }
        let yomi = MiliYomiZh::from_file(&dir.join("yomi.gguf"))
            .map_err(|e| EngineError::model(format!("failed to load yomi model: {e}")))?;
        let trunk = LoadedTrunk::load(&dir.join("trunk.gguf"))?;
        let mut films = Vec::with_capacity(VOICES.len());
        for name in FILM_FILES {
            films.push(LoadedFilm::load(&dir.join(name), &trunk.model.config)?);
        }
        Ok(MiliEngine {
            inner: EngineInner {
                zh_frontend,
                en_frontend,
                yomi: Some(yomi),
                trunk,
                films,
                threads: threads as usize,
            },
        })
    }));
    match result {
        Ok(Ok(engine)) => Box::into_raw(Box::new(engine)),
        Ok(Err(err)) => fail_ptr(err_buf, err_cap, err),
        Err(_) => fail_ptr(err_buf, err_cap, EngineError::panic("panic in mili_create")),
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn mili_destroy(engine: *mut MiliEngine) {
    if engine.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| unsafe { drop_value(Box::from_raw(engine)) }));
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn mili_voices(engine: *mut MiliEngine, out_buf: *mut u8, out_cap: usize) -> i32 {
    if engine.is_null() {
        return -MILI_ERR_INVALID;
    }
    let csv = voices_csv();
    let needed = csv.len() + 1;
    if !out_buf.is_null() && out_cap >= needed {
        unsafe {
            ptr::copy_nonoverlapping(csv.as_ptr(), out_buf, csv.len());
            *out_buf.add(csv.len()) = 0;
        }
    }
    needed as i32
}

#[unsafe(no_mangle)]
pub extern "C" fn mili_cancel_new() -> *mut MiliCancel {
    Box::into_raw(Box::new(MiliCancel { flag: AtomicBool::new(false) }))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn mili_cancel_request(cancel: *mut MiliCancel) {
    if !cancel.is_null() {
        unsafe { (&*cancel).flag.store(true, Ordering::Relaxed) };
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn mili_cancel_free(cancel: *mut MiliCancel) {
    if !cancel.is_null() {
        unsafe { drop_value(Box::from_raw(cancel)) };
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn mili_free_buffer(buf: *mut u8, len: usize) {
    if buf.is_null() {
        return;
    }
    let slice = ptr::slice_from_raw_parts_mut(buf, len);
    unsafe { drop_value(Box::from_raw(slice)) };
}

#[unsafe(no_mangle)]
pub extern "C" fn mili_synthesize(
    engine: *mut MiliEngine,
    text_ptr: *const u8,
    text_len: usize,
    voice_utf8: *const c_char,
    speed: f32,
    pitch_shift: f32,
    seed: u32,
    cancel: *mut MiliCancel,
    out_buf: *mut *mut u8,
    out_len: *mut usize,
    err_buf: *mut u8,
    err_cap: usize,
) -> i32 {
    if !out_buf.is_null() {
        unsafe { *out_buf = ptr::null_mut() };
    }
    if !out_len.is_null() {
        unsafe { *out_len = 0 };
    }
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<Vec<u8>, EngineError> {
        let engine = unsafe { engine.as_ref() }.ok_or_else(|| EngineError::invalid("engine must not be null"))?;
        if text_ptr.is_null() || text_len == 0 {
            return Err(EngineError::invalid("text must not be empty"));
        }
        if out_buf.is_null() || out_len.is_null() {
            return Err(EngineError::invalid("out_buf and out_len must not be null"));
        }
        if cancel.is_null() {
            return Err(EngineError::invalid("cancel must not be null"));
        }
        let text_bytes = unsafe { slice::from_raw_parts(text_ptr, text_len) };
        let text = std::str::from_utf8(text_bytes).map_err(|_| EngineError::invalid("text is not valid UTF-8"))?;
        let voice = read_cstr(voice_utf8).ok_or_else(|| EngineError::invalid("voice must not be null"))?;
        let cancel_ref = unsafe { &*cancel };
        // EngineInner is Sync and synthesis only takes &self; concurrent requests are safe.
        engine.inner.synthesize(text, voice, speed, pitch_shift, seed, cancel_ref)
    }));
    match result {
        Ok(Ok(wav)) => {
            let boxed = wav.into_boxed_slice();
            let len = boxed.len();
            let out = Box::into_raw(boxed) as *mut u8;
            unsafe {
                *out_buf = out;
                *out_len = len;
            }
            MILI_OK
        }
        Ok(Err(err)) => fail(err_buf, err_cap, err),
        Err(_) => fail(err_buf, err_cap, EngineError::panic("panic in mili_synthesize")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn abi_version_is_exported() {
        assert_eq!(mili_abi_version(), MILI_ABI_VERSION);
    }

    #[test]
    fn wav_header_is_canonical_24khz_mono_pcm16() {
        let wav = wav_from_pcm(&[1, -1, 32767, -32767]).expect("wav");
        assert_eq!(wav.len(), 44 + 8);
        assert_eq!(&wav[0..4], b"RIFF");
        assert_eq!(u32::from_le_bytes(wav[4..8].try_into().unwrap()), 36 + 8);
        assert_eq!(&wav[8..12], b"WAVE");
        assert_eq!(&wav[12..16], b"fmt ");
        assert_eq!(u32::from_le_bytes(wav[16..20].try_into().unwrap()), 16);
        assert_eq!(u16::from_le_bytes(wav[20..22].try_into().unwrap()), 1);
        assert_eq!(u16::from_le_bytes(wav[22..24].try_into().unwrap()), 1);
        assert_eq!(u32::from_le_bytes(wav[24..28].try_into().unwrap()), 24_000);
        assert_eq!(u32::from_le_bytes(wav[28..32].try_into().unwrap()), 48_000);
        assert_eq!(u16::from_le_bytes(wav[32..34].try_into().unwrap()),2);
        assert_eq!(u16::from_le_bytes(wav[34..36].try_into().unwrap()), 16);
        assert_eq!(&wav[36..40], b"data");
        assert_eq!(u32::from_le_bytes(wav[40..44].try_into().unwrap()), 8);
        assert!(wav_from_pcm(&[]).is_err());
    }

    #[test]
    fn zero_and_invalid_inputs_are_rejected_without_output() {
        let mut out: *mut u8 = ptr::null_mut();
        let mut out_len = 123usize;
        let err = mili_synthesize(
            ptr::null_mut(),
            ptr::null(),
            0,
            ptr::null(),
            1.0,
            0.0,
            0,
            ptr::null_mut(),
            &mut out,
            &mut out_len,
            ptr::null_mut(),
            0,
        );
        assert_eq!(err, MILI_ERR_INVALID);
        assert!(out.is_null());
        assert_eq!(out_len, 0);
    }

    #[test]
    fn cancel_request_sets_flag() {
        let cancel = mili_cancel_new();
        assert!(!cancel.is_null());
        assert!(!unsafe { (&*cancel).flag.load(Ordering::Relaxed) });
        unsafe { mili_cancel_request(cancel) };
        assert!(unsafe { (&*cancel).flag.load(Ordering::Relaxed) });
        unsafe { mili_cancel_free(cancel) };
    }

    #[test]
    fn real_model_smoke_if_configured() {
        let dir = match std::env::var("MILI_TEST_MODELS_DIR") {
            Ok(dir) if !dir.is_empty() => dir,
            _ => return,
        };
        let c_dir = std::ffi::CString::new(dir).unwrap();
        let mut err = vec![0u8; 512];
        let engine = mili_create(c_dir.as_ptr(), ptr::null(), ptr::null(), 2, err.as_mut_ptr(), err.len());
        assert!(!engine.is_null(), "create failed: {}", String::from_utf8_lossy(&err));
        let text = "你好，这是一个语音合成测试。";
        let voice = std::ffi::CString::new("suqing").unwrap();
        let cancel = mili_cancel_new();
        let mut out: *mut u8 = ptr::null_mut();
        let mut out_len = 0usize;
        let err_code = mili_synthesize(
            engine,
            text.as_ptr(),
            text.len(),
            voice.as_ptr(),
            1.0,
            0.0,
            0,
            cancel,
            &mut out,
            &mut out_len,
            err.as_mut_ptr(),
            err.len(),
        );
        assert_eq!(err_code, MILI_OK, "synth failed: {}", String::from_utf8_lossy(&err));
        assert!(out_len > 44);
        assert_eq!(unsafe { slice::from_raw_parts(out, 4) }, b"RIFF");
        assert_eq!(u32::from_le_bytes(unsafe { slice::from_raw_parts(out.add(40), 4) }.try_into().unwrap()) as usize, out_len - 44);
        // Concurrent synthesis on one engine handle: EngineInner is Sync and read-only.
        let engine_addr = engine as usize;
        let concurrent: Vec<(i32, Vec<u8>)> = std::thread::scope(|scope| {
            let mut handles = Vec::new();
            for i in 0..2 {
                let voice = std::ffi::CString::new(if i == 0 { "suqing" } else { "linxi" }).unwrap();
                let text = "并行合成测试。";
                handles.push(scope.spawn(move || {
                    let engine = engine_addr as *mut MiliEngine;
                    let cancel = mili_cancel_new();
                    let mut o: *mut u8 = ptr::null_mut();
                    let mut l = 0usize;
                    let mut e = vec![0u8; 256];
                    let rc = mili_synthesize(
                        engine,
                        text.as_ptr(),
                        text.len(),
                        voice.as_ptr(),
                        1.0,
                        0.0,
                        0,
                        cancel,
                        &mut o,
                        &mut l,
                        e.as_mut_ptr(),
                        e.len(),
                    );
                    let data = if !o.is_null() && l > 0 {
                        let d = unsafe { slice::from_raw_parts(o, l as usize) }.to_vec();
                        unsafe { mili_free_buffer(o, l) };
                        d
                    } else {
                        Vec::new()
                    };
                    unsafe { mili_cancel_free(cancel) };
                    (rc, data)
                }));
            }
            handles.into_iter().map(|h| h.join().unwrap()).collect()
        });
        for (rc, data) in concurrent {
            assert_eq!(rc, MILI_OK);
            assert!(data.len() > 44);
            assert_eq!(&data[..4], b"RIFF");
        }
        unsafe {
            mili_free_buffer(out, out_len);
            mili_cancel_free(cancel);
            mili_destroy(engine);
        }
        // repeated create/destroy must not leak/UB
        let mut err2 = vec![0u8; 64];
        let engine2 = mili_create(c_dir.as_ptr(), ptr::null(), ptr::null(), 1, err2.as_mut_ptr(), err2.len());
        assert!(!engine2.is_null(), "second create failed: {}", String::from_utf8_lossy(&err2));
        unsafe { mili_destroy(engine2) };
    }

    #[test]
    fn voices_csv_and_effective_speed_contract() {
        assert_eq!(voices_csv(), "suqing,linxi,luchuan");
        let sentence = BilingualSentence {
            symbols: Vec::new(),
            tones: Vec::new(),
            pinyin: Vec::new(),
            symbol_spans: Vec::new(),
            language: "zh",
            default_speed: 0.98,
        };
        assert!((effective_speed(1.0, &sentence) - 0.98).abs() < 1e-6);
        assert!((effective_speed(0.25, &sentence) - 0.25).abs() < 1e-6);
        assert!((effective_speed(4.0, &sentence) - 3.92).abs() < 1e-6);
    }
}
