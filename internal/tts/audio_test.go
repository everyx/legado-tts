package tts

import (
	"bytes"
	"errors"
	"testing"
)

func mp3Frame(n int) []byte {
	b := []byte{0xFF, 0xF3, 0x64, 0xC4}
	for len(b) < n {
		b = append(b, 0x11, 0x22, 0x33)
	}
	return b[:n]
}

func id3v2(payload []byte) []byte {
	// synchsafe size of payload
	n := len(payload)
	h := []byte{
		'I', 'D', '3', 4, 0, 0,
		byte((n >> 21) & 0x7f), byte((n >> 14) & 0x7f), byte((n >> 7) & 0x7f), byte(n & 0x7f),
	}
	return append(h, payload...)
}

func TestPrepareChunkPlainMP3(t *testing.T) {
	in := mp3Frame(16)
	out, err := PrepareChunk(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, in) {
		t.Fatal("plain mp3 should pass through")
	}
}

func TestPrepareChunkStripsID3(t *testing.T) {
	frame := mp3Frame(16)
	in := append(id3v2([]byte("title=abc")), frame...)
	out, err := PrepareChunk(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, frame) {
		t.Fatalf("ID3 not stripped: % x", out[:4])
	}
}

func TestPrepareChunkStripsMultipleID3(t *testing.T) {
	frame := mp3Frame(8)
	in := append(append(id3v2([]byte("a")), id3v2([]byte("bb"))...), frame...)
	out, err := PrepareChunk(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, frame) {
		t.Fatal("multiple ID3 tags not stripped")
	}
}

func TestPrepareChunkRejectsNonMP3(t *testing.T) {
	for _, in := range [][]byte{{}, {0x1a, 0x45, 0xdf, 0xa3}, {0xFF, 0x00, 0x00}, id3v2([]byte("only"))} {
		_, err := PrepareChunk(in)
		if err == nil {
			t.Fatalf("expected error for % x", in)
		}
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindUpstream {
			t.Fatalf("expected KindUpstream, got %v", err)
		}
	}
}
