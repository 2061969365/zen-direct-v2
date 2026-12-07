package main

import (
	"testing"
)

// TestChatToResponsesKeepsToolCallInContent 回归：工具调用嵌在 content 数组里
// （DSH 等 agent 的形态）时，必须产出配对的 function_call。
//
// 现场缺陷（2026-12-07，DSH + subq-savant-1.4-free）：
//   DSH 发出的 assistant 消息是
//     {"role":"assistant","content":[
//        {"type":"tool-call","id":"call_x","name":"write","arguments":"..."},
//        {"type":"reasoning","text":""}]}
//   chatToResponsesReq 的 content 循环只处理 text / image_url，
//   tool-call 块被静默丢弃 → 只产出孤立的 function_call_output →
//   上游 schema 校验失败：
//     Validation failed: input/11/output: must be string;
//     input/11/output: must be array; input/11/output: must match a schema in anyOf
func TestChatToResponsesKeepsToolCallInContent(t *testing.T) {
	in := map[string]any{
		"model": "subq-savant-1.4-free",
		"messages": []any{
			map[string]any{"role": "user", "content": "写个文件"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type": "tool-call", "id": "call_abc", "name": "write",
						"arguments": `{"file_path":"a.html","content":"<html></html>"}`,
					},
					map[string]any{"type": "reasoning", "text": ""},
				},
			},
			map[string]any{
				"role": "tool", "tool_call_id": "call_abc",
				"content": []any{map[string]any{"type": "text", "text": "<path>a.html</path>"}},
			},
			map[string]any{"role": "user", "content": "继续"},
		},
	}

	up := chatToResponsesReq(in)
	items := asArr(up["input"])

	var calls, outputs []int
	for i, raw := range items {
		switch asStr(asMap(raw)["type"]) {
		case "function_call":
			calls = append(calls, i)
		case "function_call_output":
			outputs = append(outputs, i)
		}
	}

	if len(calls) == 0 {
		t.Fatalf("没有产出 function_call（content 里的 tool-call 块被丢弃）\ninput=%v", items)
	}
	if len(outputs) == 0 {
		t.Fatalf("没有产出 function_call_output")
	}
	if len(calls) != len(outputs) {
		t.Fatalf("function_call(%d) 与 function_call_output(%d) 数量不匹配", len(calls), len(outputs))
	}
	// function_call 必须排在对应 output 之前
	if calls[0] > outputs[0] {
		t.Fatalf("function_call 应排在 function_call_output 之前，实际 call@%d output@%d", calls[0], outputs[0])
	}

	call := asMap(items[calls[0]])
	if asStr(call["call_id"]) != "call_abc" {
		t.Errorf("call_id 不对: %q", asStr(call["call_id"]))
	}
	if asStr(call["name"]) != "write" {
		t.Errorf("name 不对: %q", asStr(call["name"]))
	}
	if asStr(call["arguments"]) == "" {
		t.Errorf("arguments 为空")
	}
}

// TestChatToResponsesToolCallsFieldStillWorks 传统的 msg["tool_calls"] 形态不受影响。
func TestChatToResponsesToolCallsFieldStillWorks(t *testing.T) {
	in := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "go"},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "c1", "type": "function",
					"function": map[string]any{"name": "write", "arguments": `{"a":1}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
		},
	}
	up := chatToResponsesReq(in)
	var found bool
	for _, raw := range asArr(up["input"]) {
		item := asMap(raw)
		if asStr(item["type"]) == "function_call" && asStr(item["call_id"]) == "c1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("传统 tool_calls 字段形态被破坏")
	}
}

// TestChatToResponsesNoOrphanOutput 任何情况下都不能出现孤立 output。
func TestChatToResponsesNoOrphanOutput(t *testing.T) {
	cases := []map[string]any{
		// content 里有 tool-call
		{"role": "assistant", "content": []any{
			map[string]any{"type": "tool-call", "id": "x1", "name": "t", "arguments": "{}"}}},
		// 传统 tool_calls
		{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"id": "x2", "type": "function",
				"function": map[string]any{"name": "t", "arguments": "{}"}}}},
	}
	for i, asst := range cases {
		in := map[string]any{"model": "m", "messages": []any{
			map[string]any{"role": "user", "content": "go"},
			asst,
			map[string]any{"role": "tool", "tool_call_id": "x" + string(rune('1'+i)), "content": "r"},
		}}
		up := chatToResponsesReq(in)
		nCall, nOut := 0, 0
		for _, raw := range asArr(up["input"]) {
			switch asStr(asMap(raw)["type"]) {
			case "function_call":
				nCall++
			case "function_call_output":
				nOut++
			}
		}
		if nOut > nCall {
			t.Errorf("case %d: 出现孤立 function_call_output (call=%d out=%d)", i, nCall, nOut)
		}
	}
}
