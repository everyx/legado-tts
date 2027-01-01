package tts

import (
	"encoding/binary"
	"errors"
)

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

// PrepareWAV 严格校验 mili 引擎返回的 canonical WAV：
// 固定 44 字节头、PCM、单声道、24kHz、16-bit，data 长度必须等于剩余字节数且为偶数；
// 返回 PCM 数据区（不含头）。不接受额外 chunk，这是与 mili-ffi 的固定契约。
func PrepareWAV(b []byte) ([]byte, error) {
	if len(b) < 44 {
		return nil, errBadWAV("WAV 头长度不足")
	}
	if string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" || string(b[12:16]) != "fmt " || string(b[36:40]) != "data" {
		return nil, errBadWAV("WAV RIFF/WAVE/fmt/data 标识不正确")
	}
	if binary.LittleEndian.Uint32(b[4:8]) != uint32(len(b)-8) {
		return nil, errBadWAV("WAV RIFF 长度与实际内容不符")
	}
	if binary.LittleEndian.Uint32(b[16:20]) != 16 ||
		binary.LittleEndian.Uint16(b[20:22]) != 1 ||
		binary.LittleEndian.Uint16(b[22:24]) != 1 ||
		binary.LittleEndian.Uint32(b[24:28]) != 24000 ||
		binary.LittleEndian.Uint32(b[28:32]) != 48000 ||
		binary.LittleEndian.Uint16(b[32:34]) != 2 ||
		binary.LittleEndian.Uint16(b[34:36]) != 16 {
		return nil, errBadWAV("WAV 音频格式必须为 24kHz mono PCM16")
	}
	dataLen := binary.LittleEndian.Uint32(b[40:44])
	if int(dataLen) != len(b)-44 || dataLen == 0 || dataLen%2 != 0 {
		return nil, errBadWAV("WAV data 长度不合法")
	}
	return b[44:], nil
}

func errBadWAV(msg string) error {
	return &Error{Kind: KindUpstream, Msg: msg}
}

// wavHeader 生成与 PrepareWAV 契约一致的 44 字节头。
func wavHeader(dataLen int) ([]byte, error) {
	if dataLen <= 0 || dataLen%2 != 0 || dataLen > int(^uint32(0))-36 {
		return nil, errBadWAV("WAV data 长度不合法")
	}
	h := make([]byte, 44)
	copy(h[0:4], "RIFF")
	binary.LittleEndian.PutUint32(h[4:8], uint32(36+dataLen))
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)
	binary.LittleEndian.PutUint16(h[20:22], 1)
	binary.LittleEndian.PutUint16(h[22:24], 1)
	binary.LittleEndian.PutUint32(h[24:28], 24000)
	binary.LittleEndian.PutUint32(h[28:32], 48000)
	binary.LittleEndian.PutUint16(h[32:34], 2)
	binary.LittleEndian.PutUint16(h[34:36], 16)
	copy(h[36:40], "data")
	binary.LittleEndian.PutUint32(h[40:44], uint32(dataLen))
	return h, nil
}

func prepareChunkForFormat(format string, data []byte) ([]byte, error) {
	switch format {
	case FormatMP3, FormatMP3HQ:
		return PrepareChunk(data)
	case FormatWAV:
		if _, err := PrepareWAV(data); err != nil {
			return nil, err
		}
		return data, nil
	default:
		return data, nil
	}
}
