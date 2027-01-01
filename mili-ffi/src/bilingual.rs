//! Pure-Rust bilingual (`zh-en-l1-1`) sentence reader and calibrated speed resolver.
//!
//! Produces exact `111`-symbol, `9`-tone/stress token streams matching the v0.3.0 frozen trunk:
//! - Mandarin tones stay in `1..=5` (`0` for initials, breaks, punctuation, and specials).
//! - English ARPAbet vowel stresses from `en_frontend` (`1..=3`) shift by `ZH_EN_EN_STRESS_OFFSET = 5`
//!   into `6..=8`, with `#1` inserted at English word boundaries and ZH/EN run boundaries.

use en_frontend::EnFrontend;
use serde::Serialize;
use zh_frontend::{MiliYomiZh, TextSpan, ZhFrontend};

/// Maximum characters per Mandarin sentence sent to the acoustic model at once.
pub const MAX_CHARS_ZH: usize = 60;
/// Maximum characters per English sentence sent to the acoustic model at once.
pub const MAX_CHARS_EN: usize = 180;
/// Maximum characters per ZH-EN code-switched sentence sent to the acoustic model at once.
pub const MAX_CHARS_CS: usize = 120;

/// Offset added to nonzero `en_frontend` vowel stress (`1..=3` -> `6..=8`) in `zh-en-l1-1`.
pub const ZH_EN_EN_STRESS_OFFSET: u8 = 5;

/// Calibrated v0.3.0 per-language default speaking rates.
pub const CALIBRATED_SPEED_ZH: f32 = 0.98;
pub const CALIBRATED_SPEED_EN: f32 = 0.92;
pub const CALIBRATED_SPEED_CS: f32 = 0.95;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CalibratedLanguage {
    Zh,
    En,
    Cs,
}

