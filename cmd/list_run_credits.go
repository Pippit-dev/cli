package cmd

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Pippit-dev/pippit-cli/internal/common"
	"github.com/spf13/cobra"
)

const (
	runCreditsDefaultLimit      = 20
	runCreditsExportLimit       = 200
	runCreditsMaxLimit          = 200
	runCreditsDefaultWindowDays = 30
	runCreditsMaxWindowDays     = 90
	runCreditsMaxRetries        = 5
	runCreditsMaxRetryAfter     = 30 * time.Second
	runCreditsDateLayout        = "2006-01-02"
	runCreditsPippitScopeMsg    = "口径说明：覆盖小云雀 Agent/画布/CLI 真实生成净消耗；不含充值入账及到期清零。"
)

var (
	runCreditsPageInterval = 75 * time.Millisecond
	runCreditsBaseBackoff  = 500 * time.Millisecond
	runCreditsLocation     = time.FixedZone("CST", 8*3600)
	runCreditsNow          = time.Now
)

var pippitRunCreditCSVHeader = []string{
	"createdAt",
	"runId",
	"threadId",
	"projectId",
	"userId",
	"modelKey",
	"resolution",
	"status",
	"preDeducted",
	"deducted",
	"returned",
	"historyIds",
}

type listRunCreditsOptions struct {
	From   string
	To     string
	Limit  int
	Cursor string
	Scope  string
	All    bool
	Format string
	Out    string
}

type pippitRunCreditSummary struct {
	Count       int64 `json:"count"`
	Pages       int   `json:"pages"`
	PreDeducted int64 `json:"preDeducted"`
	Deducted    int64 `json:"deducted"`
	Returned    int64 `json:"returned"`
}

func (s *pippitRunCreditSummary) add(item common.RunCreditItem) {
	s.Count++
	s.PreDeducted += item.PreDeducted
	s.Deducted += item.Deducted
	s.Returned += item.Returned
}

func newListRunCreditsCommand(stdout, stderr io.Writer, runner *common.Runner) *cobra.Command {
	var opts listRunCreditsOptions
	cmd := &cobra.Command{
		Use:   "list-run-credits",
		Short: "按日期分页查询历史生成任务的积分消耗明细，支持大批量流式导出",
		Args:  cobra.NoArgs,
		RunE: withErrorLog("list-run-credits", nil, func(cmd *cobra.Command, _ []string) error {
			return runListRunCredits(cmd, stdout, stderr, runner, opts)
		}),
	}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.Flags().StringVar(&opts.From, "from", "", "开始日期 YYYY-MM-DD（东八区，默认近 30 天，最大跨度 90 天）")
	cmd.Flags().StringVar(&opts.To, "to", "", "结束日期 YYYY-MM-DD（东八区，含当天）")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "每页条数（1-200；交互默认 20，--all 导出默认 200）")
	cmd.Flags().StringVar(&opts.Cursor, "cursor", "", "翻页游标；--all 导出中断后带此参数可断点续传")
	cmd.Flags().StringVar(&opts.Scope, "scope", "", "查询范围：me 仅本人（默认），team 全团队（仅团队 owner/admin 可用）")
	cmd.Flags().BoolVar(&opts.All, "all", false, "循环翻页导出区间内全部记录（自动每页 200 条、限流退避与断点续传）")
	cmd.Flags().StringVar(&opts.Format, "format", "", "输出格式：table（默认表格，省略 historyIds）、json、jsonl、csv")
	cmd.Flags().StringVar(&opts.Out, "out", "", "流式导出到本地文件路径（支持 csv/jsonl/json；配合 --cursor 续传已存在 csv/jsonl 自动追加）")
	return cmd
}

