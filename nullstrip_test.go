package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// frameWithNulls 是上游的典型纯文本帧：可选字段全是 null 占位。
const frameWithNulls = `{"id":"chatcmpl-x","object":"chat.completion.chunk","choices":[{"index":0,"finish_reason":null,"logprobs":null,"delta":{"role":"assistant","content":"hi","reasoning_content":null,"tool_calls":null}}]}`

// TestStripNullDeltaRemovesToolCalls 决定性用例：tool_calls:null 必须删掉。
func TestStripNullDeltaRemovesToolCalls(t *testing.T) {
	out := stripNullDeltaFields([]byte(frameWithNulls))
	if strings.Contains(string(out), `"tool_calls"`) {
		t.Fatalf("tool_calls:null 没删掉（客户端会误判成工具调用帧）：%s", out)
	}
	if strings.Contains(string(out), `"reasoning_content":null`) {
		t.Fatalf("reasoning_content:null 没删掉：%s", out)
	}
	if strings.Contains(string(out), `"logprobs":null`) {
		t.Fatalf("logprobs:null 没删掉：%s", out)
	}
	// 有值的字段必须保留
	if !strings.Contains(string(out), `"content":"hi"`) {
		t.Fatalf("content 被误删：%s", out)
	}
	if !strings.Contains(string(out), `"role":"assistant"`) {
		t.Fatalf("role 被误删：%s", out)
	}
}

// TestStripNullKeepsFinishReason finish_reason:null 是规范占位，必须保留。
func TestStripNullKeepsFinishReason(t *testing.T) {
	out := stripNullDeltaFields([]byte(frameWithNulls))
	if !strings.Contains(string(out), `"finish_reason":null`) {
		t.Fatalf("finish_reason:null 不该删（客户端靠它判断流未结束）：%s", out)
	}
}

// TestStripNullKeepsToolCallArray 真正带工具调用的帧不能动。
func TestStripNullKeepsToolCallArray(t *testing.T) {
	frame := `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"Bash","arguments":""}}]}}]}`
	out := stripNullDeltaFields([]byte(frame))
	if !strings.Contains(string(out), `"name":"Bash"`) {
		t.Fatalf("工具调用帧被破坏：%s", out)
	}
	if !strings.Contains(string(out), `"tool_calls":[`) {
		t.Fatalf("tool_calls 数组被破坏：%s", out)
	}
}

// TestStripNullNoopWhenClean 没有 null 时字节不变。
func TestStripNullNoopWhenClean(t *testing.T) {
	frame := []byte(`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`)
	out := stripNullDeltaFields(frame)
	if string(out) != string(frame) {
		t.Fatalf("无 null 时应原样返回")
	}
}

// TestStripNullIgnoresNonJSON 非 JSON 帧不动。
func TestStripNullIgnoresNonJSON(t *testing.T) {
	for _, frame := range []string{"data: [DONE]", "event: ping", "", `{"a":`} {
		out := stripNullDeltaFields([]byte(frame))
		if string(out) != frame {
			t.Fatalf("非 JSON 帧被改动：%q -> %q", frame, out)
		}
	}
}

// TestStripNullModeOff ZEN_STRIP_NULL=0 时不清理。
func TestStripNullModeOff(t *testing.T) {
	t.Setenv("ZEN_STRIP_NULL", "0")
	out := stripNullDeltaFields([]byte(frameWithNulls))
	if !strings.Contains(string(out), `"tool_calls":null`) {
		t.Fatalf("开关关闭时不该清理：%s", out)
	}
}

// TestTrimDataLineNulls 透传路径：保留 data: 前缀与换行。
func TestTrimDataLineNulls(t *testing.T) {
	line := []byte("data: " + frameWithNulls + "\n\n")
	out := trimDataLineNulls(line)
	if !strings.HasPrefix(string(out), "data: ") {
		t.Fatalf("data: 前缀丢了：%q", out)
	}
	if !strings.HasSuffix(string(out), "\n\n") {
		t.Fatalf("帧分隔丢了：%q", out)
	}
	if strings.Contains(string(out), `"tool_calls"`) {
		t.Fatalf("tool_calls:null 没删：%s", out)
	}
	// [DONE] 与非 data 行原样
	for _, raw := range []string{"data: [DONE]\n\n", "event: ping\n\n", "\n"} {
		if got := trimDataLineNulls([]byte(raw)); string(got) != raw {
			t.Errorf("原样行被改动：%q -> %q", raw, got)
		}
	}
}

// TestStripNullMessageFields 非流式：message 上的 null 字段。
func TestStripNullMessageFields(t *testing.T) {
	payload := map[string]any{"choices": []any{map[string]any{
		"index": 0, "logprobs": nil,
		"message": map[string]any{
			"role": "assistant", "content": "hi",
			"reasoning_content": nil, "tool_calls": nil,
		},
	}}}
	if n := stripNullMessageFields(payload); n != 3 {
		t.Fatalf("应清理 3 个 null（logprobs/reasoning_content/tool_calls），实际 %d", n)
	}
	choice := asMap(asArr(payload["choices"])[0])
	message := asMap(choice["message"])
	if _, exists := message["tool_calls"]; exists {
		t.Fatal("tool_calls 应被删除")
	}
	if asStr(message["content"]) != "hi" {
		t.Fatal("content 被误删")
	}
	if _, exists := choice["logprobs"]; exists {
		t.Fatal("logprobs 应被删除")
	}
}

// TestStreamFrameNoNullAfterPipeline 端到端：走 rewriteFrame 后不应再有 tool_calls:null。
func TestStreamFrameNoNullAfterPipeline(t *testing.T) {
	renames := testRenames("Bash", ClientToolWireName("Bash", nil))
	line := "data: " + frameWithNulls + "\n\n"
	out := string(readRenamed(t, line+"data: [DONE]\n\n", FmtChat, renames))
	if strings.Contains(out, `"tool_calls":null`) {
		t.Fatalf("流水线输出仍含 tool_calls:null：\n%s", out)
	}
}

var _ = json.Marshal