impl CalibratedLanguage {
    pub const fn code(self) -> &'static str {
        match self {
            Self::Zh => "zh",
            Self::En => "en",
            Self::Cs => "cs",
        }
    }

    pub const fn default_speed(self) -> f32 {
        match self {
            Self::Zh => CALIBRATED_SPEED_ZH,
            Self::En => CALIBRATED_SPEED_EN,
            Self::Cs => CALIBRATED_SPEED_CS,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct BilingualSentence {
    pub symbols: Vec<String>,
    pub tones: Vec<u8>,
    pub pinyin: Vec<String>,
    pub symbol_spans: Vec<Option<TextSpan>>,
    pub language: &'static str,
    pub default_speed: f32,
}

#[inline]
fn is_hanzi_char(c: char) -> bool {
    matches!(c as u32, 0x3400..=0x4DBF | 0x4E00..=0x9FFF | 0xF900..=0xFAFF)
}

/// Classifies `text` into Mandarin (`Zh`), English (`En`), or code-switched (`Cs`).
pub fn detect_language(text: &str) -> CalibratedLanguage {
    let mut has_zh = false;
    let mut has_en = false;
    for ch in text.chars() {
        if is_hanzi_char(ch) {
            has_zh = true;
        } else if ch.is_ascii_alphabetic() {
            has_en = true;
        }
        if has_zh && has_en {
            return CalibratedLanguage::Cs;
        }
    }
    if has_en {
        CalibratedLanguage::En
    } else {
        CalibratedLanguage::Zh
    }
}

#[inline]
fn is_non_phone(sym: &str) -> bool {
    matches!(
        sym,
        "<pad>" | "<bos>" | "<eos>" | "<sp>" | "#1" | "#2" | "," | "." | "?" | "!" | "—" | "…"
    )
}

#[inline]
fn is_punct_symbol(sym: &str) -> bool {
    matches!(sym, "," | "." | "?" | "!" | "—" | "…")
}

#[inline]
fn is_break_symbol(sym: &str) -> bool {
    matches!(sym, "#1" | "#2")
}

#[inline]
fn convert_en_span(span: en_frontend::TextSpan, char_offset: usize, utf16_offset: usize) -> TextSpan {
    TextSpan {
        char_start: span.char_start + char_offset,
        char_end: span.char_end + char_offset,
        utf16_start: span.utf16_start + utf16_offset,
        utf16_end: span.utf16_end + utf16_offset,
    }
}

fn has_pronounceable_phone(symbols: &[String]) -> bool {
    symbols.iter().any(|s| !is_non_phone(s))
}

fn phonemize_zh_slice(
    zh: &ZhFrontend,
    yomi: Option<&MiliYomiZh>,
    slice_text: &str,
    char_offset: usize,
    utf16_offset: usize,
) -> Option<BilingualSentence> {
    let mut fo = match yomi {
        Some(y) => zh.to_zh_l1_with_spans_and_neural(slice_text, y),
        None => zh.to_zh_l1_with_spans(slice_text),
    };
    if fo.symbols.is_empty() || !has_pronounceable_phone(&fo.symbols) {
        return None;
    }
    fo.offset_spans(char_offset, utf16_offset);
    Some(BilingualSentence {
        symbols: fo.symbols,
        tones: fo.tones,
        pinyin: fo.pinyin,
        symbol_spans: fo.symbol_spans,
        language: CalibratedLanguage::Zh.code(),
        default_speed: CalibratedLanguage::Zh.default_speed(),
    })
}

fn append_en_inner(
    en: &EnFrontend,
    run_text: &str,
    char_offset: usize,
    utf16_offset: usize,
    symbols: &mut Vec<String>,
    tones: &mut Vec<u8>,
    symbol_spans: &mut Vec<Option<TextSpan>>,
) {
    let fo = en.frontend(run_text);
    if fo.symbols.len() <= 2 {
        return;
    }
    let mut prev_span: Option<en_frontend::TextSpan> = None;
    for ((sym, &st), &sp) in fo
        .symbols
        .iter()
        .zip(fo.stress.iter())
        .zip(fo.spans.iter())
        .skip(1)
        .take(fo.symbols.len() - 2)
    {
        let mapped_span = sp.map(|s| convert_en_span(s, char_offset, utf16_offset));
        if is_punct_symbol(sym) {
            push_punct(symbols, tones, symbol_spans, sym, mapped_span);
            prev_span = None;
            continue;
        }
        if is_break_symbol(sym) {
            if symbols.last().is_some_and(|s| !is_non_phone(s)) {
                symbols.push(sym.clone());
                tones.push(0);
                symbol_spans.push(None);
            }
            prev_span = None;
            continue;
        }
        let is_ph = !is_non_phone(sym) && sym != "<unk>";
        if is_ph {
            let need_word_break = match prev_span {
                Some(prev) => sp != Some(prev),
                None => symbols.last().is_some_and(|s| !is_non_phone(s)),
            };
            if need_word_break {
                symbols.push("#1".to_string());
                tones.push(0);
                symbol_spans.push(None);
            }
        }
        let mapped_tone = if st > 0 { st + ZH_EN_EN_STRESS_OFFSET } else { 0 };
        symbols.push(sym.clone());
        tones.push(mapped_tone);
        symbol_spans.push(mapped_span);
        prev_span = if is_ph { sp } else { None };
    }
}

fn phonemize_en_slice(
    en: &EnFrontend,
    slice_text: &str,
    char_offset: usize,
    utf16_offset: usize,
) -> Option<BilingualSentence> {
    let mut symbols = vec!["<bos>".to_string()];
    let mut tones = vec![0u8];
    let mut symbol_spans = vec![None];

    append_en_inner(
        en,
        slice_text,
        char_offset,
        utf16_offset,
        &mut symbols,
        &mut tones,
        &mut symbol_spans,
    );

    trim_trailing_breaks(&mut symbols, &mut tones, &mut symbol_spans);
    if !has_pronounceable_phone(&symbols) {
        return None;
    }

    symbols.push("<eos>".to_string());
    tones.push(0);
    symbol_spans.push(None);

    Some(BilingualSentence {
        symbols,
        tones,
        pinyin: Vec::new(),
        symbol_spans,
        language: CalibratedLanguage::En.code(),
        default_speed: CalibratedLanguage::En.default_speed(),
    })
}

#[derive(Debug)]
enum CodeSwitchRun<'a> {
    English {
        text: &'a str,
        char_offset: usize,
        utf16_offset: usize,
    },
    Chinese {
        text: &'a str,
        char_offset: usize,
        utf16_offset: usize,
    },
}

fn is_english_word_inner(chars: &[char], idx: usize) -> bool {
    let ch = chars[idx];
    if ch.is_ascii_alphanumeric() {
        return true;
    }
    // Keep apostrophes/hyphens inside English words (e.g. "don't", "Wi-Fi", "fine-tune")
    // and dots inside version/domain tokens (e.g. "v0.3.0", "next.js").
    if matches!(ch, '\'' | '\u{2019}' | '-' | '.') {
        let prev_ok = idx > 0 && chars[idx - 1].is_ascii_alphanumeric();
        let next_ok = idx + 1 < chars.len() && chars[idx + 1].is_ascii_alphanumeric();
        return prev_ok && next_ok;
    }
    false
}

/// Splits a code-switched sentence into contiguous English phrase runs and Chinese runs
/// with exact char and UTF-16 start offsets relative to `text`.
fn segment_code_switch(text: &str) -> Vec<CodeSwitchRun<'_>> {
    let chars: Vec<char> = text.chars().collect();
    let mut byte_pos = Vec::with_capacity(chars.len() + 1);
    let mut utf16_pos = Vec::with_capacity(chars.len() + 1);
    let mut u16_acc = 0usize;
    for (b, ch) in text.char_indices() {
        byte_pos.push(b);
        utf16_pos.push(u16_acc);
        u16_acc += ch.len_utf16();
    }
    byte_pos.push(text.len());
    utf16_pos.push(u16_acc);

    let mut runs = Vec::new();
    let mut i = 0usize;
    let n = chars.len();

    while i < n {
        if chars[i].is_ascii_alphabetic() {
            let start = i;
            let mut end = i;
            loop {
                while end < n && is_english_word_inner(&chars, end) {
                    end += 1;
                }
                // Continue the same English run across ASCII spaces when followed by another English word.
                let mut sp = end;
                while sp < n && chars[sp] == ' ' {
                    sp += 1;
                }
                if sp > end && sp < n && chars[sp].is_ascii_alphabetic() {
                    end = sp;
                    continue;
                }
                break;
            }
            runs.push(CodeSwitchRun::English {
                text: &text[byte_pos[start]..byte_pos[end]],
                char_offset: start,
                utf16_offset: utf16_pos[start],
            });
            i = end;
        } else {
            let start = i;
            while i < n && !chars[i].is_ascii_alphabetic() {
                i += 1;
            }
            runs.push(CodeSwitchRun::Chinese {
                text: &text[byte_pos[start]..byte_pos[i]],
                char_offset: start,
                utf16_offset: utf16_pos[start],
            });
        }
    }
    runs
}

