package common

import (
	"context"
	"fmt"
	"strings"

	"github.com/Pippit-dev/pippit-cli/internal/config"
)

// GetCreditBalanceResult is the JSON output printed by `pippit-tool-cli get-credit-balance`.
type GetCreditBalanceResult struct {
	TotalRemainAmount    int64  `json:"total_remain_amount,string"`
	TeamPoolRemainAmount *int64 `json:"team_pool_remain_amount,string,omitempty"`
	LogID                string `json:"-"`
}

type getCreditBalanceRequest struct {
	Scope string `json:"scope,omitempty"`
}

type getCreditBalanceResponse struct {
	Ret    string                        `json:"ret"`
	Errmsg string                        `json:"errmsg"`
	LogID  string                        `json:"log_id"`
	Data   *getCreditBalanceResponseData `json:"data"`
}

type getCreditBalanceResponseData struct {
	TotalRemainAmount    *int64 `json:"total_remain_amount,string"`
	TeamPoolRemainAmount *int64 `json:"team_pool_remain_amount,string,omitempty"`
}

// GetCreditBalance queries the effective credit balance of the access-key owner.
func GetCreditBalance(ctx context.Context, runner *Runner) (*GetCreditBalanceResult, error) {
	return GetCreditBalanceWithScope(ctx, runner, "")
}

// GetCreditBalanceWithScope queries the effective credit balance for the selected scope ("me" or "team").
func GetCreditBalanceWithScope(ctx context.Context, runner *Runner, rawScope string) (*GetCreditBalanceResult, error) {
	if runner == nil || runner.Client == nil {
		return nil, fmt.Errorf("get_credit_balance 运行器客户端缺失")
	}

	scope := strings.ToLower(strings.TrimSpace(rawScope))
	var reqBody any = struct{}{}
	switch scope {
	case "":
	case "me", "team":
		reqBody = getCreditBalanceRequest{Scope: scope}
	default:
		return nil, fmt.Errorf("--scope 仅支持 me 或 team，收到 %q", rawScope)
	}

	var resp getCreditBalanceResponse
	if err := runner.Client.SendRequest(ctx, getCreditBalancePath(runner), reqBody, &resp); err != nil {
		return nil, fmt.Errorf("获取积分余额请求失败: %w", err)
	}
	if resp.Ret != "0" {
		if resp.Errmsg == "" {
			resp.Errmsg = "未知错误"
		}
		return nil, NewLogIDError(fmt.Sprintf("获取积分余额请求返回失败: ret=%s errmsg=%s", resp.Ret, resp.Errmsg), resp.LogID)
	}
	if resp.Data == nil {
		return nil, NewLogIDError("get_credit_balance 响应缺少 data", resp.LogID)
	}
	if resp.Data.TotalRemainAmount == nil {
		return nil, NewLogIDError("get_credit_balance 响应缺少 data.total_remain_amount", resp.LogID)
	}
	if scope == "team" && resp.Data.TeamPoolRemainAmount == nil {
		return nil, NewLogIDError("当前服务端不支持团队余额查询（响应缺少 data.team_pool_remain_amount）", resp.LogID)
	}

	return &GetCreditBalanceResult{
		TotalRemainAmount:    *resp.Data.TotalRemainAmount,
		TeamPoolRemainAmount: resp.Data.TeamPoolRemainAmount,
		LogID:                resp.LogID,
	}, nil
}

func getCreditBalancePath(runner *Runner) string {
	if runner != nil && runner.Config != nil && runner.Config.Paths != nil && runner.Config.Paths.GetCreditBalance != "" {
		return runner.Config.Paths.GetCreditBalance
	}
	return config.GetCreditBalancePath
}
