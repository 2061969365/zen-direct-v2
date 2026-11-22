package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// zcodeSchemas 复刻 ZCode 声明里的几个关键工具（真实抓包里的形状）。
func zcodeSchemas() *toolSchemaIndex {
	tools := []any{
		chatToolWithParams("Bash", map[string]any{"command": "string", "timeout": "number"}, []any{"command"}),
		chatToolWithParams("Read", map[string]any{"file_path": "string", "offset": "number", "limit": "number"}, []any{"file_path"}),
		chatToolWithParams("Write", map[string]any{"file_path": "string", "content": "string"}, []any{"file_path", "content"}),
		chatToolWithParams("Edit", map[string]any{"file_path": "string", "old_string": "string", "new_string": "string"}, []any{"file_path", "old_string", "new_string"}),
		chatToolWithParams("WebFetch", map[string]any{"url": "string", "prompt": "string"}, []any{"url", "prompt"}),
	}
	return newToolSchemaIndex(tools, FmtChat)
}

// TestBackfillRealOrphanFrame 用 2026-11-22 抓到的真实缺陷帧做回归：
// index=1 只有 arguments（Bash 命令），没有 name。
func TestBackfillRealOrphanFrame(t *testing.T) {
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"command\": \"powershell -NoProfile -Command 1\"}"},"id":"call-fcdba996","index":1,"type":"function"}]},"finish_reason":null,"index":0}]}` + "\n\n")
	out, filled, dropped := backfillMissingToolNames(frame, zcodeSchemas(), map[int]string{})
	if filled != 1 || dropped != 0 {
		t.Fatalf("应补 1 个名字，实际 filled=%d dropped=%d", filled, dropped)
	}
	body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "data:"))
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("输出不是合法 JSON: %v\n%s", err, out)
	}
	delta := asMap(asMap(asArr(parsed["choices"])[0])["delta"])
	call := asMap(asArr(delta["tool_calls"])[0])
	fn := asMap(call["function"])
	if asStr(fn["name"]) != "Bash" {
		t.Fatalf("应补成 Bash，实际 %q", asStr(fn["name"]))
	}
	// data: 前缀与换行必须保留
	if !strings.HasPrefix(string(out), "data: ") || !strings.HasSuffix(string(out), "\n\n") {
		t.Fatalf("SSE 形态被破坏: %q", out)
	}
}

// TestBackfillReadVsWrite Read/Write/Edit 都含 file_path，靠 required 区分。
func TestBackfillReadVsWrite(t *testing.T) {
	index := zcodeSchemas()
	cases := []struct {
		args string
		want string
	}{
		{`{"file_path":"/a"}`, "Read"},
		{`{"file_path":"/a","content":"x"}`, "Write"},
		{`{"file_path":"/a","old_string":"x","new_string":"y"}`, "Edit"},
		{`{"command":"ls"}`, "Bash"},
		{`{"url":"http://x","prompt":"p"}`, "WebFetch"},
	}
	for _, c := range cases {
		got, ok := index.resolve(c.args)
		if !ok || got != c.want {
			t.Errorf("resolve(%s) = %q,%v want %q", c.args, got, ok, c.want)
		}
	}
}

// TestBackfillAmbiguousDrops 无法唯一确定时丢弃该调用，不下发猜错的名字。
func TestBackfillAmbiguousDrops(t *testing.T) {
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"unknown_field\":1}"},"index":1,"type":"function"}]}}]}` + "\n\n")
	out, filled, dropped := backfillMissingToolNames(frame, zcodeSchemas(), map[int]string{})
	if dropped != 1 || filled != 0 {
		t.Fatalf("应丢弃 1 个，实际 filled=%d dropped=%d", filled, dropped)
	}
	if strings.Contains(string(out), `"unknown_field"`) {
		t.Fatalf("丢弃后不该还留着该调用: %s", out)
	}
}

// TestBackfillKeepsNamedFrames 已有 name 的帧字节不变。
func TestBackfillKeepsNamedFrames(t *testing.T) {
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"file_path\":\"/a\"}","name":"Read"},"id":"c1","index":0,"type":"function"}]}}]}` + "\n\n")
	out, filled, dropped := backfillMissingToolNames(frame, zcodeSchemas(), map[int]string{})
	if filled != 0 || dropped != 0 {
		t.Fatalf("不该改动: filled=%d dropped=%d", filled, dropped)
	}
	if string(out) != string(frame) {
		t.Fatalf("字节被改动")
	}
}

// TestBackfillPartialArgumentsDropped arguments 还没流完（非法 JSON）时不猜。
func TestBackfillPartialArgumentsDropped(t *testing.T) {
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"comm"},"index":1,"type":"function"}]}}]}` + "\n\n")
	_, filled, dropped := backfillMissingToolNames(frame, zcodeSchemas(), map[int]string{})
	if filled != 0 || dropped != 1 {
		t.Fatalf("半个 JSON 应丢弃，实际 filled=%d dropped=%d", filled, dropped)
	}
}

// TestBackfillUsesRememberedName 同 index 已见过名字时直接复用。
func TestBackfillUsesRememberedName(t *testing.T) {
	seen := map[int]string{1: "Bash"}
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"command\":\"ls\"}"},"index":1}]}}]}` + "\n\n")
	out, filled, _ := backfillMissingToolNames(frame, zcodeSchemas(), seen)
	if filled != 1 {
		t.Fatalf("应复用记忆的名字")
	}
	if !strings.Contains(string(out), `"name":"Bash"`) {
		t.Fatalf("没补上 Bash: %s", out)
	}
}

// TestBackfillModeOff 开关可关。
func TestBackfillModeOff(t *testing.T) {
	t.Setenv("ZEN_NAME_BACKFILL", "0")
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"command\":\"ls\"}"},"index":1}]}}]}` + "\n\n")
	out, filled, _ := backfillMissingToolNames(frame, zcodeSchemas(), map[int]string{})
	if filled != 0 || string(out) != string(frame) {
		t.Fatal("开关关闭时不该改动")
	}
}

// TestBackfillRecordsSeenNames 处理带名帧时记住 index→name。
func TestBackfillRecordsSeenNames(t *testing.T) {
	seen := map[int]string{}
	frame := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"file_path\":\"/a\"}","name":"Read"},"index":0}]}}]}` + "\n\n")
	backfillMissingToolNames(frame, zcodeSchemas(), seen)
	if seen[0] != "Read" {
		t.Fatalf("没记住 index=0 的名字，seen=%v", seen)
	}
}

// chatToolWithParams 造一个带显式参数 schema 的 chat 工具。
func chatToolWithParams(name string, props map[string]any, required []any) map[string]any {
	properties := map[string]any{}
	for key := range props {
		properties[key] = map[string]any{"type": "string"}
	}
	return map[string]any{"type": "function", "function": map[string]any{
		"name":        name,
		"description": "Tool " + name + ".",
		"parameters": map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   required,
		},
	}}
}
