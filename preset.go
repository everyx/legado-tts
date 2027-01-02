package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/everyx/legado-tts/internal/voiceid"
)

type legadoPreset struct {
	Name     string               `json:"name"`
	URL      string               `json:"url"`
	Header   string               `json:"header"`
	LoginUI  []legadoLoginUIField `json:"loginUi"`
	LoginURL string               `json:"loginUrl"`
}

type legadoLoginUIField struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Action  string   `json:"action,omitempty"`
	Chars   []string `json:"chars,omitempty"`
	Default string   `json:"default,omitempty"`
}

var defaultPresetVoices = []string{
	voiceid.Edge("zh-CN-XiaoxiaoNeural"),
	voiceid.Edge("zh-CN-YunxiNeural"),
	voiceid.Mili("suqing"),
	voiceid.Mili("linxi"),
	voiceid.Mili("luchuan"),
}

// runPreset generates an importable legado HttpTTS preset whose loginUi exposes the
// voice dropdown and token field on long-press/selection.
func runPreset(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("preset", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var baseURL string
	var token string
	var voice string
	var voicesRaw string
	var output string
	fs.StringVar(&baseURL, "base-url", "http://localhost:8080", "服务根地址（如 https://tts.example.com）")
	fs.StringVar(&token, "token", "", "可选鉴权 token；默认读取环境变量 AUTH_TOKEN；为空时 Token 输入框不预填")
	fs.StringVar(&voice, "voice", "", "默认选中的音色；为空时取 --voices 第一项；不在 --voices 中会自动补入首位")
	fs.StringVar(&voicesRaw, "voices", "", "逗号分隔的长按音色下拉选项（默认 "+strings.Join(defaultPresetVoices, ",")+"）")
	fs.StringVar(&output, "output", "", "写入文件（权限 0600）；不传则写标准输出")
	fs.StringVar(&output, "o", "", "同 --output")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "用法：legado-tts preset [--base-url URL] [--token TOKEN] [--voice VOICE] [--voices VOICES] [--output FILE|-o FILE]\n\n生成 legado 可导入的 HttpTTS JSON 预设：长按/选中引擎弹出音色下拉与 Token 输入，url 引用所选音色，header 动态携带 Token。\n例：AUTH_TOKEN=... legado-tts preset --base-url https://tts.example.com --voice mili-suqing -o preset.json\n    legado-tts preset --base-url https://tts.example.com --voices edge-zh-CN-YunxiNeural,mili-suqing -o preset.json\n\n选项：\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数：%v", fs.Args())
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["o"] && visited["output"] {
		return errors.New("-o 与 --output 不能同时使用")
	}
	if (visited["o"] || visited["output"]) && output == "" {
		return errors.New("output 不能为空")
	}
	if visited["voices"] && strings.TrimSpace(voicesRaw) == "" {
		return errors.New("--voices 不能为空")
	}
	if !visited["token"] {
		token = os.Getenv("AUTH_TOKEN")
	}
	for _, r := range token {
		if r < 0x20 || r == 0x7f {
			return errors.New("token 不能包含控制字符")
		}
	}
	voice = strings.TrimSpace(voice)
	selectedVoice := ""
	if voice != "" {
		id, err := voiceid.Parse(voice)
		if err != nil {
			return fmt.Errorf("--voice 不合法：%w", err)
		}
		selectedVoice = id.String()
	}
	voices, err := parsePresetVoices(voicesRaw, selectedVoice)
	if err != nil {
		return err
	}
	defaultVoice := selectedVoice
	if defaultVoice == "" {
		defaultVoice = voices[0]
	}
	preset, err := buildLegadoPreset(baseURL, token, voices, defaultVoice)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(preset); err != nil {
		return fmt.Errorf("编码预设失败: %w", err)
	}
	if output == "" {
		_, err = stdout.Write(buf.Bytes())
		return err
	}
	return writePresetFile(output, buf.Bytes())
}