fn trim_trailing_breaks(
    symbols: &mut Vec<String>,
    tones: &mut Vec<u8>,
    symbol_spans: &mut Vec<Option<TextSpan>>,
) {
    while symbols.last().is_some_and(|s| is_break_symbol(s)) {
        symbols.pop();
        tones.pop();
        symbol_spans.pop();
    }
}

fn push_punct(
    symbols: &mut Vec<String>,
    tones: &mut Vec<u8>,
    symbol_spans: &mut Vec<Option<TextSpan>>,
    sym: &str,
    span: Option<TextSpan>,
) {
    if !has_pronounceable_phone(symbols) {
        return;
    }
    trim_trailing_breaks(symbols, tones, symbol_spans);
    if symbols.last().map(String::as_str) == Some(sym) {
        if let (Some(Some(last)), Some(cur)) = (symbol_spans.last_mut(), span) {
            *last = last.merge(cur);
        }
        return;
    }
    symbols.push(sym.to_string());
    tones.push(0);
    symbol_spans.push(span);
}

fn push_pause(
    symbols: &mut Vec<String>,
    tones: &mut Vec<u8>,
    symbol_spans: &mut Vec<Option<TextSpan>>,
) {
    if !symbols.last().is_some_and(|s| !is_non_phone(s)) {
        return;
    }
    symbols.push("#2".to_string());
    tones.push(0);
    symbol_spans.push(None);
}

