package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestNormalizeChatFlattensContentArray 回归：DSH 形态的 content 数组必须被压成
// OpenAI chat 规范，否则上游直接 400。
//
// 现场（2026-12-07，DSH + subq-savant-1.4-free）：
//   messages[6].content[1].type: content type reasoning is not portable
//   messages[8].content[0].type: content type tool-call is not portable
func TestNormalizeChatFlattensContentArray(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "写个文件"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "Hi!"},
					map[string]any{"type": "reasoning", "text": ""},
				},
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool-call", "id": "call_x", "name": "write",
						"arguments": `{"file_path":"a.html"}`},
					map[string]any{"type": "reasoning", "text": ""},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_x",
				"content": []any{map[string]any{"type": "text", "text": "Updated file"}}},
		},
	}

	if !normalizeChatOutbound(payload) {
		t.Fatal("应报告发生改动")
	}

	msgs := payload["messages"].([]any)

	// 1. 所有 content 不得是数组
	for i, raw := range msgs {
		msg := raw.(map[string]any)
		if _, isArray := msg["content"].([]any); isArray {
			t.Errorf("messages[%d] content 仍是数组: %v", i, msg["content"])
		}
	}

	// 2. 纯文本 assistant 应拼成字符串，reasoning 被丢弃
	m1 := msgs[1].(map[string]any)
	if s, _ := m1["content"].(string); s != "Hi!" {
		t.Errorf("messages[1] content 应为 \"Hi!\"，实际 %v", m1["content"])
	}

	// 3. tool-call 提到顶层 tool_calls，content 置 null
	m2 := msgs[2].(map[string]any)
	if m2["content"] != nil {
		t.Errorf("messages[2] content 应为 null，实际 %v", m2["content"])
	}
	calls, _ := m2["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("messages[2] 应有 1 个 tool_call，实际 %d", len(calls))
	}
	call := calls[0].(map[string]any)
	if call["id"] != "call_x" || call["type"] != "function" {
		t.Errorf("tool_call 字段不对: %v", call)
	}
	fn := call["function"].(map[string]any)
	if fn["name"] != "write" {
		t.Errorf("tool_call.function.name 不对: %v", fn["name"])
	}

	// 4. tool 消息的数组 content 拼成字符串
	m3 := msgs[3].(map[string]any)
	if s, _ := m3["content"].(string); s != "Updated file" {
		t.Errorf("messages[3] content 应为 \"Updated file\"，实际 %v", m3["content"])
	}
}

// TestNormalizeChatIsIdempotent 已是规范形态的请求不被改动。
func TestNormalizeChatIsIdempotent(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "c1", "type": "function",
					"function": map[string]any{"name": "t", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"},
		},
	}
	if normalizeChatOutbound(payload) {
		t.Fatal("规范形态不应报告改动")
	}
}

// TestNormalizeChatKeepsImages 多模态 content 保留数组形态（OpenAI 要求）。
func TestNormalizeChatKeepsImages(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "看这个"},
				map[string]any{"type": "image_url",
					"image_url": map[string]any{"url": "data:image/png;base64,xx"}},
			}},
		},
	}
	normalizeChatOutbound(payload)
	msg := payload["messages"].([]any)[0].(map[string]any)
	parts, ok := msg["content"].([]any)
	if !ok {
		t.Fatalf("带图消息应保留数组形态，实际 %T", msg["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("应有 2 个 part（文本+图片），实际 %d", len(parts))
	}
	// 文本必须在前
	if parts[0].(map[string]any)["type"] != "text" {
		t.Errorf("文本应在第一位")
	}
}

// TestNormalizeChatMergesExistingToolCalls 已有 tool_calls 时不重复追加。
func TestNormalizeChatMergesExistingToolCalls(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool-call", "id": "c1", "name": "t", "arguments": "{}"},
				},
				"tool_calls": []any{map[string]any{
					"id": "c1", "type": "function",
					"function": map[string]any{"name": "t", "arguments": "{}"}}},
			},
		},
	}
	normalizeChatOutbound(payload)
	msg := payload["messages"].([]any)[0].(map[string]any)
	calls := msg["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("同 id 不应重复，实际 %d 个", len(calls))
	}
}

// TestNormalizeChatDropsReasoningOnly assistant 只有 reasoning 时 content 置 null。
func TestNormalizeChatDropsReasoningOnly(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "reasoning", "text": "thinking..."},
			}},
		},
	}
	normalizeChatOutbound(payload)
	msg := payload["messages"].([]any)[0].(map[string]any)
	if msg["content"] != nil {
		t.Errorf("只有 reasoning 时 content 应为 null，实际 %v", msg["content"])
	}
}

// TestNormalizeChatRealSessionShape 用真实 DSH 会话形态做端到端断言。
func TestNormalizeChatRealSessionShape(t *testing.T) {
	payload := map[string]any{
		"model": "subq-savant-1.4-free",
		"messages": []any{
			map[string]any{"role": "system", "content": "You are an agent."},
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "Hi! What can I help you with?"},
				map[string]any{"type": "reasoning", "text": ""},
			}},
			map[string]any{"role": "user", "content": "生成一个 SVG 动画"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool-call", "id": "call_106dc3aabe149f01fa26c49e",
					"name":      "write",
					"arguments": `{"path":"a.html","content":"<html></html>"}`},
				map[string]any{"type": "reasoning", "text": ""},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_106dc3aabe149f01fa26c49e",
				"content": []any{map[string]any{"type": "text",
					"text": `Error: invalid arguments: missing required property "file_path"`}}},
			map[string]any{"role": "user", "content": "继续"},
		},
	}

	normalizeChatOutbound(payload)

	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(encoded)

	// 不得残留任何数组形态的 content
	if strings.Contains(raw, `"type":"reasoning"`) {
		t.Errorf("残留 reasoning 块: %s", raw[:200])
	}
	if strings.Contains(raw, `"type":"tool-call"`) {
		t.Errorf("残留 tool-call 块: %s", raw[:200])
	}

	msgs := payload["messages"].([]any)
	for i, rawMsg := range msgs {
		msg := rawMsg.(map[string]any)
		if _, isArray := msg["content"].([]any); isArray {
			t.Errorf("messages[%d] 仍是数组", i)
		}
	}

	// assistant 的工具调用必须在顶层
	var found bool
	for _, rawMsg := range msgs {
		msg := rawMsg.(map[string]any)
		if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
			found = true
		}
	}
	if !found {
		t.Error("tool_calls 未提到顶层")
	}
}
