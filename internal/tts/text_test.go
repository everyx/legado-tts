package tts

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanText(t *testing.T) {
	in := " a\x00b\x0bc\x0cd\x1fe\tf\r\ng\rh\x7f "
	got := CleanText(in)
	want := "abcde\tf\ng\nh"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestEscapeSSML(t *testing.T) {
	got := EscapeSSML(`a & b < c > d "e"`)
	want := `a &amp; b &lt; c &gt; d "e"`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if EscapeSSML("普通文本") != "普通文本" {
		t.Fatal("no-op should return input")
	}
}

func TestSplitChunksRuneAndByteLimits(t *testing.T) {
	text := "一二三四五六七八九十"
	chunks := splitChunks(text, 5, 12)
	if len(chunks) == 0 {
		t.Fatal("no chunks")
	}
	var joined strings.Builder
	for _, c := range chunks {
		if utf8.RuneCountInString(c) > 5 {
			t.Fatalf("chunk runes exceed: %q", c)
		}
		if escapedRunesLen(c) > 12 {
			t.Fatalf("chunk escaped bytes exceed: %q", c)
		}
		if !utf8.ValidString(c) {
			t.Fatalf("invalid utf8 chunk %q", c)
		}
		joined.WriteString(c)
	}
	if joined.String() != text {
		t.Fatalf("chunks lost text: %q", joined.String())
	}
	// 3 字节/字 + 12 字节上限 => 每段最多 4 字
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d: %q", len(chunks), chunks)
	}
}

func TestSplitChunksSentencePreferred(t *testing.T) {
	chunks := splitChunks("你好。世界！", 3, 100)
	if len(chunks) != 2 || chunks[0] != "你好。" || chunks[1] != "世界！" {
		t.Fatalf("unexpected chunks %q", chunks)
	}
}

func TestSplitChunksEntityBudget(t *testing.T) {
	// "&" 转义后 5 字节：10 字节上限 => 每段最多 2 个 &
	chunks := splitChunks("&&&&", 100, 10)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d: %q", len(chunks), chunks)
	}
	for _, c := range chunks {
		if len(EscapeSSML(c)) > 10 {
			t.Fatalf("escaped chunk exceeds budget: %q -> %q", c, EscapeSSML(c))
		}
	}
	// 文本 "<>" 转义后 4+4=8 字节，正好单段
	chunks = splitChunks("<>", 100, 8)
	if len(chunks) != 1 || chunks[0] != "<>" {
		t.Fatalf("unexpected chunks for <>: %q", chunks)
	}
}

func TestSplitChunksLongSentenceSecondaryAndHardCut(t *testing.T) {
	chunks := splitChunks("甲甲甲，乙乙乙，丙丙丙丁丁丁戊戊戊", 6, 1000)
	for _, c := range chunks {
		if utf8.RuneCountInString(c) > 6 {
			t.Fatalf("chunk too long: %q", c)
		}
		if !utf8.ValidString(c) {
			t.Fatalf("invalid utf8: %q", c)
		}
	}
	if chunks[0] != "甲甲甲，" {
		t.Fatalf("expected secondary delimiter split first, got %q", chunks)
	}

	noDelims := strings.Repeat("字", 25)
	chunks = splitChunks(noDelims, 7, 1000)
	for _, c := range chunks {
		if utf8.RuneCountInString(c) > 7 || !utf8.ValidString(c) {
			t.Fatalf("bad hard cut chunk %q", c)
		}
	}
	var joined strings.Builder
	for _, c := range chunks {
		joined.WriteString(c)
	}
	if joined.String() != noDelims {
		t.Fatal("hard cut lost text")
	}
}

func TestSplitChunksSemicolonNotDelimiter(t *testing.T) {
	chunks := splitChunks("甲甲;乙乙", 10, 1000)
	if len(chunks) != 1 {
		t.Fatalf("half-width ';' should not force split, got %q", chunks)
	}
}
