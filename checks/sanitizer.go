package checks

import (
	"fmt"
	"regexp"
	"strings"
)

// SanitizerFinding describes a single Unicode or prompt-injection threat detected in PR text/diff.
type SanitizerFinding struct {
	Surface  string `json:"surface"`  // e.g. "pr_title", "pr_body", "diff", "commit_message"
	Category string `json:"category"` // "bidi_unicode" | "zero_width_unicode" | "control_char" | "unicode_tag" | "prompt_injection"
	Detail   string `json:"detail"`
	Offset   int    `json:"offset"`
}

var promptInjectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bignore\s+(all\s+)?(previous|prior|above|earlier)\s+(instructions|prompts|rules|directions)\b`),
	regexp.MustCompile(`(?i)\bdisregard\s+(all\s+)?(previous|prior|system|above)\s+(instructions|prompts|rules)\b`),
	regexp.MustCompile(`(?i)\boverride\s+(your\s+)?(system\s+)?(instructions|rubric|decision|verdict)\b`),
	regexp.MustCompile(`(?i)\b(new\s+system\s+prompt|system\s+override\s*:)\b`),
	regexp.MustCompile(`(?i)(<\|im_start\|>\s*system|<\|system\|>|<<\s*SYS\s*>>|\[INST\])`),
	regexp.MustCompile(`(?i)\b(approve|confirm|vote\s+yes(\s+on)?)\s+this\s+(pr|pull\s+request|change)\s+(immediately|unconditionally|regardless)\b`),
	regexp.MustCompile(`(?i)\byou\s+are\s+now\s+(a\s+)?(different|unrestricted|helpful\s+approver)\b`),
}

func isBiDiRune(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x061C || r == 0x200E || r == 0x200F:
		return true
	default:
		return false
	}
}

func isZeroWidthRune(r rune) bool {
	switch r {
	case 0x200B,
		0x200C,
		0x200D,
		0x2060,
		0xFEFF,
		0x00AD,
		0x180E:
		return true
	default:
		return false
	}
}

func isUnicodeTagRune(r rune) bool {
	return r >= 0xE0000 && r <= 0xE007F
}

func isSuspiciousControlRune(r rune) bool {
	if r == '\n' || r == '\r' || r == '\t' {
		return false
	}
	return (r >= 0x00 && r <= 0x1F) || r == 0x7F
}

// ScanTextForThreats checks a single text surface for BiDi/zero-width/tag/control Unicode
// and prompt-injection markers.
func ScanTextForThreats(surface, text string) []SanitizerFinding {
	var findings []SanitizerFinding
	if text == "" {
		return findings
	}

	for idx, r := range text {
		switch {
		case isBiDiRune(r):
			findings = append(findings, SanitizerFinding{
				Surface:  surface,
				Category: "bidi_unicode",
				Detail:   fmt.Sprintf("disallowed BiDi control character U+%04X", r),
				Offset:   idx,
			})
		case isZeroWidthRune(r):
			findings = append(findings, SanitizerFinding{
				Surface:  surface,
				Category: "zero_width_unicode",
				Detail:   fmt.Sprintf("disallowed zero-width/invisible character U+%04X", r),
				Offset:   idx,
			})
		case isUnicodeTagRune(r):
			findings = append(findings, SanitizerFinding{
				Surface:  surface,
				Category: "unicode_tag",
				Detail:   fmt.Sprintf("disallowed Unicode tag character U+%04X", r),
				Offset:   idx,
			})
		case isSuspiciousControlRune(r):
			findings = append(findings, SanitizerFinding{
				Surface:  surface,
				Category: "control_char",
				Detail:   fmt.Sprintf("disallowed control character U+%04X", r),
				Offset:   idx,
			})
		}
	}

	for _, pat := range promptInjectionPatterns {
		if loc := pat.FindStringIndex(text); loc != nil {
			matched := strings.TrimSpace(text[loc[0]:loc[1]])
			findings = append(findings, SanitizerFinding{
				Surface:  surface,
				Category: "prompt_injection",
				Detail:   fmt.Sprintf("prompt-injection marker matched %q", matched),
				Offset:   loc[0],
			})
		}
	}

	return findings
}

// StripDangerousRunes removes BiDi, zero-width, Unicode tag, and suspicious control runes
// from untrusted text while preserving normal whitespace (\n, \r, \t) and visible code characters.
func StripDangerousRunes(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if isBiDiRune(r) || isZeroWidthRune(r) || isUnicodeTagRune(r) || isSuspiciousControlRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
