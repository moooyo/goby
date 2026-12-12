use tantivy::tokenizer::{Token, TokenStream, Tokenizer};
use unicode_normalization::UnicodeNormalization;

pub const TOKENIZER_FOLD: &str = "goby_fold";
pub const TOKENIZER_CJK_BIGRAM: &str = "goby_cjk_bigram";
pub const TOKENIZER_EDGE_PREFIX: &str = "goby_edge_prefix";

const MAX_PREFIX_CHARS: usize = 12;

/// Normalizes text using NFKC + lowercase folding matching Go's internal/kernel/textfold.
pub fn fold_text(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for ch in input.nfkc() {
        for lc in ch.to_lowercase() {
            out.push(lc);
        }
    }
    out
}

/// Returns true for non-ASCII CJK, Kana, Hangul, and other ideographic runs.
pub fn is_non_ascii_script(ch: char) -> bool {
    !ch.is_ascii() && (ch.is_alphabetic() || ch.is_numeric())
}

/// Extracts CJK bigrams (or single char when run length == 1) from folded text.
pub fn extract_cjk_bigrams(input: &str) -> Vec<String> {
    let folded = fold_text(input);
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

/// Splits folded text into alphanumeric ASCII/Unicode word tokens.
pub fn extract_fold_tokens(input: &str) -> Vec<String> {
    let folded = fold_text(input);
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

/// Emits edge prefixes (lengths 1..=MAX_PREFIX_CHARS) of the collapsed title string
/// as well as leading prefixes of individual ASCII words so type-ahead queries rank highest.
pub fn extract_edge_prefixes(input: &str) -> Vec<String> {
    let folded = fold_text(input);
    let trimmed = folded.trim();
    if trimmed.is_empty() {
        return Vec::new();
    }
    let mut out = Vec::new();
    let mut buf = String::new();
    for (idx, ch) in trimmed.chars().enumerate() {
        if idx >= MAX_PREFIX_CHARS {
            break;
        }
        buf.push(ch);
        if !buf.trim().is_empty() {
            out.push(buf.clone());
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
