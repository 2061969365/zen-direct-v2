package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// T3（报告 §6.3）：断流/重连场景 —— 并行调用中途 EOF，
// 断言不泄漏「有 arguments 但无 id 无 name」的半成品调用。
func TestT3TruncatedParallelNoLeak(t *testing.T) {
	wire := ClientToolWireName("subagent", nil)
	frames := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"` + wire + `","arguments":"{\"description\":\"d\",\"prompt\":\"p\"}"}}]}}]}` + "\n\n" +
		// 第 2 个调用 arguments 只到半截，然后流断（无 finish、无 DONE）
		"data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"type":"function","function":{"arguments":"{\"desc"}}]}}]}` + "\n\n"
	renames := testRenames("subagent", wire)
	reader := NewRenameStreamReaderWithSchemas(strings.NewReader(frames), FmtChat, renames, subagentSchemas())
	raw, err := io.ReadAll(reader)
	if err != nil && err != io.EOF {
		t.Fatalf("读失败: %v", err)
	}
	out := string(raw)

	ids := collectToolIDs(t, out)
	names := collectToolNames(t, out)
	for _, id := range ids {
		if id == "" {
			t.Errorf("断流泄漏了空 id 的调用:\n%s", out)
		}
	}
	for _, name := range names {
		if name == "" || isPlaceholderToolName(name) {
			t.Errorf("断流泄漏了无效 name=%q:\n%s", name, out)
		}
	}
	// 半截调用必须被丢弃：index=1 不该出现在输出里。
	// （注意不能只搜 `"desc`——第 1 个调用的合法参数里就有 "description"。）
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || strings.Contains(line, "[DONE]") {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(line[6:]), &payload); err != nil {
			continue
		}
		for _, rawChoice := range asArr(payload["choices"]) {
			choice := asMap(rawChoice)
			container := asMap(choice["delta"])
			if container == nil {
				container = asMap(choice["message"])
			}
			for _, rawCall := range asArr(container["tool_calls"]) {
				call := asMap(rawCall)
				if asStr(call["id"]) == "" && asMap(call["function"])["name"] == nil {
					t.Errorf("泄漏了无 id 无 name 的调用:\n%s", out)
				}
				if idx, ok := call["index"].(float64); ok && int(idx) == 1 {
					t.Errorf("半截的 index=1 调用不该下发:\n%s", out)
				}
			}
		}
	}
	t.Logf("断流输出（%d 个 id / %d 个 name）", len(ids), len(names))
}

// T3 补充：断流后如果补了 DONE，说明走的是「无终态」分支，也不能有半成品。
func TestT3TruncatedThenDoneNoLeak(t *testing.T) {
	wire := ClientToolWireName("subagent", nil)
	frames := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"{\"description\":\"d\"}"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	renames := testRenames("subagent", wire)
	reader := NewRenameStreamReaderWithSchemas(strings.NewReader(frames), FmtChat, renames, subagentSchemas())
	raw, _ := io.ReadAll(reader)
	out := string(raw)
	for _, id := range collectToolIDs(t, out) {
		if id == "" {
			t.Errorf("不该出现空 id:\n%s", out)
		}
	}
	if strings.Contains(out, responseToolNameFallback) {
		t.Errorf("不该出现占位名:\n%s", out)
	}
}
