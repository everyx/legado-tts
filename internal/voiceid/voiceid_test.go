package voiceid

import "testing"

func TestParseValid(t *testing.T) {
	cases := []struct {
		raw    string
		engine Engine
		base   string
		want   string
	}{
		{"edge-zh-CN-XiaoyiNeural", EngineEdge, "zh-CN-XiaoyiNeural", "edge-zh-CN-XiaoyiNeural"},
		{"edge-zh-CN-XiaoxiaoNeural", EngineEdge, "zh-CN-XiaoxiaoNeural", "edge-zh-CN-XiaoxiaoNeural"},
		{"mili-suqing", EngineMili, "suqing", "mili-suqing"},
		{"  edge-zh-CN-YunxiNeural  ", EngineEdge, "zh-CN-YunxiNeural", "edge-zh-CN-YunxiNeural"},
	}
	for _, c := range cases {
		id, err := Parse(c.raw)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.raw, err)
		}
		if id.Engine != c.engine || id.Base != c.base || id.String() != c.want {
			t.Fatalf("Parse(%q)=%+v want engine=%s base=%s canonical=%s", c.raw, id, c.engine, c.base, c.want)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	for _, raw := range []string{
		"",
		"zh-CN-XiaoyiNeural", // no prefix: breaking change, no legacy compatibility
		"MILI-suqing",
		"EDGE-zh-CN-XiaoyiNeural",
		"mili-",
		"edge-",
		"edge-a",
		"edge-zh-CN:XiaoyiNeural",
		"edge-zh CN",
		"edge-edge-zh-CN-XiaoyiNeural",
		"edge-mili-suqing",
		"mili-mili-suqing",
		"edge-zh-CN-XiaoyiNeural-012345678901234567890123456789012345678901234567890123456789",
	} {
		if _, err := Parse(raw); err == nil {
			t.Fatalf("Parse(%q) should fail", raw)
		}
	}
}
