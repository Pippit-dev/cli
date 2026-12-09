package cmd

import (
	"io"

	"github.com/Pippit-dev/pippit-cli/internal/common"
	"github.com/spf13/cobra"
)

func newGetCreditBalanceCommand(stdout, stderr io.Writer, runner *common.Runner) *cobra.Command {
	var withLogID bool
	var scope string
	cmd := &cobra.Command{
		Use:   "get-credit-balance",
		Short: "Get the effective credit balance",
		Args:  cobra.NoArgs,
		RunE: withErrorLog("get-credit-balance", nil, func(cmd *cobra.Command, _ []string) error {
			result, err := common.GetCreditBalanceWithScope(cmd.Context(), runner, scope)
			if err != nil {
				return err
			}
			if withLogID {
				return common.WriteJSON(stdout, struct {
					TotalRemainAmount    int64  `json:"total_remain_amount,string"`
					TeamPoolRemainAmount *int64 `json:"team_pool_remain_amount,string,omitempty"`
					LogID                string `json:"log_id"`
				}{
					TotalRemainAmount:    result.TotalRemainAmount,
					TeamPoolRemainAmount: result.TeamPoolRemainAmount,
					LogID:                result.LogID,
				})
			}
			return common.WriteJSON(stdout, result)
		}),
	}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.Flags().BoolVar(&withLogID, "with-log-id", false, "include the request log ID in JSON output")
	cmd.Flags().StringVar(&scope, "scope", "", "查询范围：me 个人/当前成员余额（默认），team 全团队总余额与团队池余额（仅团队 owner/admin 可用）")
	return cmd
}
