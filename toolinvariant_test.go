package main

import (
	"bufio"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
)

// subagentSchemas 复刻 DSH 现场：subagent 工具的参数形状。
func subagentSchemas() *toolSchemaIndex {
	return newToolSchemaIndex([]any{
		chatToolWithParams("subagent", map[string]any{
			"name": "string", "description": "string", "prompt": "string",
			"subagent_type": "string", "run_in_background": "boolean",
		}, []any{"description", "prompt"}),
		chatToolWithParams("Bash", map[string]any{"command": "string"}, []any{"command"}),
	}, FmtChat)
}

// runStream 用给定帧跑一遍流式管线，返回输出与 renamer。
func runStream(t *testing.T, frames string, schemas *toolSchemaIndex) (string, *streamToolRenamer) {
	t.Helper()
	renames := testRenames("subagent", ClientToolWireName("subagent", nil),
		"Bash", ClientToolWireName("Bash", nil))
	reader := &renameStreamReader{
		buffer:  bufio.NewReader(strings.NewReader(frames)),
		renamer: newStreamToolRenamer(FmtChat, renames),
	}
	reader.renamer.schemas = schemas
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	return string(raw), reader.renamer
}

// TestInvariantFillsIDForParallelCalls 核心回归（DSH 现场形态）：
// 5 个并行 subagent，第 2-5 个只有 arguments、无 name 无 id。
// 断言：全部补齐 name 与 id，id 互不相同，绝不出现 unknown_tool。
func TestInvariantFillsIDForParallelCalls(t *testing.T) {
	wire := ClientToolWireName("subagent", nil)
	var sb strings.Builder
	// 第 1 个：完整（有 name 有 id）
	sb.WriteString("data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_00_ok","type":"function","function":{"name":"` + wire + `","arguments":"{\"name\":\"gh-limits\",\"description\":\"d\",\"prompt\":\"p\"}"}}]}}]}` + "\n\n")
	// 第 2-5 个：只有 arguments
	for i := 1; i < 5; i++ {
		sb.WriteString("data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":` + strconv.Itoa(i) + `,"type":"function","function":{"arguments":"{\"name\":\"a` + strconv.Itoa(i) + `\",\"description\":\"d\",\"prompt\":\"p\"}"}}]}}]}` + "\n\n")
	}
	sb.WriteString("data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n")
	sb.WriteString("data: [DONE]\n\n")

	out, _ := runStream(t, sb.String(), subagentSchemas())
	if strings.Contains(out, responseToolNameFallback) {
		t.Fatalf("不该出现占位名 unknown_tool:\n%s", out)
	}
	ids := collectToolIDs(t, out)
	if len(ids) != 5 {
		t.Fatalf("应有 5 个 tool_call，实际 %d:\n%s", len(ids), out)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" {
			t.Fatalf("存在空 id:\n%s", out)
		}
		if seen[id] {
			t.Fatalf("id 重复: %s\n%s", id, out)
		}
		seen[id] = true
	}
	names := collectToolNames(t, out)
	for _, n := range names {
		if n == "" {
			t.Fatalf("存在空 name:\n%s", out)
		}
	}
}

// TestInvariantEmptyNameNotPlaceholder name 为空时按参数反推真实名，
// 不下发 unknown_tool（这是 DSH 现场的另一种形态）。
func TestInvariantEmptyNameNotPlaceholder(t *testing.T) {
	line := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"type":"function","function":{"name":"","arguments":"{\"command\":\"ls\"}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"
	out, _ := runStream(t, line, subagentSchemas())
	if strings.Contains(out, responseToolNameFallback) {
		t.Fatalf("空 name 不该兜成 unknown_tool:\n%s", out)
	}
	names := collectToolNames(t, out)
	if len(names) != 1 || names[0] != "Bash" {
		t.Fatalf("应按参数反推成 Bash，实际 %v:\n%s", names, out)
	}
}

// TestInvariantDropPolicyDropsUnresolvable drop 策略：推不出名字就丢弃该调用。
func TestInvariantDropPolicyDropsUnresolvable(t *testing.T) {
	t.Setenv("ZEN_UNRESOLVED_TOOL", "drop")
	line := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"type":"function","function":{"arguments":"{\"zzz\":1}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"
	out, _ := runStream(t, line, subagentSchemas())
	if strings.Contains(out, `"zzz"`) {
		t.Fatalf("drop 策略应移除该调用:\n%s", out)
	}
	if out != "data: [DONE]" && !strings.Contains(out, "[DONE]") {
		t.Fatalf("流应以 DONE 结束:\n%s", out)
	}
}

// TestInvariantErrorPolicyEmitsError error 策略：推不出名字时整轮以错误帧结束。
func TestInvariantErrorPolicyEmitsError(t *testing.T) {
	t.Setenv("ZEN_UNRESOLVED_TOOL", "error")
	line := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"type":"function","function":{"arguments":"{\"zzz\":1}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"
	out, _ := runStream(t, line, subagentSchemas())
	if !strings.Contains(out, "unresolved_tool_name") {
		t.Fatalf("error 策略应发出错误帧:\n%s", out)
	}
	if !strings.Contains(out, "[DONE]") {
		t.Fatalf("错误帧后仍要有 DONE:\n%s", out)
	}
}

// TestInvariantKeepsExistingID 已有 id 的帧不被改写。
func TestInvariantKeepsExistingID(t *testing.T) {
	line := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_upstream","type":"function","function":{"name":"` + ClientToolWireName("subagent", nil) + `","arguments":"{\"description\":\"d\",\"prompt\":\"p\"}"}}]}}]}` + "\n\n" + "data: [DONE]\n\n"
	out, _ := runStream(t, line, subagentSchemas())
	if !strings.Contains(out, "call_upstream") {
		t.Fatalf("上游 id 应保留:\n%s", out)
	}
}

// TestInvariantIDStableAcrossFragments 同一 index 多帧必须共用一个 id。
func TestInvariantIDStableAcrossFragments(t *testing.T) {
	line := "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"type":"function","function":{"name":"` + ClientToolWireName("Bash", nil) + `","arguments":"{\"comm"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"and\":\"ls\"}"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	out, _ := runStream(t, line, subagentSchemas())
	ids := collectToolIDs(t, out)
	if len(ids) == 0 {
		t.Fatalf("没有 id:\n%s", out)
	}
	uniq := map[string]bool{}
	for _, id := range ids {
		uniq[id] = true
	}
	if len(uniq) != 1 {
		t.Fatalf("同一 index 的 id 必须唯一，实际 %v:\n%s", uniq, out)
	}
}

// —— 测试辅助 ——

func collectToolIDs(t *testing.T, stream string) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(stream, "\n") {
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
				ids = append(ids, asStr(call["id"]))
			}
		}
	}
	return ids
}

func collectToolNames(t *testing.T, stream string) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Split(stream, "\n") {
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
				if name := asStr(asMap(call["function"])["name"]); name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return names
}
