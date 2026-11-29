package terms

import (
	"encoding/json"
	"strings"

	"goshell/internal/clictx"
)

// rpcCtxSwitch 切换 k8s 上下文或 AWS profile。
//
// 两者语义不同，界面上必须说清楚：kube 改的是文件，对所有新终端生效；
// AWS 改的是本进程环境变量，只对新开的终端生效。
func (s *Server) rpcCtxSwitch(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}

	switch strings.ToLower(strings.TrimSpace(p.Kind)) {
	case "kube":
		if err := clictx.SwitchKube(p.Name); err != nil {
			return nil, &rpcError{Code: "switch_failed", Message: err.Error()}
		}
	case "aws":
		if err := clictx.SwitchAWS(p.Name); err != nil {
			return nil, &rpcError{Code: "switch_failed", Message: err.Error()}
		}
	default:
		return nil, &rpcError{Code: "bad_params", Message: "kind 只能是 kube 或 aws"}
	}

	return clictx.Read(), nil
}
