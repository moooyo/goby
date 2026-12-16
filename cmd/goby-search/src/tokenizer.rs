use std::collections::HashSet;

use tantivy::tokenizer::{Token, TokenStream, Tokenizer};
use unicode_normalization::UnicodeNormalization;

pub const TOKENIZER_FOLD: &str = "goby_fold";
pub const TOKENIZER_CJK_BIGRAM: &str = "goby_cjk_bigram";
pub const TOKENIZER_EDGE_PREFIX: &str = "goby_edge_prefix";

const MAX_PREFIX_CHARS: usize = 12;

/// Normalizes text using NFKC + lowercase folding matching Go's internal/kernel/textfold.
pub fn fold_text(input: &str) -> String {
    if input.is_ascii() {
        return input.to_ascii_lowercase();
    }
    let mut out = String::with_capacity(input.len());
    for ch in input.nfkc() {
        for lc in ch.to_lowercase() {
            out.push(lc);
        }
    }
    out
}

/// Returns true strictly for CJK, Kana, and Hangul ideographic/syllabic scripts.
/// Accented Latin characters (e.g. 'é', 'ü') return false and are tokenized as
/// normal folded word tokens rather than 1-char CJK bigrams.
pub fn is_non_ascii_script(ch: char) -> bool {
    matches!(
        ch,
        '\u{3040}'..='\u{30FF}'
            | '\u{3400}'..='\u{4DBF}'
            | '\u{4E00}'..='\u{9FFF}'
            | '\u{AC00}'..='\u{D7AF}'
            | '\u{F900}'..='\u{FAFF}'
    )
}

/// Extracts CJK bigrams (or single char when run length == 1) from already-folded text.
pub fn extract_cjk_bigrams_folded(folded: &str) -> Vec<String> {
    if folded.is_ascii() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let mut run: Vec<char> = Vec::new();

    let flush_run = |run: &mut Vec<char>, out: &mut Vec<String>| {
        if run.is_empty() {
            return;
        }
        if run.len() == 1 {
            out.push(run[0].to_string());
        } else {
            for win in run.windows(2) {
                let mut s = String::with_capacity(8);
                s.push(win[0]);
                s.push(win[1]);
                out.push(s);
            }
        }
        run.clear();
    };

    for ch in folded.chars() {
        if is_non_ascii_script(ch) {
            run.push(ch);
        } else {
            flush_run(&mut run, &mut out);
        }
    }
    flush_run(&mut run, &mut out);
    out
}

/// Extracts CJK bigrams (or single char when run length == 1) from folded text.
pub fn extract_cjk_bigrams(input: &str) -> Vec<String> {
    if input.is_ascii() {
        return Vec::new();
    }
    let folded = fold_text(input);
    extract_cjk_bigrams_folded(&folded)
}

/// Splits already-folded text into alphanumeric ASCII/Unicode word tokens.
pub fn extract_fold_tokens_folded(folded: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut cur = String::new();
    for ch in folded.chars() {
        if ch.is_alphanumeric() {
            cur.push(ch);
        } else if !cur.is_empty() {
            out.push(std::mem::take(&mut cur));
        }
    }
    if !cur.is_empty() {
        out.push(cur);
    }
    out
}

/// Splits folded text into alphanumeric ASCII/Unicode word tokens.
pub fn extract_fold_tokens(input: &str) -> Vec<String> {
    let folded = fold_text(input);
    extract_fold_tokens_folded(&folded)
}

/// Emits edge prefixes (lengths 1..=MAX_PREFIX_CHARS) for BOTH the full folded
/// title string AND individual non-CJK words so type-ahead queries like "matr"
/// match "The Matrix" and "knigh" match "The Dark Knight".
pub fn extract_edge_prefixes(input: &str) -> Vec<String> {
    let folded = fold_text(input);
    let trimmed = folded.trim();
    if trimmed.is_empty() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let mut seen = HashSet::new();

    let mut push_prefixes = |src: &str| {
        let mut buf = String::new();
        for (idx, ch) in src.chars().enumerate() {
            if idx >= MAX_PREFIX_CHARS {
                break;
            }
            buf.push(ch);
            if !buf.trim().is_empty() && seen.insert(buf.clone()) {
                out.push(buf.clone());
            }
        }
    };

    // 1. Full folded title prefixes (e.g. "the mat" -> "The Matrix").
    push_prefixes(trimmed);

    // 2. Per-word prefixes for individual non-CJK words (e.g. "matr" -> "The Matrix").
    for word in extract_fold_tokens_folded(trimmed) {
        if !word.chars().any(is_non_ascii_script) {
            push_prefixes(&word);
        }
    }

    out
}

