use super::classify_word;

/* A nested /* comment */ still closes at the outer end, so the tests after
 * it are seen. */

fn is_letter(c: char) -> bool {
    c.is_alphabetic()
}

fn first(s: &str) -> &str {
    s.get(..1).unwrap_or(s)
}

#[test]
fn guard_counts_letters() {
    assert_eq!(classify_word("ab3"), 2);
}

#[test]
fn decorative_uses_raw() {
    // 'x' is a char literal and 'a a lifetime: the lexer tells them apart.
    let c = 'x';
    assert!(is_letter(c));
    assert_eq!(first("ab"), "a");
    // The #[test] inside the raw string below is data, never a test.
    let raw = r#"data: #[test] fn fake() {}"#;
    assert!(raw.contains("data"));
    assert!(is_letter('\u{78}'));
}