func writePresetFile(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("输出文件不能是符号链接：%s", path)
		}
		if info.IsDir() {
			return fmt.Errorf("输出路径是目录：%s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("检查输出路径失败: %w", err)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置临时文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入预设文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭预设文件失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换预设文件失败: %w", err)
	}
	cleanup = false
	return nil
}

func parsePresetVoices(raw, selected string) ([]string, error) {
	if selected != "" {
		id, err := voiceid.Parse(selected)
		if err != nil {
			return nil, fmt.Errorf("音色不合法：%q（%w）", selected, err)
		}
		selected = id.String()
	}
	var voices []string
	if strings.TrimSpace(raw) == "" {
		voices = append(voices, defaultPresetVoices...)
	} else {
		for _, part := range strings.Split(raw, ",") {
			v := strings.TrimSpace(part)
			if v == "" {
				return nil, fmt.Errorf("--voices 包含空项：%q", raw)
			}
			id, err := voiceid.Parse(v)
			if err != nil {
				return nil, fmt.Errorf("音色不合法：%q（%w）", v, err)
			}
			voices = append(voices, id.String())
		}
	}
	if selected != "" {
		found := false
		for _, v := range voices {
			if v == selected {
				found = true
				break
			}
		}
		if !found {
			voices = append([]string{selected}, voices...)
		}
	}
	seen := make(map[string]bool, len(voices))
	out := make([]string, 0, len(voices))
	for _, v := range voices {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, errors.New("--voices 不能为空")
	}
	return out, nil
}

func buildLegadoPreset(baseURL, token string, voices []string, defaultVoice string) (legadoPreset, error) {
	endpoint, err := normalizeBaseURL(baseURL)
	if err != nil {
		return legadoPreset{}, err
	}
	body := `{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}},"stream":1,"voice":"{{source.getLoginInfoMap().get('音色')}}"}`
	rule := endpoint + `,{"method":"POST","body":` + body + `}`
	loginUI := []legadoLoginUIField{
		{
			Name:    "音色",
			Type:    "select",
			Action:  "syncVoiceVar()",
			Chars:   voices,
			Default: defaultVoice,
		},
		{
			Name: "Token",
			Type: "password",
		},
	}
	if token != "" {
		loginUI[1].Default = token
	}
	return legadoPreset{
		Name:    "legado-tts（长按设置）",
		URL:     rule,
		Header:  `@js:var t = String(source.getLoginInfoMap().get('Token') || '').trim(); JSON.stringify(t ? { Authorization: 'Bearer ' + t } : {});`,
		LoginUI: loginUI,
		LoginURL: `function syncVoiceVar() {
  var v = (typeof result !== 'undefined' && result) ? result['音色'] : null;
  if (!v) { v = source.getLoginInfoMap().get('音色'); }
  source.putVariable(v ? String(v) : '');
}
function login() { syncVoiceVar(); }`,
	}, nil
}

func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("base-url 不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("base-url 不合法：%q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("base-url 必须以 http:// 或 https:// 开头：%q", raw)
	}
	if u.Opaque != "" || u.Host == "" {
		return "", fmt.Errorf("base-url 缺少主机名：%q", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("base-url 不能包含用户名或密码：%q", raw)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("base-url 不能包含查询参数或片段：%q", raw)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("base-url 端口不合法：%q", raw)
		}
	}
	escaped := u.EscapedPath()
	escaped = strings.TrimRight(escaped, "/")
	if len(escaped) >= 4 && strings.EqualFold(escaped[len(escaped)-4:], "/tts") {
		escaped = escaped[:len(escaped)-4]
	}
	endpoint := scheme + "://" + u.Host + escaped + "/tts"
	if strings.Contains(endpoint, ",") {
		return "", fmt.Errorf("base-url 不能包含逗号：%q", raw)
	}
	decoded, _ := url.PathUnescape(endpoint)
	for _, candidate := range []string{endpoint, decoded} {
		lower := strings.ToLower(candidate)
		if strings.Contains(lower, "@js:") || strings.Contains(lower, "<js>") {
			return "", fmt.Errorf("base-url 不能包含 legado JS 规则标记：%q", raw)
		}
	}
	return endpoint, nil
}