pub struct VecTokenStream {
    tokens: Vec<Token>,
    index: usize,
}

impl VecTokenStream {
    fn from_strings(strings: Vec<String>) -> Self {
        let tokens = strings
            .into_iter()
            .enumerate()
            .map(|(i, text)| Token {
                offset_from: 0,
                offset_to: text.len(),
                position: i,
                text,
                position_length: 1,
            })
            .collect();
        Self { tokens, index: 0 }
    }
}

impl TokenStream for VecTokenStream {
    fn advance(&mut self) -> bool {
        if self.index < self.tokens.len() {
            self.index += 1;
            true
        } else {
            false
        }
    }

    fn token(&self) -> &Token {
        &self.tokens[self.index - 1]
    }

    fn token_mut(&mut self) -> &mut Token {
        &mut self.tokens[self.index - 1]
    }
}

#[derive(Clone, Default)]
pub struct FoldTokenizer;

impl Tokenizer for FoldTokenizer {
    type TokenStream<'a> = VecTokenStream;

    fn token_stream<'a>(&'a mut self, text: &'a str) -> Self::TokenStream<'a> {
        VecTokenStream::from_strings(extract_fold_tokens(text))
    }
}

#[derive(Clone, Default)]
pub struct CjkBigramTokenizer;

impl Tokenizer for CjkBigramTokenizer {
    type TokenStream<'a> = VecTokenStream;

    fn token_stream<'a>(&'a mut self, text: &'a str) -> Self::TokenStream<'a> {
        VecTokenStream::from_strings(extract_cjk_bigrams(text))
    }
}

#[derive(Clone, Default)]
pub struct EdgePrefixTokenizer;

impl Tokenizer for EdgePrefixTokenizer {
    type TokenStream<'a> = VecTokenStream;

    fn token_stream<'a>(&'a mut self, text: &'a str) -> Self::TokenStream<'a> {
        VecTokenStream::from_strings(extract_edge_prefixes(text))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn edge_prefixes_cover_full_title_and_individual_words() {
        let matrix = extract_edge_prefixes("The Matrix");
        assert!(matrix.contains(&"the mat".to_string()));
        assert!(matrix.contains(&"matr".to_string()));
        assert!(matrix.contains(&"matrix".to_string()));

        let knight = extract_edge_prefixes("The Dark Knight");
        assert!(knight.contains(&"knigh".to_string()));
        assert!(knight.contains(&"dark".to_string()));
    }

    #[test]
    fn accented_latin_is_not_cjk_script() {
        assert!(!is_non_ascii_script('é'));
        assert!(!is_non_ascii_script('ü'));
        assert!(is_non_ascii_script('巨'));
        assert!(is_non_ascii_script('の'));
        assert!(is_non_ascii_script('한'));

        assert!(extract_cjk_bigrams("Café Amélie").is_empty());
        let bigrams = extract_cjk_bigrams("进击的巨人");
        assert!(bigrams.contains(&"巨人".to_string()));
        assert!(extract_fold_tokens("Café").contains(&"café".to_string()));
    }

    #[test]
    fn fold_text_ascii_fast_path_matches_unicode_nfkc_for_all_ascii_bytes() {
        let all_ascii: String = (0u8..=127u8).map(|b| b as char).collect();
        let mut slow = String::with_capacity(all_ascii.len());
        for ch in all_ascii.nfkc() {
            for lc in ch.to_lowercase() {
                slow.push(lc);
            }
        }
        assert_eq!(fold_text(&all_ascii), slow);
        assert_eq!(
            fold_text("  The Dark Knight: 2008! \t\n"),
            "  the dark knight: 2008! \t\n"
        );
        // Fullwidth ASCII still takes the Unicode NFKC path.
        assert_eq!(fold_text("ＡＮＩＭＥ ２０２６"), "anime 2026");

        let folded_cjk = fold_text("ＡＮＩＭＥ 进击的巨人");
        assert_eq!(
            extract_cjk_bigrams_folded(&folded_cjk),
            extract_cjk_bigrams("ＡＮＩＭＥ 进击的巨人")
        );
        assert_eq!(
            extract_fold_tokens_folded(&folded_cjk),
            extract_fold_tokens("ＡＮＩＭＥ 进击的巨人")
        );
    }
}
