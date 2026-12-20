use std::collections::HashSet;

pub const MAX_HOTWORD_TERMS: usize = 256;
pub const MAX_HOTWORD_CHARS: usize = 4096;

/// Sanitizes, deduplicates, and bounds an incoming OpenAI `prompt` string into a focused
/// hotword list (`<= 256` terms, `<= 4096` chars).
///
/// Delimiter rules:
/// - **Newline-delimited mode** (`>= 2` non-empty lines): each line is treated as a single term so
///   proper nouns containing `,` or `;` (e.g. `Acme, Inc.` or `Smith; Jones`) are never split.
/// - **Inline mode** (`<= 1` non-empty line): splits on unquoted, unescaped `,` `，` `、` `;` `；`
///   while preserving delimiters inside quoted tokens (`"Acme, Inc."`) or escaped with `\`
///   (`Acme\, Inc.`).
/// - Strips control characters, `<|...|>` special-token literals, and surrounding quotes/bullets.
/// - Deduplicates case-insensitively for ASCII while keeping CJK characters exact.
/// - Never errors; degrades gracefully to `Vec::new()` on malformed input.
pub fn parse_hotwords(raw_prompt: Option<&str>) -> Vec<String> {
    let Some(raw) = raw_prompt else {
        return Vec::new();
    };
    if raw.is_empty() {
        return Vec::new();
    }

    let raw_pieces = split_hotword_pieces(raw);

    let mut terms = Vec::new();
    let mut seen = HashSet::new();
    let mut used_chars = 0usize;

    for piece in raw_pieces {
        if terms.len() >= MAX_HOTWORD_TERMS {
            break;
        }
        let cleaned = sanitize_single_term(&piece);
        if cleaned.is_empty() {
            continue;
        }

        // Case-insensitive for ASCII letters, exact for CJK / non-ASCII.
        let dedupe_key = cleaned.to_ascii_lowercase();
        if seen.contains(&dedupe_key) {
            continue;
        }

        let sep_chars = if terms.is_empty() { 0 } else { 2 }; // ", "
        let term_chars = cleaned.chars().count();

        if used_chars + sep_chars + term_chars > MAX_HOTWORD_CHARS {
            if terms.is_empty() {
                let truncated: String = cleaned.chars().take(MAX_HOTWORD_CHARS).collect();
                let trimmed = truncated.trim().to_owned();
                if !trimmed.is_empty() {
                    terms.push(trimmed);
                }
            }
            break;
        }

        seen.insert(dedupe_key);
        used_chars += sep_chars + term_chars;
        terms.push(cleaned);
    }

    terms
}

fn is_inline_delimiter(ch: char) -> bool {
    matches!(ch, ',' | '，' | '、' | ';' | '；')
}

fn matching_closing_quote(open: char) -> Option<char> {
    match open {
        '"' => Some('"'),
        '\'' => Some('\''),
        '`' => Some('`'),
        '“' => Some('”'),
        '‘' => Some('’'),
        _ => None,
    }
}

fn unescape_delimiters(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut chars = s.chars().peekable();
    while let Some(ch) = chars.next() {
        if ch == '\\'
            && let Some(&next) = chars.peek()
            && (is_inline_delimiter(next) || matches!(next, '\\' | '"' | '\'' | '`'))
        {
            out.push(chars.next().unwrap());
            continue;
        }
        out.push(ch);
    }
    out
}

fn split_hotword_pieces(raw: &str) -> Vec<String> {
    let non_empty_lines: Vec<&str> = raw
        .split(['\r', '\n'])
        .map(str::trim)
        .filter(|line| !line.is_empty())
        .collect();

    if non_empty_lines.len() >= 2 {
        return non_empty_lines
            .into_iter()
            .map(unescape_delimiters)
            .collect();
    }

    let Some(&single_line) = non_empty_lines.first() else {
        return Vec::new();
    };

    let mut pieces = Vec::new();
    let mut current = String::new();
    let mut active_close_quote: Option<char> = None;
    let mut at_token_start = true;
    let mut chars = single_line.chars().peekable();

    while let Some(ch) = chars.next() {
        if ch == '\\'
            && let Some(&next) = chars.peek()
            && (is_inline_delimiter(next) || matches!(next, '\\' | '"' | '\'' | '`'))
        {
            current.push(chars.next().unwrap());
            at_token_start = false;
            continue;
        }

        if let Some(close) = active_close_quote {
            if ch == close {
                active_close_quote = None;
            } else {
                current.push(ch);
            }
            continue;
        }

        if is_inline_delimiter(ch) {
            pieces.push(std::mem::take(&mut current));
            at_token_start = true;
            continue;
        }

        if at_token_start {
            if ch.is_whitespace() || matches!(ch, '-' | '*' | '•' | '·' | '>' | '+') {
                current.push(ch);
                continue;
            }
            if let Some(close) = matching_closing_quote(ch) {
                active_close_quote = Some(close);
                at_token_start = false;
                continue;
            }
            at_token_start = false;
        }

        current.push(ch);
    }

    if !current.is_empty() {
        pieces.push(current);
    }

    pieces
}

