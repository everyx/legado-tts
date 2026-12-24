package tts

import "errors"

// PrepareChunk 校验一段 MP3 输出：剥离可能存在的 ID3v2 标签，并要求剩余内容以 MPEG 帧同步开头。
func PrepareChunk(b []byte) ([]byte, error) {
	b = stripID3v2(b)
	if len(b) < 2 || b[0] != 0xFF || (b[1]&0xE0) != 0xE0 {
		return nil, &Error{Kind: KindUpstream, Msg: "上游返回的音频不是合法的 MP3 帧", Err: errors.New("missing MPEG frame sync")}
	}
	return b, nil
}

func stripID3v2(b []byte) []byte {
	for len(b) >= 10 && b[0] == 'I' && b[1] == 'D' && b[2] == '3' {
		flags := b[5]
		size := int(b[6]&0x7f)<<21 | int(b[7]&0x7f)<<14 | int(b[8]&0x7f)<<7 | int(b[9]&0x7f)
		total := 10 + size
		if flags&0x10 != 0 {
			total += 10 // footer
		}
		if total > len(b) {
			break
		}
		b = b[total:]
	}
	return b
}
