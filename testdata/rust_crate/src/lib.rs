//! The fixture crate of the Rust adapter's self-tests: the guard test in
//! `mod tests` and the decorative one both see `classify_word`, and
//! `tests/it_works.rs` covers the integration target.
//!
//! The lexer of adapter_rust.go reads this file; nothing here runs without
//! cargo, and the self-test skips the crate's end-to-end run when cargo is
//! absent.

/// Counts the letters of a word. The guard test pins this; the stub the
/// revert variants restore returns 0, and the guard notices.
pub fn classify_word(word: &str) -> u32 {
    word.chars().filter(|c| c.is_alphabetic()).count() as u32
}

#[cfg(test)]
mod tests;