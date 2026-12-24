package tts

import (
	"strings"
	"unicode/utf8"
)

const (
	sentenceDelims  = "。！？!?…\n；"
	secondaryDelims = "，,、：:"
)

// CleanText 剔除 SSML 不支持的控制字符，并把 CR/CRLF 归一为 LF。
func CleanText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevCR := false
	for _, r := range s {
		if r == '\r' {
			b.WriteRune('\n')
			prevCR = true
			continue
		}
		if r == '\n' && prevCR {
			prevCR = false
			continue
		}
		prevCR = false
		if r == '\t' || r == '\n' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// EscapeSSML 转义会破坏 SSML 文本节点的三个字符。
func EscapeSSML(s string) string {
	if !strings.ContainsAny(s, "&<>") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func escapedRunesLen(s string) int {
	n := 0
	for _, r := range s {
		n += escapedRuneLen(r)
	}
	return n
}

func escapedRuneLen(r rune) int {
	switch r {
	case '&':
		return len("&amp;")
	case '<':
		return len("&lt;")
	case '>':
		return len("&gt;")
	}
	return utf8.RuneLen(r)
}

// splitChunks 在原始（未转义）文本上切段：每段原始 rune 数 ≤ maxRunes，
// 转义后的 UTF-8 字节数 ≤ maxBytes。优先在句末标点切，其次次级标点，最后按 rune 硬切。
func splitChunks(text string, maxRunes, maxBytes int) []string {
	if text == "" {
		return nil
	}
	var chunks []string
	var cur strings.Builder
	curRunes, curBytes := 0, 0

	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curRunes, curBytes = 0, 0
		}
	}

	var feed func(piece string)
	feed = func(piece string) {
		if piece == "" {
			return
		}
		if fitsPiece(piece, maxRunes, maxBytes) {
			pr := utf8.RuneCountInString(piece)
			pb := escapedRunesLen(piece)
			if curRunes+pr > maxRunes || curBytes+pb > maxBytes {
				flush()
			}
			cur.WriteString(piece)
			curRunes += pr
			curBytes += pb
			return
		}
		flush()
		parts := splitAfterAny(piece, secondaryDelims)
		if len(parts) > 1 {
			for _, p := range parts {
				feed(p)
			}
			return
		}
		for _, unit := range hardCut(piece, maxRunes, maxBytes) {
			feed(unit)
		}
	}

	for _, piece := range splitAfterAny(text, sentenceDelims) {
		feed(piece)
	}
	flush()
	return chunks
}

func fitsPiece(piece string, maxRunes, maxBytes int) bool {
	return utf8.RuneCountInString(piece) <= maxRunes && escapedRunesLen(piece) <= maxBytes
}

// splitAfterAny 在任一给定分隔符（或紧随其后的收尾引号/括号）之后切开，分隔符保留在前一段末尾。
func splitAfterAny(s, delims string) []string {
	var parts []string
	var b strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		b.WriteRune(r)
		if strings.ContainsRune(delims, r) {
			for i+1 < len(runes) && strings.ContainsRune("”’」』）)]】》\"'", runes[i+1]) {
				i++
				b.WriteRune(runes[i])
			}
			parts = append(parts, b.String())
			b.Reset()
		}
	}
	if b.Len() > 0 {
		parts = append(parts, b.String())
	}
	return parts
}

// hardCut 按 rune 硬切，保证不破坏 UTF-8 且满足预算。
func hardCut(piece string, maxRunes, maxBytes int) []string {
	var out []string
	var b strings.Builder
	nRunes, nBytes := 0, 0
	for _, r := range piece {
		bl := escapedRuneLen(r)
		if nRunes+1 > maxRunes || nBytes+bl > maxBytes {
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
				nRunes, nBytes = 0, 0
			}
		}
		b.WriteRune(r)
		nRunes++
		nBytes += bl
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
