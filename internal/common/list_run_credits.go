package common

import (
	"context"
	"fmt"

	"github.com/Pippit-dev/pippit-cli/internal/config"
)

type ListRunCreditsRequest struct {
	Limit     int    `json:"limit,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
	StartDate string `json:"start_date,omitempty"`
	EndDate   string `json:"end_date,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

type RunCreditItem struct {
	RunID       string   `json:"runId"`
	ThreadID    string   `json:"threadId"`
	ProjectID   string   `json:"projectId"`
	UserID      string   `json:"userId"`
	CreatedAt   string   `json:"createdAt"`
	ModelKey    string   `json:"modelKey"`
	Resolution  string   `json:"resolution"`
	Status      string   `json:"status"`
	PreDeducted int64    `json:"preDeducted"`
	Deducted    int64    `json:"deducted"`
	Returned    int64    `json:"returned"`
	HistoryIDs  []string `json:"historyIds"`
}

type ListRunCreditsResult struct {
	Items      []RunCreditItem `json:"items"`
	NextCursor string          `json:"nextCursor"`
	HasMore    bool            `json:"hasMore"`
	LogID      string          `json:"-"`
}

type listRunCreditsResponse struct {
	Ret    string                      `json:"ret"`
	Errmsg string                      `json:"errmsg"`
	LogID  string                      `json:"log_id"`
	Data   *listRunCreditsResponseData `json:"data"`
}

type listRunCreditsResponseData struct {
	Items      []RunCreditItem `json:"items"`
	NextCursor string          `json:"nextCursor"`
	HasMore    bool            `json:"hasMore"`
}

// ListRunCredits queries paginated historical run-level credit consumption for the current space.
func ListRunCredits(ctx context.Context, runner *Runner, req ListRunCreditsRequest) (*ListRunCreditsResult, error) {
	if runner == nil || runner.Client == nil {
		return nil, fmt.Errorf("run_credit_list 运行器客户端缺失")
	}

	var resp listRunCreditsResponse
	if err := runner.Client.SendRequest(ctx, listRunCreditsPath(runner), req, &resp); err != nil {
		return nil, fmt.Errorf("查询历史消耗明细请求失败: %w", err)
	}
	if resp.Ret != "0" {
		if resp.Errmsg == "" {
			resp.Errmsg = "未知错误"
		}
		return nil, NewLogIDError(fmt.Sprintf("查询历史消耗明细返回失败: ret=%s errmsg=%s", resp.Ret, resp.Errmsg), resp.LogID)
	}
	if resp.Data == nil {
		return nil, NewLogIDError("run_credit_list 响应缺少 data", resp.LogID)
	}

	items := resp.Data.Items
	if items == nil {
		items = []RunCreditItem{}
	}
	for i := range items {
		if items[i].HistoryIDs == nil {
			items[i].HistoryIDs = []string{}
		}
	}
	return &ListRunCreditsResult{
		Items:      items,
		NextCursor: resp.Data.NextCursor,
		HasMore:    resp.Data.HasMore,
		LogID:      resp.LogID,
	}, nil
}

func listRunCreditsPath(runner *Runner) string {
	if runner != nil && runner.Config != nil && runner.Config.Paths != nil && runner.Config.Paths.ListRunCredits != "" {
		return runner.Config.Paths.ListRunCredits
	}
	return config.ListRunCreditsPath
}
