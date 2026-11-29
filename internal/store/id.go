package store

import (
	"crypto/rand"
	"encoding/hex"
)

// randomID 生成 12 字节的十六进制标识，用于档案与会话 ID。
func randomID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "id-fallback"
	}
	return hex.EncodeToString(buf)
}
