package tts

import (
	"testing"

	"github.com/everyx/legado-tts/internal/voiceid"
)

func TestNormalizeParamsDefaults(t *testing.T) {
	p, err := NormalizeParams(RawParams{}, "edge-zh-CN-XiaoxiaoNeural")
	if err != nil {
		t.Fatal(err)
	}
	want := Params{Engine: voiceid.EngineEdge, Voice: "edge-zh-CN-XiaoxiaoNeural", BaseVoice: "zh-CN-XiaoxiaoNeural", Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatMP3}
	if p != want {
		t.Fatalf("got %+v want %+v", p, want)
	}
}

func TestNormalizeParamsSpeedAndRate(t *testing.T) {
	cases := []struct {
		name    string
		raw     RawParams
		wantErr bool
		rate    string
	}{
		{"speed 10", RawParams{Speed: "10"}, false, "+0%"},
		{"speed 15", RawParams{Speed: "15"}, false, "+50%"},
		{"speed 5", RawParams{Speed: "5"}, false, "-50%"},
		{"speed 1 clamps", RawParams{Speed: "1"}, false, "-50%"},
		{"speed 20", RawParams{Speed: "20"}, false, "+100%"},
		{"speed 50 clamps", RawParams{Speed: "50"}, false, "+100%"},
		{"speed float whole", RawParams{Speed: "10.0"}, false, "+0%"},
		{"speed float fraction", RawParams{Speed: "10.5"}, true, ""},
		{"speed zero", RawParams{Speed: "0"}, true, ""},
		{"speed negative", RawParams{Speed: "-5"}, true, ""},
		{"speed too large", RawParams{Speed: "101"}, true, ""},
		{"speed non number", RawParams{Speed: "abc"}, true, ""},
		{"rate unsigned", RawParams{Rate: "30%"}, false, "+30%"},
		{"rate plus encoded as space", RawParams{Rate: " +10%"}, false, "+10%"},
		{"rate negative", RawParams{Rate: "-20%"}, false, "-20%"},
		{"rate clamps high", RawParams{Rate: "+400%"}, false, "+100%"},
		{"rate clamps low", RawParams{Rate: "-100%"}, false, "-50%"},
		{"rate bad", RawParams{Rate: "fast"}, true, ""},
		{"rate and speed conflict", RawParams{Rate: "+10%", Speed: "15"}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := NormalizeParams(c.raw, "edge-zh-CN-YunxiNeural")
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", p)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Rate != c.rate {
				t.Fatalf("rate got %q want %q", p.Rate, c.rate)
			}
		})
	}
}

func TestNormalizeParamsOther(t *testing.T) {
	p, err := NormalizeParams(RawParams{
		Voice:  " edge-zh-CN-XiaoyiNeural ",
		Volume: "-20%",
		Pitch:  "-5hz",
		Format: "mp3-hq",
	}, "edge-zh-CN-XiaoxiaoNeural")
	if err != nil {
		t.Fatal(err)
	}
	if p.Engine != voiceid.EngineEdge || p.Voice != "edge-zh-CN-XiaoyiNeural" || p.BaseVoice != "zh-CN-XiaoyiNeural" || p.Volume != "-20%" || p.Pitch != "-5Hz" || p.Format != "mp3-hq" {
		t.Fatalf("unexpected params %+v", p)
	}
	if _, err := NormalizeParams(RawParams{Pitch: "+10%"}, "edge-zh-CN-YunxiNeural"); err != nil {
		t.Fatalf("pitch percent should be allowed: %v", err)
	}
	if _, err := NormalizeParams(RawParams{Format: "wav"}, "edge-zh-CN-YunxiNeural"); err == nil {
		t.Fatal("wav should be rejected")
	}
	for _, bad := range []string{"zh'><x", "a b", "x", "a/b", "edge-zh-CN-YunxiNeural;drop", "zh-CN-XiaoyiNeural", "EDGE-zh-CN-XiaoyiNeural", "MILI-suqing", "mili-", "edge-"} {
		if _, err := NormalizeParams(RawParams{Voice: bad}, "edge-zh-CN-YunxiNeural"); err == nil {
			t.Fatalf("voice %q should be rejected", bad)
		}
	}
	if p, err := NormalizeParams(RawParams{Voice: "mili-suqing"}, "edge-zh-CN-YunxiNeural"); err != nil || p.Engine != voiceid.EngineMili || p.BaseVoice != "suqing" || p.Voice != "mili-suqing" || p.Format != FormatWAV {
		t.Fatalf("mili voice rejected or wrong params: %+v err=%v", p, err)
	}
	if _, err := NormalizeParams(RawParams{Volume: "loud"}, "edge-zh-CN-YunxiNeural"); err == nil {
		t.Fatal("bad volume accepted")
	}
}

func TestContentType(t *testing.T) {
	if (Params{Format: FormatMP3}).ContentType() != "audio/mpeg" {
		t.Fatal("mp3 content type")
	}
	if (Params{Format: FormatWebM}).ContentType() != "audio/webm" {
		t.Fatal("webm content type")
	}
}

func TestValidateParamsVoiceConsistency(t *testing.T) {
	p, err := NormalizeParams(RawParams{Voice: "edge-zh-CN-YunxiNeural"}, "edge-zh-CN-XiaoxiaoNeural")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateParamsVoice(p); err != nil {
		t.Fatalf("valid params rejected: %v", err)
	}
	bad := p
	bad.BaseVoice = "zh-CN-XiaoyiNeural"
	if err := validateParamsVoice(bad); err == nil {
		t.Fatal("mismatched BaseVoice should fail")
	}
	bad = p
	bad.Engine = voiceid.EngineMili
	if err := validateParamsVoice(bad); err == nil {
		t.Fatal("mismatched Engine should fail")
	}
}
