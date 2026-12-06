// table_refresh.go: 官方 Endpoints 表自动刷新。
//
// 为什么不能“自动试出协议”：上游 /v1/models 只给 id，没有格式字段；
// 运行时三格式试错成本高且信号模糊（500=格式错或模型挂，如 longcat
// responses 与 jev 全格式；403 是门禁问题不是格式问题）。
// 唯一权威来源是官网 zen.mdx 的 Endpoints 表（模型 ID -> 上游路径），
// 本文件在启动时抓取解析并定时刷新，失败则沿用内置快照（零风险降级）。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// defaultTableURL 官方模型表 raw 地址（table.go 注释同源）。
//
// 迁移史（每次官方搬目录都会让网关静默退回内置快照）：
//
//	packages/web/src/content/docs/zen.mdx
//	  → services/www/src/docs/content/console/models.mdx   （2026-11）
//	  → services/site/src/docs/content/console/models.mdx  （2026-12，www 改名 site）
//
// 表拉不到时 refreshTableFromOfficial 只记一行日志、继续用内置快照，
// 表现为「新模型查不到 → 默认按 responses 透传 → 打错端点用不了」。
// 2026-12-06 实测：services/www 全路径 404，services/site 200 / 50KB。
const defaultTableURL = "https://raw.githubusercontent.com/anomalyco/opencode/dev/services/site/src/docs/content/console/models.mdx"

// zenTableClient 刷新专用客户端：15s 超时，走环境代理。
var zenTableClient = &http.Client{Timeout: 15 * time.Second}

// unsupportedModels 精确模型 ID -> 上游路径（网关不支持的端点，如 /systemone）。
// 命中时 forwardResponses 直接 400 明拒，不再按默认 responses 透传撞上游 500。
var unsupportedModels = map[string]string{}

// 表刷新状态：让 /health 能看出「用的是官方新表还是内置快照」。
//
// 之前刷新失败只写日志，运维从外部完全看不出区别——表现为「某些新模型
// 用不了」，而根因是官方把文档目录改了名导致 404。2026-12-06 就是这么
// 排查了一轮才发现 services/www 已改名 services/site。
var (
	tableRefreshMu        sync.RWMutex
	tableRefreshLastOK    time.Time // 上次成功刷新的时间（零值 = 从未成功）
	tableRefreshLastErr   string    // 上次失败原因（空 = 无错）
	tableRefreshLastCount int       // 上次成功刷新到的模型数
	tableRefreshAttempts  int       // 累计尝试次数
)

// recordTableRefresh 记录一次刷新结果。ok=false 时 err 写进 lastErr。
func recordTableRefresh(ok bool, count int, err string) {
	tableRefreshMu.Lock()
	defer tableRefreshMu.Unlock()
	tableRefreshAttempts++
	if ok {
		tableRefreshLastOK = time.Now()
		tableRefreshLastErr = ""
		tableRefreshLastCount = count
		return
	}
	if err != "" {
		tableRefreshLastErr = err
	}
}

// tableRefreshHealthJSON 供 /health 暴露刷新状态。
//
// fresh=true 表示刷新过至少一次；stale 时长让运维判断「表多久没更新」。
func tableRefreshHealthJSON() string {
	tableRefreshMu.RLock()
	defer tableRefreshMu.RUnlock()
	age := -1
	fresh := false
	if !tableRefreshLastOK.IsZero() {
		fresh = true
		age = int(time.Since(tableRefreshLastOK).Seconds())
	}
	payload, err := json.Marshal(map[string]any{
		"fresh":       fresh,
		"age_sec":     age,
		"models":      tableRefreshLastCount,
		"attempts":    tableRefreshAttempts,
		"last_error":  tableRefreshLastErr,
		"url":         tableURL(),
		"enabled":     !tableRefreshDisabled(),
	})
	if err != nil {
		return `{"fresh":false}`
	}
	return string(payload)
}

// endpointToFormat 上游路径 -> 网关格式；ok=false 表示网关不支持该端点。
func endpointToFormat(ep string) (Format, bool) {
	e := strings.ToLower(strings.TrimSpace(ep))
	switch {
	case strings.Contains(e, "/chat/completions"):
		return FmtChat, true
	case strings.Contains(e, "/responses"):
		return FmtResponses, true
	case strings.Contains(e, "/messages"):
		return FmtMessages, true
	case strings.Contains(e, "/models/"):
		return FmtGemini, true
	default:
		return "", false
	}
}