fn sanitize_single_term(raw: &str) -> String {
    // 1. Strip control characters (including NUL, tabs converted to space).
    let mut buf = String::with_capacity(raw.len());
    for ch in raw.chars() {
        if ch == '\t' {
            buf.push(' ');
        } else if !ch.is_control() {
            buf.push(ch);
        }
    }

    // 2. Strip `<|...|>` special-token literals rejected by transcribe.cpp.
    let without_tokens = strip_special_token_literals(&buf);

    // 3. Repeatedly strip surrounding whitespace, quotes, and leading list bullets.
    let mut slice = without_tokens.as_str();
    loop {
        let prev = slice;
        slice = slice.trim();
        slice = slice.trim_start_matches(['-', '*', '•', '·', '>', '+']);
        slice = slice.trim();
        slice = strip_matching_quotes(slice);
        // Also strip unmatched leading/trailing quote characters.
        slice = slice.trim_matches(['"', '\'', '`', '“', '”', '‘', '’']);
        if slice == prev {
            break;
        }
    }

    // Collapse internal runs of whitespace to single ASCII space.
    let mut normalized = String::with_capacity(slice.len());
    let mut prev_space = false;
    for ch in slice.chars() {
        if ch.is_whitespace() {
            if !prev_space {
                normalized.push(' ');
                prev_space = true;
            }
        } else {
            normalized.push(ch);
            prev_space = false;
        }
    }
    if normalized
        .chars()
        .all(|c| c.is_whitespace() || is_inline_delimiter(c))
    {
        return String::new();
    }
    normalized
}

fn strip_special_token_literals(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut rest = s;
    while let Some(start) = rest.find("<|") {
        out.push_str(&rest[..start]);
        let after_open = &rest[start + 2..];
        if let Some(end) = after_open.find("|>") {
            rest = &after_open[end + 2..];
        } else {
            // Unclosed `<|`: drop the marker prefix so no literal `<|...` remains.
            rest = after_open;
        }
    }
    out.push_str(rest);
    out
}

fn strip_matching_quotes(s: &str) -> &str {
    for (open, close) in [('"', '"'), ('\'', '\''), ('`', '`'), ('“', '”'), ('‘', '’')] {
        if s.starts_with(open) && s.ends_with(close) && s.chars().count() >= 2 {
            return &s[open.len_utf8()..s.len() - close.len_utf8()];
        }
    }
    s
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn splits_multilingual_delimiters_and_dedupes_ascii_vs_cjk() {
        let input = " \"CoreAudio\"，coreaudio、Tailscale; tailscale； ‘Silero VAD’ , <||> hi <|endoftext|> \x00\x07 ";
        let got = parse_hotwords(Some(input));
        assert_eq!(got, vec!["CoreAudio", "Tailscale", "Silero VAD", "hi"]);
    }

    #[test]
    fn preserves_commas_and_semicolons_when_newline_delimited_quoted_or_escaped() {
        // Newline-delimited mode: commas and semicolons inside terms stay intact.
        let newline_input = "Acme, Inc.\nSmith; Jones\r\n- 比亚迪 DM-i\n• 比亚迪 dm-i\n‘Silero VAD’";
        let got_nl = parse_hotwords(Some(newline_input));
        assert_eq!(
            got_nl,
            vec!["Acme, Inc.", "Smith; Jones", "比亚迪 DM-i", "Silero VAD"]
        );

        // Inline quoted & escaped mode: quoted/escaped `,`/`;` stay intact while apostrophes inside
        // unquoted words (O'Reilly) do not swallow subsequent delimiters.
        let inline_input =
            r#""Acme, Inc.", "Smith; Jones", O'Reilly, Foo\, Bar; Baz\; Qux, Tailscale"#;
        let got_inline = parse_hotwords(Some(inline_input));
        assert_eq!(
            got_inline,
            vec![
                "Acme, Inc.",
                "Smith; Jones",
                "O'Reilly",
                "Foo, Bar",
                "Baz; Qux",
                "Tailscale"
            ]
        );
    }

    #[test]
    fn preserves_over_50_terms_and_enforces_upper_bounds() {
        let hundred_terms = (0..120)
            .map(|i| format!("Term{i}"))
            .collect::<Vec<_>>()
            .join(", ");
        let got_120 = parse_hotwords(Some(&hundred_terms));
        assert_eq!(got_120.len(), 120);
        assert_eq!(got_120[0], "Term0");
        assert_eq!(got_120[119], "Term119");

        let four_hundred_terms = (0..400)
            .map(|i| format!("T{i}"))
            .collect::<Vec<_>>()
            .join(", ");
        let capped = parse_hotwords(Some(&four_hundred_terms));
        assert_eq!(capped.len(), MAX_HOTWORD_TERMS);

        // Large CJK list must stay within MAX_HOTWORD_CHARS.
        let long_terms = (0..200)
            .map(|i| format!("专有名词{:03}{}", i, "字".repeat(24)))
            .collect::<Vec<_>>()
            .join("，");
        let char_capped = parse_hotwords(Some(&long_terms));
        assert!(char_capped.len() < 200);
        let joined_chars = char_capped.join(", ").chars().count();
        assert!(
            joined_chars <= MAX_HOTWORD_CHARS,
            "joined_chars={joined_chars}"
        );

        // Single huge unseparated blob truncates cleanly to MAX_HOTWORD_CHARS.
        let huge_single = "热".repeat(MAX_HOTWORD_CHARS + 500);
        let single_capped = parse_hotwords(Some(&huge_single));
        assert_eq!(single_capped.len(), 1);
        assert_eq!(single_capped[0].chars().count(), MAX_HOTWORD_CHARS);
    }

    #[test]
    fn degrades_gracefully_on_empty_or_control_only_input() {
        assert!(parse_hotwords(None).is_empty());
        assert!(parse_hotwords(Some("")).is_empty());
        assert!(
            parse_hotwords(Some(" , ， 、 ; ； \r\n \x00 <|endoftext|> \"\" - • ")).is_empty()
        );
    }
}
