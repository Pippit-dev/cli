package cmd

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestListRunCreditsInteractiveTableAndTeamHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/biz/v1/skill/run_credit_list" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("X-Team-Id") != "8888" {
			t.Fatalf("X-Team-Id = %q, want 8888", r.Header.Get("X-Team-Id"))
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if req["start_date"] != "2026-12-01" || req["end_date"] != "2026-12-01" || req["scope"] != "team" {
			t.Fatalf("unexpected body: %#v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ret":"0","data":{"items":[{"runId":"skill_abc","threadId":"th_1","projectId":"","userId":"347163","createdAt":"2026-12-01T17:45:51+08:00","modelKey":"Seedance_2.5","resolution":"720p","status":"deducted","preDeducted":0,"deducted":72,"returned":0,"historyIds":["7714290366459532568"]}],"nextCursor":"cur-next","hasMore":true}}`))
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	root := newTestRootCommand(t, &stdout, &stderr, server.URL)
	root.SetArgs([]string{"list-run-credits", "--from", "2026-12-01", "--to", "2026-12-01", "--scope", "team", "--team-id", "8888"})

	if err := root.Execute(); err != nil {
		t.Fatalf("Execute() error = %v, stderr = %s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "skill_abc") || !strings.Contains(out, "347163") || !strings.Contains(out, "72") {
		t.Fatalf("missing expected table fields: %s", out)
	}
	if strings.Contains(out, "7714290366459532568") {
		t.Fatalf("compact table must omit historyIds: %s", out)
	}
	if !strings.Contains(out, "--cursor cur-next") {
		t.Fatalf("expected next cursor command: %s", out)
	}
}

func TestListRunCreditsAllCSVWith429RetryAndResumeAppend(t *testing.T) {
	origInterval, origBackoff := runCreditsPageInterval, runCreditsBaseBackoff
	runCreditsPageInterval = 0
	runCreditsBaseBackoff = time.Millisecond
	t.Cleanup(func() {
		runCreditsPageInterval = origInterval
		runCreditsBaseBackoff = origBackoff
	})

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch n {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":"0","data":{"items":[{"runId":"run-1","threadId":"t-1","projectId":"100","userId":"10","createdAt":"2026-12-01T18:00:00+08:00","modelKey":"Seedance_2.5","resolution":"720p","status":"deducted","preDeducted":0,"deducted":50,"returned":0,"historyIds":["h1","h2"]}],"nextCursor":"cur-2","hasMore":true}}`))
		case 2:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ret":"1005","errmsg":"rate limited"}`))
		case 3:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":"0","data":{"items":[{"runId":"run-2","threadId":"t-2","projectId":"","userId":"11","createdAt":"2026-12-01T17:00:00+08:00","modelKey":"seed_image","resolution":"2K","status":"returned","preDeducted":0,"deducted":0,"returned":20,"historyIds":["h3"]}],"nextCursor":"cur-3","hasMore":true}}`))
		case 4:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ret":"3","errmsg":"denied"}`))
		case 5:
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["cursor"] != "cur-3" {
				t.Fatalf("resume cursor = %#v, want cur-3", req["cursor"])
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":"0","data":{"items":[{"runId":"run-3","threadId":"t-3","projectId":"","userId":"12","createdAt":"2026-12-01T16:00:00+08:00","modelKey":"seed_audio","resolution":"","status":"deducted","preDeducted":0,"deducted":15,"returned":0,"historyIds":["h4"]}],"nextCursor":"","hasMore":false}}`))
		}
	}))
	defer server.Close()

	outFile := filepath.Join(t.TempDir(), "bill.csv")

	// First run exports pages 1-2 (retrying 429), then fails on page 3 with 403 and prints resume cursor cur-3.
	var stdout1, stderr1 bytes.Buffer
	root1 := newTestRootCommand(t, &stdout1, &stderr1, server.URL)
	root1.SetArgs([]string{"list-run-credits", "--all", "--format", "csv", "--out", outFile})
	err := root1.Execute()
	if err == nil || !strings.Contains(stderr1.String(), "--cursor cur-3") {
		t.Fatalf("expected failure with resume cursor cur-3, err=%v stderr=%s", err, stderr1.String())
	}

	// Second run resumes from cur-3 and appends seamlessly without duplicate CSV header.
	var stdout2, stderr2 bytes.Buffer
	root2 := newTestRootCommand(t, &stdout2, &stderr2, server.URL)
	root2.SetArgs([]string{"list-run-credits", "--all", "--format", "csv", "--out", outFile, "--cursor", "cur-3"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("resume failed: %v stderr=%s", err, stderr2.String())
	}

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("expected header + 3 rows, got %d: %s", len(rows), string(raw))
	}
	if rows[1][1] != "run-1" || rows[1][11] != "h1;h2" || rows[2][1] != "run-2" || rows[3][1] != "run-3" {
		t.Fatalf("unexpected CSV rows: %#v", rows)
	}
}

func TestListRunCreditsJSONLStdoutPureStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ret":"0","data":{"items":[{"runId":"r1","threadId":"t1","projectId":"","userId":"1","createdAt":"2026-12-01T12:00:00+08:00","modelKey":"m1","resolution":"720p","status":"deducted","preDeducted":0,"deducted":10,"returned":0,"historyIds":["h1"]}],"nextCursor":"","hasMore":false}}`))
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	root := newTestRootCommand(t, &stdout, &stderr, server.URL)
	root.SetArgs([]string{"list-run-credits", "--format", "jsonl"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute() error = %v stderr = %s", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 pure JSONL line, got %q", stdout.String())
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &row); err != nil || row["runId"] != "r1" {
		t.Fatalf("invalid JSONL row: %s err=%v", lines[0], err)
	}
	if !strings.Contains(stderr.String(), "合计 1 条") {
		t.Fatalf("expected summary on stderr: %s", stderr.String())
	}
}
