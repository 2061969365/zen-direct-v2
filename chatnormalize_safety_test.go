package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestNormalizeNoopOnStandardChatShapes 证明规范化对标准 OpenAI chat 请求
// **零改动**——这是「不影响其他模型」的核心保证。
//
// 覆盖 DSH / ZCode / OpenAI SDK / curl 常见的各种规范形态。
func TestNormalizeNoopOnStandardChatShapes(t *testing.T) {
	cases := []struct {
		name     string
		messages []any
	}{
		{"纯文本单轮", []any{
			map[string]any{"role": "user", "content": "hi"},
		}},
		{"多轮纯文本", []any{
			map[string]any{"role": "system", "content": "You are helpful."},
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "hello"},
			map[string]any{"role": "user", "content": "bye"},
		}},
		{"标准工具往返", []any{
			map[string]any{"role": "user", "content": "写文件"},
			map[string]any{"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "write", "arguments": `{"path":"a"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "ok"},
			map[string]any{"role": "user", "content": "继续"},
		}},
		{"assistant content 空串", []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": ""},
		}},
		{"多模态 content 数组", []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "看图"},
				map[string]any{"type": "image_url",
					"image_url": map[string]any{"url": "data:image/png;base64,xx"}},
			}},
		}},
		{"tool content 是字符串", []any{
			map[string]any{"role": "tool", "tool_call_id": "c", "content": "result"},
		}},
	}

	for _, c := range cases {
		payload := map[string]any{"model": "m", "messages": c.messages}
		before, _ := json.Marshal(payload)
		changed := normalizeChatOutbound(payload)
		after, _ := json.Marshal(payload)

		if changed {
			t.Errorf("%s: 报告了改动，但输入已是规范形态", c.name)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("%s: 内容被改动\n  before=%s\n  after =%s", c.name, before, after)
		}
	}
}

// TestNormalizePreservesMessageCount 规范化不得增删消息（只改 content 形态）。
func TestNormalizePreservesMessageCount(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "system", "content": "sys"},
			map[string]any{"role": "user", "content": "u1"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "a1"},
				map[string]any{"type": "reasoning", "text": ""},
			}},
			map[string]any{"role": "user", "content": "u2"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool-call", "id": "c1", "name": "t", "arguments": "{}"},
			}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": "r1"},
		},
	}
	before := len(payload["messages"].([]any))
	normalizeChatOutbound(payload)
	after := len(payload["messages"].([]any))
	if before != after {
		t.Fatalf("消息数被改变: %d -> %d", before, after)
	}
}

// TestNormalizePreservesTextContent 文本内容必须逐字保留（不得截断/丢字）。
func TestNormalizePreservesTextContent(t *testing.T) {
	texts := []string{
		"普通中文",
		"emoji 🎉🚀 混排",
		"<html><body>标签</body></html>",
		`带"引号"和\反斜杠`,
		"换行\n第二行\n\n空行",
		"",
	}
	for _, want := range texts {
		payload := map[string]any{
			"model": "m",
			"messages": []any{
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": want},
					map[string]any{"type": "reasoning", "text": "思考"},
				}},
			},
		}
		normalizeChatOutbound(payload)
		msg := payload["messages"].([]any)[0].(map[string]any)
		got, _ := msg["content"].(string)
		if got != want {
			t.Errorf("文本被改动:\n  want=%q\n  got =%q", want, got)
		}
	}
}

// TestNormalizePreservesToolArguments 工具参数必须逐字保留（JSON 不能被重写）。
func TestNormalizePreservesToolArguments(t *testing.T) {
	args := `{"path":"F:\\worker\\a.html","content":"<svg viewBox=\"0 0 800 500\"></svg>"}`
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool-call", "id": "c1", "name": "write", "arguments": args},
			}},
		},
	}
	normalizeChatOutbound(payload)
	msg := payload["messages"].([]any)[0].(map[string]any)
	calls := msg["tool_calls"].([]any)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	got, _ := fn["arguments"].(string)

	// 允许键序变化，但解析后必须完全等价
	var wantObj, gotObj any
	if err := json.Unmarshal([]byte(args), &wantObj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got), &gotObj); err != nil {
		t.Fatalf("arguments 不是合法 JSON: %v\n%s", err, got)
	}
	if !reflect.DeepEqual(wantObj, gotObj) {
		t.Errorf("arguments 语义被改动:\n  want=%v\n  got =%v", wantObj, gotObj)
	}
}

// TestNormalizeOnlyTouchesArrayContent 只有 content 是数组时才改动。
func TestNormalizeOnlyTouchesArrayContent(t *testing.T) {
	payload := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "纯文本"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "数组"},
			}},
		},
	}
	normalizeChatOutbound(payload)
	msgs := payload["messages"].([]any)

	// 第 0 条不应被改动
	if s, ok := msgs[0].(map[string]any)["content"].(string); !ok || s != "纯文本" {
		t.Errorf("纯文本消息被改动: %v", msgs[0])
	}
	// 第 1 条应被压平
	if s, ok := msgs[1].(map[string]any)["content"].(string); !ok || s != "数组" {
		t.Errorf("数组消息未被压平: %v", msgs[1])
	}
}
