package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

// TestDefaultTableURLReachable 防止官方再搬目录后网关静默退回内置快照。
//
// 历史：packages/web → services/www → services/site。每次搬迁都会让
// refreshTableFromOfficial 拿到 404，而它只记一行日志、继续用内置快照，
// 表现为「官方新模型查不到 → 默认按 responses 透传 → 打错端点用不了」。
// 2026-12-06 就是这么排查了一轮才发现 services/www 已改名 services/site。
//
// 网络不可用时跳过（CI 无外网），不让它变成假失败。
func TestDefaultTableURLReachable(t *testing.T) {
	if testing.Short() {
		t.Skip("short 模式跳过联网检查")
	}
	resp, err := zenTableClient.Get(defaultTableURL)
	if err != nil {
		t.Skipf("网络不可用，跳过: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("官方表地址返回 %d（地址很可能又变了）: %s", resp.StatusCode, defaultTableURL)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		t.Fatalf("读表失败: %v", err)
	}
	formats, unsupported := parseEndpointsTable(string(body))
	total := len(formats) + len(unsupported)
	if total < 50 {
		t.Fatalf("官方表只解析出 %d 个模型（formats=%d unsupported=%d），"+
			"地址很可能又变了: %s", total, len(formats), len(unsupported), defaultTableURL)
	}
	// 至少要有几个已知的 free 模型，确保解析出的不是空壳。
	wantFree := []string{"deepseek-v4.1-flash-free", "mimo-v2.6-flash-free"}
	for _, id := range wantFree {
		if _, ok := formats[id]; !ok {
			if _, bad := unsupported[id]; !bad {
				t.Errorf("官方表里找不到 %s，解析可能失效（地址 %s）", id, defaultTableURL)
			}
		}
	}
	t.Logf("官方表解析成功：%d 个可用 + %d 个不支持端点", len(formats), len(unsupported))
}

// TestTableURLIsSiteNotWWW 断言地址里不含已失效的 services/www。
// 这条不联网，能在任何环境拦住回退。
func TestTableURLIsSiteNotWWW(t *testing.T) {
	if strings.Contains(defaultTableURL, "services/www/") {
		t.Fatalf("services/www 已于 2026-12 改名 services/site，当前地址已 404: %s", defaultTableURL)
	}
	if !strings.Contains(defaultTableURL, "services/site/") {
		t.Fatalf("地址应为 services/site 路径，实际: %s", defaultTableURL)
	}
}

// TestTableRefreshHealthShape /health 的 table_refresh 字段可解析且含关键键。
func TestTableRefreshHealthShape(t *testing.T) {
	raw := tableRefreshHealthJSON()
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("table_refresh 不是合法 JSON: %v\n%s", err, raw)
	}
	for _, key := range []string{"fresh", "age_sec", "models", "attempts", "last_error", "url", "enabled"} {
		if _, ok := payload[key]; !ok {
			t.Errorf("缺少字段 %q: %s", key, raw)
		}
	}
}

// TestRecordTableRefreshSuccess 成功后 fresh=true 且 last_error 清空。
func TestRecordTableRefreshSuccess(t *testing.T) {
	tableRefreshMu.Lock()
	tableRefreshLastOK = time.Time{}
	tableRefreshLastErr = ""
	tableRefreshLastCount = 0
	tableRefreshAttempts = 0
	tableRefreshMu.Unlock()

	recordTableRefresh(false, 0, "http 404")
	recordTableRefresh(true, 220, "")

	var payload map[string]any
	if err := json.Unmarshal([]byte(tableRefreshHealthJSON()), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["fresh"] != true {
		t.Errorf("成功后 fresh 应为 true: %v", payload)
	}
	if payload["last_error"] != "" {
		t.Errorf("成功后 last_error 应清空: %v", payload["last_error"])
	}
	if payload["models"] != float64(220) {
		t.Errorf("models 应为 220: %v", payload["models"])
	}
	if payload["attempts"] != float64(2) {
		t.Errorf("attempts 应为 2: %v", payload["attempts"])
	}
}

// TestRecordTableRefreshFailure 失败时记录原因，fresh 保持上次状态。
func TestRecordTableRefreshFailure(t *testing.T) {
	tableRefreshMu.Lock()
	tableRefreshLastOK = time.Time{}
	tableRefreshLastErr = ""
	tableRefreshAttempts = 0
	tableRefreshMu.Unlock()

	recordTableRefresh(false, 0, "http 404")

	var payload map[string]any
	if err := json.Unmarshal([]byte(tableRefreshHealthJSON()), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["fresh"] != false {
		t.Errorf("从未成功时 fresh 应为 false: %v", payload)
	}
	if payload["last_error"] != "http 404" {
		t.Errorf("应记录失败原因: %v", payload["last_error"])
	}
	if payload["age_sec"] != float64(-1) {
		t.Errorf("从未成功时 age_sec 应为 -1: %v", payload["age_sec"])
	}
}