func runListRunCredits(
	cmd *cobra.Command,
	stdout, stderr io.Writer,
	runner *common.Runner,
	opts listRunCreditsOptions,
) error {
	startCursor := strings.TrimSpace(opts.Cursor)
	fromDate, toDate, err := resolvePippitRunCreditDateWindow(
		strings.TrimSpace(opts.From),
		strings.TrimSpace(opts.To),
		startCursor != "",
		runCreditsNow(),
	)
	if err != nil {
		return err
	}

	scope := strings.ToLower(strings.TrimSpace(opts.Scope))
	if scope != "" && scope != "me" && scope != "team" {
		return fmt.Errorf("--scope 仅支持 me 或 team")
	}

	limit := opts.Limit
	if !cmd.Flags().Changed("limit") {
		if opts.All {
			limit = runCreditsExportLimit
		} else {
			limit = runCreditsDefaultLimit
		}
	}
	if limit < 1 || limit > runCreditsMaxLimit {
		return fmt.Errorf("--limit 必须在 1 到 %d 之间", runCreditsMaxLimit)
	}

	outPath := strings.TrimSpace(opts.Out)
	format, err := resolvePippitRunCreditsFormat(opts.Format, outPath)
	if err != nil {
		return err
	}
	teamID := common.SpaceTeamID(cmd.Context())
	if teamID == "0" {
		teamID = ""
	}
	showUser := scope == "team"

	// Single-page interactive table (default UX).
	if !opts.All && outPath == "" && format == "table" {
		page, err := fetchPippitRunCreditPageWithRetry(cmd.Context(), runner, common.ListRunCreditsRequest{
			Limit:     limit,
			Cursor:    startCursor,
			StartDate: fromDate,
			EndDate:   toDate,
			Scope:     scope,
		}, stderr)
		if err != nil {
			return err
		}
		var summary pippitRunCreditSummary
		summary.Pages = 1
		for _, item := range page.Items {
			summary.add(item)
		}
		if len(page.Items) == 0 {
			fmt.Fprintln(stdout, "该时间范围内无符合条件的积分消耗记录。")
		} else {
			fmt.Fprintln(stdout, pippitRunCreditTableHeader(showUser))
			for _, item := range page.Items {
				fmt.Fprintln(stdout, formatPippitRunCreditTableRow(item, showUser))
			}
		}
		fmt.Fprintln(stdout, formatPippitRunCreditSummaryLine(summary, page.HasMore))
		fmt.Fprintln(stdout, runCreditsPippitScopeMsg)
		if page.HasMore && page.NextCursor != "" {
			fmt.Fprintln(stdout, "下一页: "+buildPippitRunCreditsCommand(fromDate, toDate, scope, teamID, limit, false, "", "", page.NextCursor))
		}
		return nil
	}

	streamToStdout := outPath == ""
	if !streamToStdout {
		if err := validatePippitRunCreditExportTarget(outPath, format, startCursor != ""); err != nil {
			return fmt.Errorf("打开导出文件失败: %w", err)
		}
	}

	var (
		writer     *pippitRunCreditStreamWriter
		closer     io.Closer
		appendMode bool
	)

	var summary pippitRunCreditSummary
	cursor := startCursor
	lastCursor := startCursor
	hasMore := false
	seenCursors := map[string]bool{}
	if cursor != "" {
		seenCursors[cursor] = true
	}

	closeTarget := func(finalHasMore bool, finalCursor string) error {
		var werr, cerr error
		if writer != nil {
			werr = writer.Finish(summary, finalHasMore, finalCursor)
		}
		if closer != nil {
			cerr = closer.Close()
		}
		if werr != nil {
			return werr
		}
		return cerr
	}

	for {
		if summary.Pages > 0 && runCreditsPageInterval > 0 {
			if !sleepContext(cmd.Context(), runCreditsPageInterval) {
				_ = closeTarget(true, lastCursor)
				return pippitRunCreditsResumeError(cmd.Context().Err(), stderr, summary, fromDate, toDate, scope, teamID, limit, opts.All, format, outPath, lastCursor)
			}
		}

		page, err := fetchPippitRunCreditPageWithRetry(cmd.Context(), runner, common.ListRunCreditsRequest{
			Limit:     limit,
			Cursor:    cursor,
			StartDate: fromDate,
			EndDate:   toDate,
			Scope:     scope,
		}, stderr)
		if err != nil {
			if writer != nil {
				_ = closeTarget(true, lastCursor)
			}
			return pippitRunCreditsResumeError(err, stderr, summary, fromDate, toDate, scope, teamID, limit, opts.All, format, outPath, lastCursor)
		}

		// Delay creating or truncating --out until page 1 succeeds so a first-page failure preserves any existing file.
		if writer == nil {
			var dest io.Writer
			if streamToStdout {
				dest = stdout
			} else {
				f, isAppend, openErr := openPippitRunCreditExportFile(outPath, format, startCursor != "")
				if openErr != nil {
					return fmt.Errorf("打开导出文件失败: %w", openErr)
				}
				dest = f
				closer = f
				appendMode = isAppend
			}
			var initErr error
			writer, initErr = newPippitRunCreditStreamWriter(dest, format, showUser, appendMode)
			if initErr != nil {
				if closer != nil {
					_ = closer.Close()
				}
				return initErr
			}
		}

		summary.Pages++
		for _, item := range page.Items {
			if err := writer.WriteItem(item); err != nil {
				_ = closeTarget(true, lastCursor)
				return fmt.Errorf("写入导出记录失败: %w", err)
			}
			summary.add(item)
		}
		if err := writer.Flush(); err != nil {
			_ = closeTarget(true, lastCursor)
			return fmt.Errorf("刷新导出缓冲失败: %w", err)
		}

		hasMore = page.HasMore
		if page.NextCursor != "" {
			lastCursor = page.NextCursor
		}

		if opts.All && stderr != nil && (summary.Pages == 1 || summary.Pages%5 == 0 || !hasMore) {
			fmt.Fprintf(stderr, "已拉取第 %d 页，累计 %d 条（实扣 %d / 预扣 %d / 退还 %d）\n",
				summary.Pages, summary.Count, summary.Deducted, summary.PreDeducted, summary.Returned)
		}

		if !opts.All || !hasMore || page.NextCursor == "" {
			break
		}
		if seenCursors[page.NextCursor] {
			_ = closeTarget(true, lastCursor)
			return fmt.Errorf("服务端返回了重复的分页游标")
		}
		seenCursors[page.NextCursor] = true
		cursor = page.NextCursor
	}

	if err := closeTarget(hasMore, lastCursor); err != nil {
		return fmt.Errorf("完成导出文件失败: %w", err)
	}

	if streamToStdout {
		if stderr != nil {
			fmt.Fprintln(stderr, formatPippitRunCreditSummaryLine(summary, hasMore))
			fmt.Fprintln(stderr, runCreditsPippitScopeMsg)
			if hasMore && lastCursor != "" {
				fmt.Fprintln(stderr, "下一页: "+buildPippitRunCreditsCommand(fromDate, toDate, scope, teamID, limit, opts.All, format, "", lastCursor))
			}
		}
		return nil
	}

	fmt.Fprintf(stdout, "已导出 %d 条到 %s（格式: %s）\n", summary.Count, outPath, format)
	fmt.Fprintln(stdout, formatPippitRunCreditSummaryLine(summary, hasMore))
	fmt.Fprintln(stdout, runCreditsPippitScopeMsg)
	if hasMore && lastCursor != "" {
		nextOut := outPath
		if isNonAppendablePippitRunCreditFormat(format) && outPath != "" {
			nextOut = suggestPippitResumePartOutPath(outPath, format)
		}
		fmt.Fprintln(stdout, "下一页: "+buildPippitRunCreditsCommand(fromDate, toDate, scope, teamID, limit, opts.All, format, nextOut, lastCursor))
	}
	return nil
}