/// Peels leading whitespace and punctuation from a Chinese run after an English word so
/// punctuation directly following English (e.g. `voice。`, `Backup，...`, `low：...`) is
/// never dropped by `zh_frontend`.
fn peel_leading_punct<'a>(
    run_text: &'a str,
    base_char: usize,
    base_utf16: usize,
    symbols: &mut Vec<String>,
    tones: &mut Vec<u8>,
    symbol_spans: &mut Vec<Option<TextSpan>>,
) -> (&'a str, usize, usize) {
    let chars: Vec<char> = run_text.chars().collect();
    let mut byte_pos = Vec::with_capacity(chars.len() + 1);
    let mut utf16_pos = Vec::with_capacity(chars.len() + 1);
    let mut u16_acc = 0usize;
    for (b, ch) in run_text.char_indices() {
        byte_pos.push(b);
        utf16_pos.push(u16_acc);
        u16_acc += ch.len_utf16();
    }
    byte_pos.push(run_text.len());
    utf16_pos.push(u16_acc);

    let mut i = 0usize;
    while i < chars.len() {
        let ch = chars[i];
        if ch.is_whitespace() {
            i += 1;
            continue;
        }
        // Keep opening quotes/brackets attached to the upcoming Chinese text.
        if matches!(ch, '“' | '‘' | '「' | '『' | '（' | '(' | '《' | '【' | '[') {
            break;
        }
        // Closing quotes/brackets produce no phoneme and can be skipped.
        if matches!(ch, '”' | '’' | '」' | '』' | '）' | ')' | '》' | '】' | ']' | '"' | '\'') {
            i += 1;
            continue;
        }
        if ch == '.' && i + 2 < chars.len() && chars[i + 1] == '.' && chars[i + 2] == '.' {
            let start = i;
            while i < chars.len() && chars[i] == '.' {
                i += 1;
            }
            let span = Some(TextSpan {
                char_start: base_char + start,
                char_end: base_char + i,
                utf16_start: base_utf16 + utf16_pos[start],
                utf16_end: base_utf16 + utf16_pos[i],
            });
            push_punct(symbols, tones, symbol_spans, "…", span);
            continue;
        }
        if ch == '-' && i + 1 < chars.len() && chars[i + 1] == '-' {
            let start = i;
            while i < chars.len() && chars[i] == '-' {
                i += 1;
            }
            let span = Some(TextSpan {
                char_start: base_char + start,
                char_end: base_char + i,
                utf16_start: base_utf16 + utf16_pos[start],
                utf16_end: base_utf16 + utf16_pos[i],
            });
            push_punct(symbols, tones, symbol_spans, "—", span);
            continue;
        }
        let mapped = match ch {
            '，' | ',' | '；' | ';' => Some(","),
            '。' | '.' => Some("."),
            '？' | '?' => Some("?"),
            '！' | '!' => Some("!"),
            '：' | ':' | '…' => Some("…"),
            '—' | '–' => Some("—"),
            '、' | '～' | '~' => {
                push_pause(symbols, tones, symbol_spans);
                i += 1;
                continue;
            }
            _ => None,
        };
        if let Some(sym) = mapped {
            let span = Some(TextSpan {
                char_start: base_char + i,
                char_end: base_char + i + 1,
                utf16_start: base_utf16 + utf16_pos[i],
                utf16_end: base_utf16 + utf16_pos[i + 1],
            });
            push_punct(symbols, tones, symbol_spans, sym, span);
            i += 1;
            continue;
        }
        break;
    }

    (
        &run_text[byte_pos[i]..],
        base_char + i,
        base_utf16 + utf16_pos[i],
    )
}

