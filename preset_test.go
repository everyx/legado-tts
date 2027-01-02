package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func decodePresetOutput(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, b)
	}
	return got
}

func TestBuildLegadoPreset(t *testing.T) {
	p, err := buildLegadoPreset("https://tts.example.com", "", []string{"edge-zh-CN-YunxiNeural", "mili-suqing"}, "mili-suqing")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "legado-tts（长按设置）" {
		t.Fatalf("name=%q", p.Name)
	}
	if !strings.HasPrefix(p.URL, `https://tts.example.com/tts,{"method":"POST","body":`) {
		t.Fatalf("url=%q", p.URL)
	}
	if !strings.Contains(p.URL, `"voice":"{{source.getLoginInfoMap().get('音色')}}"`) {
		t.Fatalf("url=%q", p.URL)
	}
	if !strings.Contains(p.Header, `source.getLoginInfoMap().get('Token')`) || !strings.Contains(p.Header, "Authorization") {
		t.Fatalf("header=%q", p.Header)
	}
	if len(p.LoginUI) != 2 {
		t.Fatalf("loginUi=%+v", p.LoginUI)
	}
	sel := p.LoginUI[0]
	if sel.Name != "音色" || sel.Type != "select" || sel.Default != "mili-suqing" || sel.Action != "syncVoiceVar()" {
		t.Fatalf("select=%+v", sel)
	}
	if len(sel.Chars) != 2 || sel.Chars[0] != "edge-zh-CN-YunxiNeural" || sel.Chars[1] != "mili-suqing" {
		t.Fatalf("chars=%v", sel.Chars)
	}
	if p.LoginUI[1].Name != "Token" || p.LoginUI[1].Type != "password" || p.LoginUI[1].Default != "" {
		t.Fatalf("token field=%+v", p.LoginUI[1])
	}
	if !strings.Contains(p.LoginURL, "putVariable") || !strings.Contains(p.LoginURL, "function login()") {
		t.Fatalf("loginUrl=%q", p.LoginURL)
	}
}