func resolvePippitRunCreditDateWindow(fromDate, toDate string, resuming bool, now time.Time) (string, string, error) {
	if err := validateRunCreditDates(fromDate, toDate); err != nil {
		return "", "", err
	}
	if resuming {
		return fromDate, toDate, nil
	}
	nowLocal := now.In(runCreditsLocation)
	todayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, runCreditsLocation)
	switch {
	case fromDate == "" && toDate == "":
		fromDate = todayStart.AddDate(0, 0, -(runCreditsDefaultWindowDays - 1)).Format(runCreditsDateLayout)
		toDate = todayStart.Format(runCreditsDateLayout)
	case fromDate != "" && toDate == "":
		toDate = todayStart.Format(runCreditsDateLayout)
		if err := validateRunCreditDates(fromDate, toDate); err != nil {
			return "", "", err
		}
	case fromDate == "" && toDate != "":
		parsedEnd, err := time.Parse(runCreditsDateLayout, toDate)
		if err != nil {
			return "", "", fmt.Errorf("--to 必须使用 YYYY-MM-DD 格式")
		}
		fromDate = parsedEnd.AddDate(0, 0, -(runCreditsDefaultWindowDays - 1)).Format(runCreditsDateLayout)
	}
	return fromDate, toDate, nil
}

func validateRunCreditDates(fromDate, toDate string) error {
	var start, end time.Time
	var err error
	if fromDate != "" {
		start, err = time.Parse(runCreditsDateLayout, fromDate)
		if err != nil {
			return fmt.Errorf("--from 必须使用 YYYY-MM-DD 格式")
		}
	}
	if toDate != "" {
		end, err = time.Parse(runCreditsDateLayout, toDate)
		if err != nil {
			return fmt.Errorf("--to 必须使用 YYYY-MM-DD 格式")
		}
	}
	if fromDate != "" && toDate != "" {
		if start.After(end) {
			return fmt.Errorf("--from 不能晚于 --to")
		}
		if end.Sub(start) >= time.Duration(runCreditsMaxWindowDays)*24*time.Hour {
			return fmt.Errorf("日期区间跨度不能超过 %d 天", runCreditsMaxWindowDays)
		}
	}
	return nil
}

