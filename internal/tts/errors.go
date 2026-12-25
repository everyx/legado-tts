package tts

// Kind 是错误到 HTTP 语义的映射类别。
type Kind int

const (
	KindBadRequest       Kind = iota // 400 参数/音色/文本问题
	KindVoiceUnavailable             // 502 上游未返回音频
	KindForbidden                    // 502 上游握手 403（时钟/令牌）
	KindRateLimited                  // 502 上游握手 429
	KindTimeout                      // 504 单段合成超时
	KindBusy                         // 503 等并发名额超时
	KindUpstream                     // 502 其它上游错误
	KindCanceled                     // 请求被调用方取消，客户端已断开
)

// Error 是合成流程对外返回的统一错误类型。
type Error struct {
	Kind Kind
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "tts error"
}

func (e *Error) Unwrap() error { return e.Err }

func errBad(msg string) *Error { return &Error{Kind: KindBadRequest, Msg: msg} }

func (k Kind) String() string {
	switch k {
	case KindBadRequest:
		return "bad_request"
	case KindVoiceUnavailable:
		return "voice_unavailable"
	case KindForbidden:
		return "forbidden"
	case KindRateLimited:
		return "rate_limited"
	case KindTimeout:
		return "timeout"
	case KindBusy:
		return "busy"
	case KindUpstream:
		return "upstream"
	case KindCanceled:
		return "canceled"
	default:
		return "unknown"
	}
}