fn phonemize_cs_slice(
    zh: &ZhFrontend,
    en: &EnFrontend,
    yomi: Option<&MiliYomiZh>,
    slice_text: &str,
    char_offset: usize,
    utf16_offset: usize,
) -> Option<BilingualSentence> {
    let mut symbols = vec!["<bos>".to_string()];
    let mut tones = vec![0u8];
    let mut pinyin = Vec::new();
    let mut symbol_spans = vec![None];

    for run in segment_code_switch(slice_text) {
        match run {
            CodeSwitchRun::English {
                text,
                char_offset: run_c,
                utf16_offset: run_u16,
            } => {
                append_en_inner(
                    en,
                    text,
                    char_offset + run_c,
                    utf16_offset + run_u16,
                    &mut symbols,
                    &mut tones,
                    &mut symbol_spans,
                );
            }
            CodeSwitchRun::Chinese {
                text,
                char_offset: run_c,
                utf16_offset: run_u16,
            } => {
                let (rest, rest_c, rest_u16) = peel_leading_punct(
                    text,
                    char_offset + run_c,
                    utf16_offset + run_u16,
                    &mut symbols,
                    &mut tones,
                    &mut symbol_spans,
                );
                if rest.trim().is_empty() {
                    continue;
                }
                let mut fo = match yomi {
                    Some(y) => zh.to_zh_l1_with_spans_and_neural(rest, y),
                    None => zh.to_zh_l1_with_spans(rest),
                };
                if fo.symbols.len() <= 2 {
                    continue;
                }
                fo.offset_spans(rest_c, rest_u16);
                let inner_len = fo.symbols.len() - 2;
                let mut py_idx = 0usize;
                for ((sym, &t), &sp) in fo
                    .symbols
                    .iter()
                    .zip(fo.tones.iter())
                    .zip(fo.symbol_spans.iter())
                    .skip(1)
                    .take(inner_len)
                {
                    if is_punct_symbol(sym) {
                        push_punct(&mut symbols, &mut tones, &mut symbol_spans, sym, sp);
                        continue;
                    }
                    if is_break_symbol(sym) {
                        if symbols.last().is_some_and(|s| !is_non_phone(s)) {
                            symbols.push(sym.clone());
                            tones.push(0);
                            symbol_spans.push(None);
                        }
                        continue;
                    }
                    if !is_non_phone(sym) && symbols.last().is_some_and(|s| !is_non_phone(s)) {
                        // Insert #1 when crossing from an English phone into a Chinese phone.
                        let prev_is_en = symbols
                            .last()
                            .is_some_and(|s| s.bytes().all(|b| b.is_ascii_uppercase()));
                        if prev_is_en {
                            symbols.push("#1".to_string());
                            tones.push(0);
                            symbol_spans.push(None);
                        }
                    }
                    symbols.push(sym.clone());
                    tones.push(t);
                    symbol_spans.push(sp);
                    if (1..=5).contains(&t) {
                        if let Some(py) = fo.pinyin.get(py_idx) {
                            pinyin.push(py.clone());
                        }
                        py_idx += 1;
                    }
                }
            }
        }
    }

    trim_trailing_breaks(&mut symbols, &mut tones, &mut symbol_spans);
    if !has_pronounceable_phone(&symbols) {
        return None;
    }

    symbols.push("<eos>".to_string());
    tones.push(0);
    symbol_spans.push(None);

    debug_assert_eq!(symbols.len(), tones.len());
    debug_assert_eq!(symbols.len(), symbol_spans.len());
    debug_assert_eq!(
        pinyin.len(),
        tones.iter().filter(|&&t| (1..=5).contains(&t)).count()
    );

    Some(BilingualSentence {
        symbols,
        tones,
        pinyin,
        symbol_spans,
        language: CalibratedLanguage::Cs.code(),
        default_speed: CalibratedLanguage::Cs.default_speed(),
    })
}

/// Splits `text` into sentences and phonemizes each into `zh-en-l1-1` with exact UTF-16 spans
/// and calibrated per-language default speaking rate (`zh=0.98`, `en=0.92`, `cs=0.95`).
pub fn read_sentences(
    zh: &ZhFrontend,
    en: &EnFrontend,
    yomi: Option<&MiliYomiZh>,
    text: &str,
) -> Vec<BilingualSentence> {
    let whole_lang = detect_language(text);
    let mut out = Vec::new();
    match whole_lang {
        CalibratedLanguage::En => {
            for slice in en.split_sentences_with_spans(text, MAX_CHARS_EN) {
                if let Some(sent) = phonemize_en_slice(
                    en,
                    &slice.text,
                    slice.span.char_start,
                    slice.span.utf16_start,
                ) {
                    out.push(sent);
                }
            }
        }
        CalibratedLanguage::Zh | CalibratedLanguage::Cs => {
            let max_chars = if whole_lang == CalibratedLanguage::Cs {
                MAX_CHARS_CS
            } else {
                MAX_CHARS_ZH
            };
            for slice in zh.split_sentences_with_spans(text, max_chars) {
                let sent = match detect_language(&slice.text) {
                    CalibratedLanguage::Zh => phonemize_zh_slice(
                        zh,
                        yomi,
                        &slice.text,
                        slice.span.char_start,
                        slice.span.utf16_start,
                    ),
                    CalibratedLanguage::En => phonemize_en_slice(
                        en,
                        &slice.text,
                        slice.span.char_start,
                        slice.span.utf16_start,
                    ),
                    CalibratedLanguage::Cs => phonemize_cs_slice(
                        zh,
                        en,
                        yomi,
                        &slice.text,
                        slice.span.char_start,
                        slice.span.utf16_start,
                    ),
                };
                if let Some(s) = sent {
                    out.push(s);
                }
            }
        }
    }
    out
}
