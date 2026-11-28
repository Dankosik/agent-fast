package snapshot

import (
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Prompt-injection & control-character sanitization for untrusted repo strings
// ---------------------------------------------------------------------------

// sanitizeRepoText neutralizes control characters, ANSI escape sequences,
// invisible Unicode smuggling characters (Tags U+E0000..U+E007F, bidi controls,
// zero-width/variation selectors), line breaks, and XML delimiter brackets
// ('<' / '>') in repository-derived strings before SessionStart injection.
//
// maxRunes caps the returned length in Unicode code points (0 = no cap).
func sanitizeRepoText(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	if isCleanSafeASCII(s, maxRunes) {
		return s
	}

	s = stripANSISequences(s)

	var b strings.Builder
	b.Grow(len(s))
	runes := 0
	prevSpace := true // trims leading whitespace naturally

	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' || r == '\u00a0' || r == '\u2028' || r == '\u2029' {
			if !prevSpace {
				if maxRunes > 0 && runes >= maxRunes {
					break
				}
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
			continue
		}
		if isDangerousRune(r) || r == '<' || r == '>' {
			continue
		}
		if maxRunes > 0 && runes >= maxRunes {
			break
		}
		b.WriteRune(r)
		runes++
		prevSpace = false
	}

	return strings.TrimRight(b.String(), " ")
}

// sanitizeVersionSpec filters a dependency/runtime version constraint (such as
// Python's requires-python ">=3.12,<4.0" or "^3.11") using a strict allowlist
// so comparator operators survive while XML tags or prose injections cannot.
func sanitizeVersionSpec(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	s = stripANSISequences(s)
	var b strings.Builder
	b.Grow(len(s))
	runes := 0
	prevSpace := true
	hasDigit := false
	prevLT := false

	for _, r := range s {
		if r == ' ' || r == '\t' {
			if !prevSpace {
				if maxRunes > 0 && runes >= maxRunes {
					break
				}
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
			continue
		}
		if !isVersionSpecRune(r) {
			return ""
		}
		// Reject XML-like tag openings (e.g. "<script>" or "<system>"): in valid
		// version specs '<' is followed only by '=', a digit, or whitespace.
		if prevLT && ((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return ""
		}
		if r >= '0' && r <= '9' {
			hasDigit = true
		}
		prevLT = r == '<'
		if maxRunes > 0 && runes >= maxRunes {
			break
		}
		b.WriteRune(r)
		runes++
		prevSpace = false
	}
	if !hasDigit {
		return ""
	}
	return strings.TrimRight(b.String(), " ")
}

func isVersionSpecRune(r rune) bool {
	if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
		return true
	}
	switch r {
	case '.', ',', '>', '<', '=', '!', '~', '^', '*', '-', '_', '+', '|':
		return true
	default:
		return false
	}
}

func isCleanSafeASCII(s string, maxRunes int) bool {
	if maxRunes > 0 && len(s) > maxRunes {
		return false
	}
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '<' || c == '>' {
			return false
		}
		if c == ' ' {
			if prevSpace {
				return false
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
	}
	return !prevSpace
}

func isDangerousRune(r rune) bool {
	// C0/C1 controls and DEL.
	if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return true
	}
	// Soft hyphen.
	if r == 0x00AD {
		return true
	}
	// Arabic letter mark & zero-width / bidi / BOM controls.
	if r == 0x061C || (r >= 0x200B && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || r == 0x2060 || (r >= 0x2066 && r <= 0x2069) || r == 0xFEFF {
		return true
	}
	// Variation selectors (BMP & supplementary).
	if (r >= 0xFE00 && r <= 0xFE0F) || (r >= 0xE0100 && r <= 0xE01EF) {
		return true
	}
	// Deprecated Unicode Tags block (ASCII smuggling vector).
	if r >= 0xE0000 && r <= 0xE007F {
		return true
	}
	// Invalid replacement rune from malformed UTF-8.
	if r == utf8.RuneError {
		return true
	}
	return false
}

// stripANSISequences removes ANSI CSI (\x1b[...) and OSC (\x1b]...BEL/ST) escapes.
func stripANSISequences(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\x1b' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI: ESC [ params intermediates final(0x40..0x7E)
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				j++
			}
			i = j
		case ']': // OSC: ESC ] ... (BEL or ESC \)
			j := i + 2
			for j < len(s) {
				if s[j] == '\x07' {
					j++
					break
				}
				if s[j] == '\x1b' && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default:
			// Drop ESC + next byte (e.g. 2-byte Fe/Fp escape).
			i += 2
		}
	}
	return b.String()
}