func resolvePippitRunCreditsFormat(explicit, outPath string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(explicit))
	if f == "" {
		if outPath != "" {
			switch strings.ToLower(filepath.Ext(outPath)) {
			case ".csv":
				return "csv", nil
			case ".jsonl", ".ndjson":
				return "jsonl", nil
			case ".json":
				return "json", nil
			default:
				return "csv", nil
			}
		}
		return "table", nil
	}
	switch f {
	case "table", "json", "jsonl", "csv":
		return f, nil
	default:
		return "", fmt.Errorf("--format 仅支持 table、json、jsonl 或 csv")
	}
}

func fetchPippitRunCreditPageWithRetry(
	ctx context.Context,
	runner *common.Runner,
	req common.ListRunCreditsRequest,
	stderr io.Writer,
) (*common.ListRunCreditsResult, error) {
	var lastErr error
	for attempt := 0; attempt <= runCreditsMaxRetries; attempt++ {
		page, err := common.ListRunCredits(ctx, runner, req)
		if err == nil {
			return page, nil
		}
		lastErr = err
		retryable, wait := pippitRunCreditRetryDelay(err, attempt)
		if !retryable || attempt == runCreditsMaxRetries {
			return nil, err
		}
		if stderr != nil {
			fmt.Fprintf(stderr, "请求受限或暂时失败，%s 后重试（第 %d/%d 次）: %v\n",
				wait.Round(time.Millisecond), attempt+1, runCreditsMaxRetries, err)
		}
		if !sleepContext(ctx, wait) {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func pippitRunCreditRetryDelay(err error, attempt int) (bool, time.Duration) {
	if errors.Is(err, context.Canceled) {
		return false, 0
	}
	backoff := runCreditsBaseBackoff << min(attempt, 4)
	var statusErr *common.HTTPStatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode == http.StatusTooManyRequests || statusErr.StatusCode >= http.StatusInternalServerError {
			if statusErr.RetryAfter > 0 {
				return true, min(statusErr.RetryAfter, runCreditsMaxRetryAfter)
			}
			return true, backoff
		}
		return false, 0
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) {
		return true, backoff
	}
	return false, 0
}

func pippitRunCreditsResumeError(
	err error,
	stderr io.Writer,
	summary pippitRunCreditSummary,
	fromDate, toDate, scope, teamID string,
	limit int,
	all bool,
	format, outPath, lastCursor string,
) error {
	if summary.Count == 0 || lastCursor == "" {
		return err
	}
	resumeOut := outPath
	extraNote := ""
	if isNonAppendablePippitRunCreditFormat(format) && outPath != "" {
		resumeOut = suggestPippitResumePartOutPath(outPath, format)
		extraNote = fmt.Sprintf("（%s 格式不可覆盖已有文件，已切换新输出文件；如需单文件续传请用 --format jsonl/csv）", format)
	}
	resumeCmd := buildPippitRunCreditsCommand(fromDate, toDate, scope, teamID, limit, all, format, resumeOut, lastCursor)
	if stderr != nil {
		fmt.Fprintf(stderr, "已导出 %d 条；中断续传命令: %s%s\n", summary.Count, resumeCmd, extraNote)
	}
	return fmt.Errorf("%w（已导出 %d 条，可用 %s 续传%s）", err, summary.Count, resumeCmd, extraNote)
}

func buildPippitRunCreditsCommand(
	fromDate, toDate, scope, teamID string,
	limit int,
	all bool,
	format, outPath, cursor string,
) string {
	parts := []string{"pippit-tool-cli list-run-credits"}
	if fromDate != "" {
		parts = append(parts, "--from "+fromDate)
	}
	if toDate != "" {
		parts = append(parts, "--to "+toDate)
	}
	if scope != "" {
		parts = append(parts, "--scope "+scope)
	}
	if teamID != "" {
		parts = append(parts, "--team-id "+teamID)
	}
	if limit > 0 {
		parts = append(parts, "--limit "+strconv.Itoa(limit))
	}
	if all {
		parts = append(parts, "--all")
	}
	if format != "" {
		parts = append(parts, "--format "+format)
	}
	if outPath != "" {
		parts = append(parts, "--out "+outPath)
	}
	if cursor != "" {
		parts = append(parts, "--cursor "+cursor)
	}
	return strings.Join(parts, " ")
}

func isNonAppendablePippitRunCreditFormat(format string) bool {
	return format == "json" || format == "table"
}

func validatePippitRunCreditExportTarget(path, format string, resuming bool) error {
	if resuming && isNonAppendablePippitRunCreditFormat(format) {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			return fmt.Errorf(
				"%s 格式不支持在已有非空文件 %q 上断点追加，已拒绝覆盖以免丢失历史记录；请更换新的 --out 路径（例如 %s）或改用 --format jsonl/csv",
				format, path, suggestPippitResumePartOutPath(path, format),
			)
		}
	}
	return nil
}

func openPippitRunCreditExportFile(path, format string, resuming bool) (*os.File, bool, error) {
	if err := validatePippitRunCreditExportTarget(path, format, resuming); err != nil {
		return nil, false, err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, false, err
		}
	}
	if resuming && (format == "csv" || format == "jsonl") {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
			return f, openErr == nil, openErr
		}
	}
	f, err := os.Create(path)
	return f, false, err
}

