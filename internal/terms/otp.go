package terms

import (
	"encoding/json"
	"time"

	"goshell/internal/otp"
)

// rpcOtpList 返回所有条目的当前验证码。
//
// 算码放在后端：前端只管显示倒计时，避免两边各自算、时钟漂移后对不上。
func (s *Server) rpcOtpList(json.RawMessage) (any, *rpcError) {
	if s.otp == nil {
		return []otp.Item{}, nil
	}
	return s.otp.Items(time.Now()), nil
}

// rpcOtpAdd 新增条目：可以贴 otpauth:// 链接，也可以手填 Base32 密钥。
func (s *Server) rpcOtpAdd(raw json.RawMessage) (any, *rpcError) {
	if s.otp == nil {
		return nil, &rpcError{Code: "unavailable", Message: "验证器数据不可用"}
	}
	var p struct {
		URI       string `json:"uri"`
		Issuer    string `json:"issuer"`
		Account   string `json:"account"`
		Secret    string `json:"secret"`
		Algorithm string `json:"algorithm"`
		Digits    int    `json:"digits"`
		Period    int    `json:"period"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}

	item, err := s.otp.Add(otp.Entry{
		Issuer:    p.Issuer,
		Account:   p.Account,
		Secret:    p.Secret,
		Algorithm: p.Algorithm,
		Digits:    p.Digits,
		Period:    p.Period,
	}, p.URI)
	if err != nil {
		return nil, &rpcError{Code: "add_failed", Message: err.Error()}
	}
	return item, nil
}

func (s *Server) rpcOtpDelete(raw json.RawMessage) (any, *rpcError) {
	if s.otp == nil {
		return nil, &rpcError{Code: "unavailable", Message: "验证器数据不可用"}
	}
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.otp.Delete(p.ID); err != nil {
		return nil, &rpcError{Code: "delete_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}
