package terms

import "encoding/json"

// Stream 上跑两种帧，靠首字节区分：
//
//	[KindData][sidLen][sid][原始字节...]   终端输出/输入，不做任何编码
//	[KindJSON][sidLen][sid][JSON 文本...]  控制请求、响应与事件
//
// 终端字节走二进制帧是刻意的：base64 会多 33% 体积，而且在每秒几 MB
// 的输出（cat 大文件、tail -f 日志）时，JSON 编解码本身就成了瓶颈。
const (
	KindData byte = 1
	KindJSON byte = 2

	maxSIDLen = 255
)

func encodeFrame(kind byte, sid string, payload []byte) []byte {
	if len(sid) > maxSIDLen {
		sid = sid[:maxSIDLen]
	}
	out := make([]byte, 2+len(sid)+len(payload))
	out[0] = kind
	out[1] = byte(len(sid))
	copy(out[2:], sid)
	copy(out[2+len(sid):], payload)
	return out
}

func decodeFrame(frame []byte) (kind byte, sid string, payload []byte, ok bool) {
	if len(frame) < 2 {
		return 0, "", nil, false
	}
	kind = frame[0]
	n := int(frame[1])
	if len(frame) < 2+n {
		return 0, "", nil, false
	}
	return kind, string(frame[2 : 2+n]), frame[2+n:], true
}

func encodeJSONFrame(sid string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return encodeFrame(KindJSON, sid, raw), nil
}