func TestBuildLegadoPresetTokenDefault(t *testing.T) {
	p, err := buildLegadoPreset("https://tts.example.com", "tok", []string{"mili-suqing"}, "mili-suqing")
	if err != nil {
		t.Fatal(err)
	}
	if p.LoginUI[1].Default != "tok" {
		t.Fatalf("token default=%q", p.LoginUI[1].Default)
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://tts.example.com", "https://tts.example.com/tts", false},
		{"https://tts.example.com/", "https://tts.example.com/tts", false},
		{"https://tts.example.com/tts", "https://tts.example.com/tts", false},
		{"https://tts.example.com/tts/", "https://tts.example.com/tts", false},
		{"https://tts.example.com/TTS/", "https://tts.example.com/tts", false},
		{"https://tts.example.com/api/", "https://tts.example.com/api/tts", false},
		{"https://tts.example.com/a%2Fb", "https://tts.example.com/a%2Fb/tts", false},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/tts", false},
		{"", "", true},
		{"ftp://tts.example.com", "", true},
		{"tts.example.com", "", true},
		{"https://tts.example.com/?a=1", "", true},
		{"https://tts.example.com?", "", true},
		{"https://tts.example.com/#x", "", true},
		{"https://tts.example.com/a,b", "", true},
		{"https://tts.example.com:99999", "", true},
		{"https://user@tts.example.com", "", true},
		{"https://tts.example.com/@js:evil", "", true},
		{"https://tts.example.com/%40js:evil", "", true},
		{"https://tts.example.com/%3Cjs%3Eevil", "", true},
	}
	for _, c := range cases {
		got, err := normalizeBaseURL(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("normalizeBaseURL(%q) err=%v wantErr=%v", c.in, err, c.wantErr)
		}
		if !c.wantErr && got != c.want {
			t.Fatalf("normalizeBaseURL(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestParsePresetVoices(t *testing.T) {
	voices, err := parsePresetVoices("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(voices) != 5 || voices[0] != "edge-zh-CN-XiaoxiaoNeural" || voices[1] != "edge-zh-CN-YunxiNeural" || voices[2] != "mili-suqing" || voices[3] != "mili-linxi" || voices[4] != "mili-luchuan" {
		t.Fatalf("default voices=%v", voices)
	}
	if _, err := parsePresetVoices("", "zh-CN-XiaoyiNeural"); err == nil {
		t.Fatal("unprefixed selected voice should fail")
	}

	voices, err = parsePresetVoices(" edge-a-voice,edge-a-voice,mili-b-voice ", "edge-c-voice")
	if err != nil {
		t.Fatal(err)
	}
	if len(voices) != 3 || voices[0] != "edge-c-voice" || voices[1] != "edge-a-voice" || voices[2] != "mili-b-voice" {
		t.Fatalf("voices=%v", voices)
	}

	for _, raw := range []string{"edge-a-voice,,edge-b-voice", "bad voice", "edge-a", "zh-CN-XiaoyiNeural"} {
		if _, err := parsePresetVoices(raw, ""); err == nil {
			t.Fatalf("parsePresetVoices(%q) should fail", raw)
		}
	}
}

func TestRunPresetStdout(t *testing.T) {
	var buf bytes.Buffer
	if err := runPreset([]string{"--base-url", "https://tts.example.com/", "--voices", "edge-zh-CN-YunxiNeural,mili-suqing", "--voice", "mili-suqing"}, &buf); err != nil {
		t.Fatal(err)
	}
	got := decodePresetOutput(t, buf.Bytes())
	if len(got) != 5 {
		t.Fatalf("expected name/url/header/loginUi/loginUrl, got %v", got)
	}
	for _, key := range []string{"name", "url", "header", "loginUi", "loginUrl"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("missing %s in %v", key, got)
		}
	}
	if !strings.HasPrefix(got["url"].(string), `https://tts.example.com/tts,{"method":"POST","body":`) {
		t.Fatalf("url=%v", got["url"])
	}
	ui := got["loginUi"].([]any)
	if len(ui) != 2 {
		t.Fatalf("loginUi=%v", ui)
	}
	sel := ui[0].(map[string]any)
	if sel["default"] != "mili-suqing" || sel["action"] != "syncVoiceVar()" {
		t.Fatalf("select=%v", sel)
	}
	tok := ui[1].(map[string]any)
	if _, ok := tok["default"]; ok {
		t.Fatalf("token default should be omitted when empty: %v", tok)
	}
}

func TestRunPresetTokenEnvAndOverride(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "env-token")
	var buf bytes.Buffer
	if err := runPreset([]string{"--base-url", "https://tts.example.com"}, &buf); err != nil {
		t.Fatal(err)
	}
	got := decodePresetOutput(t, buf.Bytes())
	tok := got["loginUi"].([]any)[1].(map[string]any)
	if tok["default"] != "env-token" {
		t.Fatalf("token field=%v", tok)
	}

	buf.Reset()
	if err := runPreset([]string{"--base-url", "https://tts.example.com", "--token", "flag-token"}, &buf); err != nil {
		t.Fatal(err)
	}
	got = decodePresetOutput(t, buf.Bytes())
	tok = got["loginUi"].([]any)[1].(map[string]any)
	if tok["default"] != "flag-token" {
		t.Fatalf("token field=%v", tok)
	}

	buf.Reset()
	if err := runPreset([]string{"--base-url", "https://tts.example.com", "--token="}, &buf); err != nil {
		t.Fatal(err)
	}
	got = decodePresetOutput(t, buf.Bytes())
	tok = got["loginUi"].([]any)[1].(map[string]any)
	if _, ok := tok["default"]; ok {
		t.Fatalf("explicit empty --token should omit default, got %v", tok)
	}
}

func TestRunPresetOutputFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "preset.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := runPreset([]string{"--base-url", "https://tts.example.com", "--output", path}, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("stdout should be empty when --output is used, got %q", buf.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := decodePresetOutput(t, data)
	if got["name"] != "legado-tts（长按设置）" {
		t.Fatalf("name=%v", got["name"])
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode=%o want 600", info.Mode().Perm())
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "preset.json" {
		t.Fatalf("unexpected leftover temp files: %v", entries)
	}
}

func TestRunPresetOutputRejectsSymlinkAndDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	var buf bytes.Buffer
	if err := runPreset([]string{"--base-url", "https://tts.example.com", "-o", link}, &buf); err == nil {
		t.Fatal("symlink output should fail")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old" {
		t.Fatalf("symlink target changed: %q err=%v", data, err)
	}
	if err := runPreset([]string{"--base-url", "https://tts.example.com", "-o", dir}, &buf); err == nil {
		t.Fatal("directory output should fail")
	}
}

func TestRunPresetFlagConflictsAndEmptyValues(t *testing.T) {
	cases := [][]string{
		{"--base-url", "https://tts.example.com", "-o", "/tmp/a.json", "--output", "/tmp/b.json"},
		{"--base-url", "https://tts.example.com", "--output="},
		{"--base-url", "https://tts.example.com", "--voices="},
		{"--base-url", "https://tts.example.com", "--base-url="},
	}
	for _, args := range cases {
		var buf bytes.Buffer
		if err := runPreset(args, &buf); err == nil {
			t.Fatalf("args %v should fail", args)
		}
	}
}

func TestRunPresetRejectsInvalidInput(t *testing.T) {
	cases := [][]string{
		{"--base-url", "ftp://tts.example.com"},
		{"--base-url", "https://tts.example.com/", "extra"},
		{"--base-url", "https://tts.example.com", "--token", "a\nb"},
		{"--base-url", "https://tts.example.com", "--token", "a\rb"},
		{"--base-url", "https://tts.example.com", "--token", "a\x00b"},
		{"--base-url", "https://tts.example.com", "--voices", "bad voice"},
		{"--base-url", "https://tts.example.com", "--voices", "zh-CN-XiaoyiNeural"},
		{"--base-url", "https://tts.example.com", "--voice", "zh-CN-XiaoyiNeural"},
		{"--base-url", "https://tts.example.com", "--picker"},
	}
	for _, args := range cases {
		var buf bytes.Buffer
		if err := runPreset(args, &buf); err == nil {
			t.Fatalf("args %v should fail", args)
		}
	}
}
