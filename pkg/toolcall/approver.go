package toolcall

import "context"

// PolicyApprover approves tools based on their risk level.
type PolicyApprover struct {
	// AllowConfirm 决定 RiskConfirm 工具是否放行。
	AllowConfirm bool
	// AllowDangerous 决定 RiskDangerous 工具是否放行。
	AllowDangerous bool
}

// Approve 按风险等级静态放行：RiskSafe 总是允许，其余等级依据布尔配置决定，未知等级一律拒绝。
func (p PolicyApprover) Approve(_ context.Context, req ApprovalRequest) (bool, error) {
	switch req.Risk {
	case RiskSafe:
		return true, nil
	case RiskConfirm:
		return p.AllowConfirm, nil
	case RiskDangerous:
		return p.AllowDangerous, nil
	default:
		return false, nil
	}
}