func suggestPippitResumePartOutPath(path, format string) string {
	ext := filepath.Ext(path)
	if ext == "" {
		if format == "json" {
			return path + ".part2.json"
		}
		return path + ".part2.txt"
	}
	if format == "json" && !strings.EqualFold(ext, ".json") {
		return path + ".part2.json"
	}
	stem := strings.TrimSuffix(path, ext)
	if idx := strings.LastIndex(stem, ".part"); idx > 0 {
		if n, err := strconv.Atoi(stem[idx+len(".part"):]); err == nil && n >= 1 {
			return fmt.Sprintf("%s.part%d%s", stem[:idx], n+1, ext)
		}
	}
	return stem + ".part2" + ext
}

type pippitRunCreditStreamWriter struct {
	format   string
	showUser bool
	buf      *bufio.Writer
	csv      *csv.Writer
	count    int64
	started  bool
}

func newPippitRunCreditStreamWriter(w io.Writer, format string, showUser, appendMode bool) (*pippitRunCreditStreamWriter, error) {
	bw := bufio.NewWriterSize(w, 64<<10)
	sw := &pippitRunCreditStreamWriter{
		format:   format,
		showUser: showUser,
		buf:      bw,
	}
	switch format {
	case "csv":
		sw.csv = csv.NewWriter(bw)
		if !appendMode {
			if err := sw.csv.Write(pippitRunCreditCSVHeader); err != nil {
				return nil, err
			}
		}
	case "json":
		if _, err := bw.WriteString(`{"items":[`); err != nil {
			return nil, err
		}
		sw.started = true
	case "jsonl":
	case "table":
		if _, err := fmt.Fprintln(bw, pippitRunCreditTableHeader(showUser)); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("不支持的输出格式: %s", format)
	}
	return sw, nil
}