// parseEndpointsTable 解析官方模型表的 Endpoints 表。
// 接受旧版 /zen/v1 与新版 /inference/openai/v1 两种端点前缀，
// 自动跳过表头/分隔行/价格表/下线表。
// 返回：模型->格式，模型->不支持端点。id 统一小写（lookup 用小写查）。
func parseEndpointsTable(md string) (map[string]Format, map[string]string) {
	formats := map[string]Format{}
	unsupported := map[string]string{}
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "|") {
			continue
		}
		// 早期只认 opencode.ai/zen 与 inference/openai 两种前缀，结果把
		// systemone 端点（jev-1.13-free）整行跳过——它既没进 formats 也没进
		// unsupported，于是 lookupFormat 查不到 → 默认按 responses 透传 →
		// 撞上游 500。现在不过滤前缀：认不出的端点一律进 unsupported，
		// 由 forwardResponses 400 明拒，错误信息比 500 清楚。
		// | Model | Model ID | Endpoint | AI SDK Package |
		cells := strings.Split(t, "|")
		if len(cells) < 5 {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(cells[2]))
		ep := strings.Trim(strings.TrimSpace(cells[3]), "`")
		if id == "" || ep == "" {
			continue
		}
		if strings.ContainsAny(id, " \t") {
			continue // 防表头 "Model ID" 之类
		}
		// 分隔行（|---|）与空端点：不是真实模型行。
		if strings.HasPrefix(id, "-") || strings.HasPrefix(ep, "-") {
			continue
		}
		// 端点必须像个 URL 路径，排除表头残留与说明文字。
		if !strings.Contains(ep, "/") {
			continue
		}
		if f, ok := endpointToFormat(ep); ok {
			formats[id] = f
		} else {
			unsupported[id] = ep
		}
	}
	return formats, unsupported
}

// tableURL 刷新地址（ZEN_TABLE_URL 覆盖，空回缺省）。
func tableURL() string {
	if v := strings.TrimSpace(os.Getenv("ZEN_TABLE_URL")); v != "" {
		return v
	}
	return defaultTableURL
}

// tableRefreshDisabled ZEN_TABLE_REFRESH=0/false/off 即全关（纯内置快照）。
func tableRefreshDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZEN_TABLE_REFRESH"))) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// tableRefreshInterval 刷新间隔（ZEN_TABLE_INTERVAL，如 6h；非法回缺省 6h）。
func tableRefreshInterval() time.Duration {
	if v := strings.TrimSpace(os.Getenv("ZEN_TABLE_INTERVAL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		log.Printf("table: bad ZEN_TABLE_INTERVAL=%q, use 6h", v)
	}
	return 6 * time.Hour
}

// refreshTableFromOfficial 单次抓取+合并，返回新增/更新的模型数。
// 失败返回 -1（快照不动）。并发安全。
func refreshTableFromOfficial() int {
	url := tableURL()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		log.Printf("table: build request: %v", err)
		recordTableRefresh(false, 0, "build request: "+err.Error())
		return -1
	}
	resp, err := zenTableClient.Do(req)
	if err != nil {
		log.Printf("table: fetch %s: %v", url, err)
		recordTableRefresh(false, 0, "fetch: "+err.Error())
		return -1
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("table: fetch %s: http %d", url, resp.StatusCode)
		recordTableRefresh(false, 0, fmt.Sprintf("http %d", resp.StatusCode))
		return -1
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		log.Printf("table: read body: %v", err)
		recordTableRefresh(false, 0, "read body: "+err.Error())
		return -1
	}
	formats, unsupported := parseEndpointsTable(string(body))
	if len(formats) == 0 && len(unsupported) == 0 {
		log.Printf("table: parsed 0 rows from %s, keep snapshot", url)
		recordTableRefresh(false, 0, "parsed 0 rows")
		return -1
	}
	tableMu.Lock()
	n := 0
	for id, f := range formats {
		if old, ok := modelTable[id]; !ok || old != f {
			n++
		}
		modelTable[id] = f
		// 官方表优先：若某模型曾被标 unsupported，以官方格式为准。
		delete(unsupportedModels, id)
	}
	for id, ep := range unsupported {
		if _, ok := unsupportedModels[id]; !ok {
			n++
		}
		unsupportedModels[id] = ep
	}
	total := len(modelTable)
	tableMu.Unlock()
	log.Printf("table: refreshed %d models (+%d changed), unsupported=%d, total=%d",
		len(formats), n, len(unsupported), total)
	recordTableRefresh(true, total, "")
	return n
}

// lookupUnsupported 模型是否命中网关不支持的上游端点。
func lookupUnsupported(model string) (string, bool) {
	tableMu.RLock()
	ep, ok := unsupportedModels[strings.ToLower(model)]
	tableMu.RUnlock()
	return ep, ok
}

// tableModelCount /health 暴露的表规模。
func tableModelCount() int {
	tableMu.RLock()
	defer tableMu.RUnlock()
	return len(modelTable)
}

// tableStartRefresher 启动时同步刷新一次（首请求即用新表），
// 再按间隔后台刷新。ZEN_TABLE_REFRESH=0 则全关。
func tableStartRefresher() {
	if tableRefreshDisabled() {
		log.Printf("table: refresh disabled (ZEN_TABLE_REFRESH=0), builtin snapshot only")
		return
	}
	refreshTableFromOfficial()
	go func() {
		t := time.NewTicker(tableRefreshInterval())
		defer t.Stop()
		for range t.C {
			refreshTableFromOfficial()
		}
	}()
}
