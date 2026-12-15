use std::collections::HashSet;

pub const MAX_HOTWORD_TERMS: usize = 50;
pub const MAX_HOTWORD_CHARS: usize = 800;

/// Sanitizes, deduplicates, and bounds an incoming OpenAI `prompt` string into a focused
/// hotword list (`<= 50` terms, `<= 800` chars).
///
/// - Splits on `,` `，` `、` `;` `；` `\r` `\n`
/// - Strips control characters, `<|...|>` special-token literals, and surrounding quotes/bullets
/// - Deduplicates case-insensitively for ASCII while keeping CJK characters exact
/// - Never errors; degrades gracefully to `Vec::new()` on malformed input
pub fn parse_hotwords(raw_prompt: Option<&str>) -> Vec<String> {
    let Some(raw) = raw_prompt else {
        return Vec::new();
    };
    if raw.is_empty() {
        return Vec::new();
    }

    let mut terms = Vec::new();
    let mut seen = HashSet::new();
    let mut used_chars = 0usize;

    for piece in raw.split([',', '，', '、', ';', '；', '\r', '\n']) {
        if terms.len() >= MAX_HOTWORD_TERMS {
            break;
        }
        let cleaned = sanitize_single_term(piece);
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
        let input = " \"CoreAudio\"，coreaudio、Tailscale; tailscale；\n- 比亚迪 DM-i\r\n• 比亚迪 dm-i\n‘Silero VAD’ , <||> hi <|endoftext|> \x00\x07 ";
        let got = parse_hotwords(Some(input));
        assert_eq!(
            got,
            vec!["CoreAudio", "Tailscale", "比亚迪 DM-i", "Silero VAD", "hi"]
        );
    }

    #[test]
    fn enforces_max_50_terms_and_800_chars() {
        let hundred_terms = (0..100)
            .map(|i| format!("Term{i}"))
            .collect::<Vec<_>>()
            .join(", ");
        let capped = parse_hotwords(Some(&hundred_terms));
        assert_eq!(capped.len(), 50);
        assert_eq!(capped[0], "Term0");
        assert_eq!(capped[49], "Term49");

        // 40 terms of 30 CJK chars each = 1200 chars -> must stop at <= 800 chars.
        let long_terms = (0..40)
            .map(|i| format!("专有名词{:02}{}", i, "字".repeat(24)))
            .collect::<Vec<_>>()
            .join("，");
        let char_capped = parse_hotwords(Some(&long_terms));
        assert!(char_capped.len() < 40);
        let joined_chars = char_capped.join(", ").chars().count();
        assert!(
            joined_chars <= MAX_HOTWORD_CHARS,
            "joined_chars={joined_chars}"
        );

        // Single huge unseparated blob truncates cleanly to 800 chars.
        let huge_single = "热".repeat(1500);
        let single_capped = parse_hotwords(Some(&huge_single));
        assert_eq!(single_capped.len(), 1);
        assert_eq!(single_capped[0].chars().count(), MAX_HOTWORD_CHARS);
    }

    #[test]
    fn degrades_gracefully_on_empty_or_control_only_input() {
        assert!(parse_hotwords(None).is_empty());
        assert!(parse_hotwords(Some("")).is_empty());
        assert!(parse_hotwords(Some(" , ， 、 ; ； \r\n \x00 <|endoftext|> \"\" - • ")).is_empty());
    }
}