func (w *pippitRunCreditStreamWriter) WriteItem(item common.RunCreditItem) error {
	switch w.format {
	case "csv":
		if err := w.csv.Write(pippitRunCreditCSVRow(item)); err != nil {
			return err
		}
	case "jsonl":
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := w.buf.Write(raw); err != nil {
			return err
		}
		if err := w.buf.WriteByte('\n'); err != nil {
			return err
		}
	case "json":
		if w.count > 0 {
			if err := w.buf.WriteByte(','); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := w.buf.Write(raw); err != nil {
			return err
		}
	case "table":
		if _, err := fmt.Fprintln(w.buf, formatPippitRunCreditTableRow(item, w.showUser)); err != nil {
			return err
		}
	}
	w.count++
	return nil
}

func (w *pippitRunCreditStreamWriter) Flush() error {
	if w.csv != nil {
		w.csv.Flush()
		if err := w.csv.Error(); err != nil {
			return err
		}
	}
	return w.buf.Flush()
}

func (w *pippitRunCreditStreamWriter) Finish(summary pippitRunCreditSummary, hasMore bool, nextCursor string) error {
	if w.format == "json" && w.started {
		tail, err := json.Marshal(struct {
			NextCursor string                 `json:"nextCursor"`
			HasMore    bool                   `json:"hasMore"`
			Summary    pippitRunCreditSummary `json:"summary"`
		}{
			NextCursor: nextCursor,
			HasMore:    hasMore,
			Summary:    summary,
		})
		if err != nil {
			return err
		}
		if _, err := w.buf.WriteString("]," + string(tail[1:]) + "\n"); err != nil {
			return err
		}
		w.started = false
	}
	return w.Flush()
}

func pippitRunCreditCSVRow(item common.RunCreditItem) []string {
	return []string{
		item.CreatedAt,
		item.RunID,
		item.ThreadID,
		item.ProjectID,
		item.UserID,
		item.ModelKey,
		item.Resolution,
		item.Status,
		strconv.FormatInt(item.PreDeducted, 10),
		strconv.FormatInt(item.Deducted, 10),
		strconv.FormatInt(item.Returned, 10),
		strings.Join(item.HistoryIDs, ";"),
	}
}

func pippitRunCreditTableHeader(showUser bool) string {
	cols := padDisplay("时间", 21) +
		padDisplay("runId", 38) +
		padDisplay("项目", 16)
	if showUser {
		cols += padDisplay("用户", 18)
	}
	return cols +
		padDisplay("模型", 22) +
		padDisplay("分辨率", 9) +
		padDisplay("状态", 17) +
		padDisplay("实扣", 7) +
		padDisplay("预扣", 7) +
		"退还"
}

func formatPippitRunCreditTableRow(item common.RunCreditItem, showUser bool) string {
	cols := padDisplay(formatPippitShortTime(item.CreatedAt), 21) +
		padDisplay(dashIfEmpty(item.RunID), 38) +
		padDisplay(dashIfEmpty(item.ProjectID), 16)
	if showUser {
		cols += padDisplay(dashIfEmpty(item.UserID), 18)
	}
	return cols +
		padDisplay(dashIfEmpty(item.ModelKey), 22) +
		padDisplay(dashIfEmpty(item.Resolution), 9) +
		padDisplay(dashIfEmpty(item.Status), 17) +
		padDisplay(strconv.FormatInt(item.Deducted, 10), 7) +
		padDisplay(strconv.FormatInt(item.PreDeducted, 10), 7) +
		strconv.FormatInt(item.Returned, 10)
}

func formatPippitRunCreditSummaryLine(summary pippitRunCreditSummary, hasMore bool) string {
	moreNote := ""
	if hasMore {
		moreNote = "（仍有更多，可用 --cursor 翻页或 --all 导出）"
	}
	return fmt.Sprintf("合计 %d 条：实扣 %d 积分，预扣 %d 积分，退还 %d 积分%s",
		summary.Count, summary.Deducted, summary.PreDeducted, summary.Returned, moreNote)
}

func formatPippitShortTime(rfc3339 string) string {
	if t, err := time.Parse(time.RFC3339, rfc3339); err == nil {
		return t.Format("2006-01-02 15:04:05")
	}
	return dashIfEmpty(rfc3339)
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func padDisplay(s string, width int) string {
	w := 0
	for _, r := range s {
		if utf8.RuneLen(r) > 1 {
			w += 2
		} else {
			w++
		}
	}
	if w >= width {
		return s + " "
	}
	return s + strings.Repeat(" ", width-w)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
