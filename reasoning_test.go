package main

import (
	"encoding/json"
	"testing"
)

// TestDecodeChatReasoning 覆盖 Chat 侧 message 级 reasoning 的三种写法。
func TestDecodeChatReasoning(t *testing.T) {
	cases := []struct {
		name      string
		message   map[string]any
		wantText  string
		wantSig   string
		wantEnc   string
		wantCount int
	}{
		{
			name:      "reasoning_content",
			message:   map[string]any{"reasoning_content": "思考中"},
			wantText:  "思考中",
			wantCount: 1,
		},
		{
			name:      "reasoning 别名",
			message:   map[string]any{"reasoning": "别名思考"},
			wantText:  "别名思考",
			wantCount: 1,
		},
		{
			name:      "reasoning_content 优先",
			message:   map[string]any{"reasoning_content": "主", "reasoning": "备"},
			wantText:  "主",
			wantCount: 1,
		},
		{
			name:      "带签名",
			message:   map[string]any{"reasoning_content": "x", "reasoning_signature": "sig123"},
			wantText:  "x",
			wantSig:   "sig123",
			wantCount: 1,
		},
		{
			name:      "thinkingSignature 别名",
			message:   map[string]any{"reasoning_content": "x", "thinkingSignature": "sig456"},
			wantText:  "x",
			wantSig:   "sig456",
			wantCount: 1,
		},
		{
			name:      "只有加密内容",
			message:   map[string]any{"encrypted_content": "enc789"},
			wantEnc:   "enc789",
			wantCount: 1,
		},
		{
			name:      "全空不产生块",
			message:   map[string]any{"reasoning_content": ""},
			wantCount: 0,
		},
		{
			name:      "无相关字段",
			message:   map[string]any{"content": "hi"},
			wantCount: 0,
		},
	}

	for _, c := range cases {
		blocks := decodeChatReasoning(c.message)
		if len(blocks) != c.wantCount {
			t.Errorf("%s: 块数 %d，期望 %d", c.name, len(blocks), c.wantCount)
			continue
		}
		if c.wantCount == 0 {
			continue
		}
		b := blocks[0]
		if b.Kind != "reasoning" {
			t.Errorf("%s: Kind=%q，期望 reasoning", c.name, b.Kind)
		}
		if b.Text != c.wantText {
			t.Errorf("%s: Text=%q，期望 %q", c.name, b.Text, c.wantText)
		}
		if b.Signature != c.wantSig {
			t.Errorf("%s: Signature=%q，期望 %q", c.name, b.Signature, c.wantSig)
		}
		if b.Encrypted != c.wantEnc {
			t.Errorf("%s: Encrypted=%q，期望 %q", c.name, b.Encrypted, c.wantEnc)
		}
	}
}

// TestDecodeResponsesReasoning 覆盖 Responses 的 summary + encrypted_content。
func TestDecodeResponsesReasoning(t *testing.T) {
	cases := []struct {
		name      string
		item      map[string]any
		wantOK    bool
		wantText  string
		wantEnc   string
		wantID    string
	}{
		{
			name: "summary_text",
			item: map[string]any{"type": "reasoning", "id": "rs_1",
				"summary": []any{map[string]any{"type": "summary_text", "text": "摘要"}}},
			wantOK:   true,
			wantText: "摘要",
			wantID:   "rs_1",
		},
		{
			name: "encrypted_content",
			item: map[string]any{"type": "reasoning", "id": "rs_2",
				"encrypted_content": "enc"},
			wantOK:  true,
			wantEnc: "enc",
			wantID:  "rs_2",
		},
		{
			name: "summary 与 encrypted 并存",
			item: map[string]any{"type": "reasoning", "id": "rs_3",
				"summary":           []any{map[string]any{"type": "summary_text", "text": "T"}},
				"encrypted_content": "E"},
			wantOK:   true,
			wantText: "T",
			wantEnc:  "E",
			wantID:   "rs_3",
		},
		{
			name: "content 数组兜底",
			item: map[string]any{"type": "reasoning",
				"content": []any{map[string]any{"type": "text", "text": "C"}}},
			wantOK:   true,
			wantText: "C",
		},
		{
			name:   "全空",
			item:   map[string]any{"type": "reasoning"},
			wantOK: false,
		},
	}

	for _, c := range cases {
		block, ok := decodeResponsesReasoning(c.item)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v，期望 %v", c.name, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if block.Kind != "reasoning" {
			t.Errorf("%s: Kind=%q", c.name, block.Kind)
		}
		if block.Text != c.wantText {
			t.Errorf("%s: Text=%q，期望 %q", c.name, block.Text, c.wantText)
		}
		if block.Encrypted != c.wantEnc {
			t.Errorf("%s: Encrypted=%q，期望 %q", c.name, block.Encrypted, c.wantEnc)
		}
		if block.ID != c.wantID {
			t.Errorf("%s: ID=%q，期望 %q", c.name, block.ID, c.wantID)
		}
	}
}

// TestDecodeAnthropicReasoning 覆盖 thinking 与 redacted_thinking。
func TestDecodeAnthropicReasoning(t *testing.T) {
	cases := []struct {
		name     string
		block    map[string]any
		wantOK   bool
		wantText string
		wantSig  string
		wantEnc  string
	}{
		{
			name:     "thinking 带签名",
			block:    map[string]any{"type": "thinking", "thinking": "想", "signature": "s"},
			wantOK:   true,
			wantText: "想",
			wantSig:  "s",
		},
		{
			name:     "thinking 无签名",
			block:    map[string]any{"type": "thinking", "thinking": "想"},
			wantOK:   true,
			wantText: "想",
		},
		{
			name:    "redacted_thinking",
			block:   map[string]any{"type": "redacted_thinking", "data": "enc"},
			wantOK:  true,
			wantEnc: "enc",
		},
		{
			name:   "thinking 全空",
			block:  map[string]any{"type": "thinking"},
			wantOK: false,
		},
		{
			name:   "redacted 无 data",
			block:  map[string]any{"type": "redacted_thinking"},
			wantOK: false,
		},
	}

	for _, c := range cases {
		block, ok := decodeAnthropicReasoning(c.block)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v，期望 %v", c.name, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if block.Text != c.wantText {
			t.Errorf("%s: Text=%q，期望 %q", c.name, block.Text, c.wantText)
		}
		if block.Signature != c.wantSig {
			t.Errorf("%s: Signature=%q，期望 %q", c.name, block.Signature, c.wantSig)
		}
		if block.Encrypted != c.wantEnc {
			t.Errorf("%s: Encrypted=%q，期望 %q", c.name, block.Encrypted, c.wantEnc)
		}
	}
}

// TestEncodeResponsesReasoningInput 关键约束：无 id 且无加密内容的块不得回放。
func TestEncodeResponsesReasoningInput(t *testing.T) {
	cases := []struct {
		name   string
		block  bridgeBlock
		wantOK bool
	}{
		{"有 id", bridgeBlock{Kind: "reasoning", Text: "t", ID: "rs_1"}, true},
		{"有加密内容", bridgeBlock{Kind: "reasoning", Encrypted: "e"}, true},
		{"纯文本无 id", bridgeBlock{Kind: "reasoning", Text: "t"}, false},
		{"全空", bridgeBlock{Kind: "reasoning"}, false},
	}
	for _, c := range cases {
		item, ok := encodeResponsesReasoningInput(c.block)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v，期望 %v", c.name, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if asStr(item["type"]) != "reasoning" {
			t.Errorf("%s: type=%v", c.name, item["type"])
		}
		if c.block.ID != "" && asStr(item["id"]) != c.block.ID {
			t.Errorf("%s: id 丢失", c.name)
		}
		if c.block.Encrypted != "" && asStr(item["encrypted_content"]) != c.block.Encrypted {
			t.Errorf("%s: encrypted_content 丢失", c.name)
		}
	}
}

// TestBridgeReasoningText 多块合并；纯加密块用占位符。
func TestBridgeReasoningText(t *testing.T) {
	// 无块
	if _, ok := bridgeReasoningText(nil); ok {
		t.Error("nil 应返回 ok=false")
	}

	// 单块
	text, ok := bridgeReasoningText([]bridgeBlock{{Kind: "reasoning", Text: "A"}})
	if !ok || text != "A" {
		t.Errorf("单块: %q ok=%v", text, ok)
	}

	// 多块拼接
	text, ok = bridgeReasoningText([]bridgeBlock{
		{Kind: "reasoning", Text: "A"},
		{Kind: "reasoning", Text: "B"},
	})
	if !ok || text != "AB" {
		t.Errorf("多块: %q", text)
	}

	// 纯加密块 → 占位符
	text, ok = bridgeReasoningText([]bridgeBlock{{Kind: "reasoning", Encrypted: "e"}})
	if !ok || text != "[encrypted reasoning]" {
		t.Errorf("加密块: %q", text)
	}

	// 非 reasoning 块被忽略
	text, ok = bridgeReasoningText([]bridgeBlock{
		{Kind: "text", Text: "忽略"},
		{Kind: "reasoning", Text: "R"},
	})
	if !ok || text != "R" {
		t.Errorf("混合块: %q", text)
	}
}

// TestBridgeReasoningSignature 取最后一个带签名的块。
func TestBridgeReasoningSignature(t *testing.T) {
	blocks := []bridgeBlock{
		{Kind: "reasoning", Text: "A", Signature: "s1"},
		{Kind: "reasoning", Text: "B", Signature: "s2"},
		{Kind: "reasoning", Text: "C"},
	}
	if got := bridgeReasoningSignature(blocks); got != "s2" {
		t.Errorf("应取最后一个签名 s2，实际 %q", got)
	}
	if got := bridgeReasoningSignature(nil); got != "" {
		t.Errorf("nil 应为空，实际 %q", got)
	}
}

// TestApplyChatReasoning 写回 Chat 的 message 级字段。
func TestApplyChatReasoning(t *testing.T) {
	msg := map[string]any{"role": "assistant", "content": "hi"}
	applyChatReasoning(msg, []bridgeBlock{
		{Kind: "reasoning", Text: "思考", Signature: "sig"},
	})
	if asStr(msg["reasoning_content"]) != "思考" {
		t.Errorf("reasoning_content 不对: %v", msg["reasoning_content"])
	}
	if asStr(msg["reasoning_signature"]) != "sig" {
		t.Errorf("reasoning_signature 不对: %v", msg["reasoning_signature"])
	}

	// 空块不写键
	msg2 := map[string]any{"role": "assistant"}
	applyChatReasoning(msg2, nil)
	if _, exists := msg2["reasoning_content"]; exists {
		t.Error("空块不应写 reasoning_content")
	}
}

// TestEncodeAnthropicReasoning 有文本用 thinking，纯加密用 redacted_thinking。
func TestEncodeAnthropicReasoning(t *testing.T) {
	// 有文本
	item, ok := encodeAnthropicReasoning(bridgeBlock{Kind: "reasoning", Text: "想", Signature: "s"})
	if !ok || asStr(item["type"]) != "thinking" {
		t.Errorf("有文本应用 thinking: %v", item)
	}
	if asStr(item["signature"]) != "s" {
		t.Errorf("签名丢失")
	}

	// 纯加密
	item, ok = encodeAnthropicReasoning(bridgeBlock{Kind: "reasoning", Encrypted: "e"})
	if !ok || asStr(item["type"]) != "redacted_thinking" {
		t.Errorf("纯加密应用 redacted_thinking: %v", item)
	}
	if asStr(item["data"]) != "e" {
		t.Errorf("data 丢失")
	}

	// 全空
	if _, ok := encodeAnthropicReasoning(bridgeBlock{Kind: "reasoning"}); ok {
		t.Error("全空应返回 ok=false")
	}
}

// TestValidateReasoningBlock 校验规则。
func TestValidateReasoningBlock(t *testing.T) {
	if err := validateReasoningBlock(bridgeBlock{Kind: "reasoning", Text: "t"}); err != nil {
		t.Errorf("有文本应通过: %v", err)
	}
	if err := validateReasoningBlock(bridgeBlock{Kind: "reasoning", Encrypted: "e"}); err != nil {
		t.Errorf("有加密内容应通过: %v", err)
	}
	if err := validateReasoningBlock(bridgeBlock{Kind: "reasoning"}); err == nil {
		t.Error("全空应失败")
	}
	if err := validateReasoningBlock(bridgeBlock{Kind: "text", Text: "t"}); err == nil {
		t.Error("非 reasoning 应失败")
	}
}

// TestDecodeOpenAIContentReasoningBlock content 数组里的 reasoning 块被识别。
func TestDecodeOpenAIContentReasoningBlock(t *testing.T) {
	content := []any{
		map[string]any{"type": "text", "text": "hi"},
		map[string]any{"type": "reasoning", "text": "想",
			"thinkingSignature": "[{\"format\":\"openai-responses-v1\"}]"},
		map[string]any{"type": "tool-call", "id": "c1", "name": "write", "arguments": "{}"},
	}
	blocks, err := decodeOpenAIBlocksChecked(content)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if len(blocks) != 3 {
		t.Fatalf("应 3 个块，实际 %d: %v", len(blocks), blocks)
	}
	if blocks[1].Kind != "reasoning" {
		t.Errorf("块 1 应是 reasoning，实际 %q", blocks[1].Kind)
	}
	if blocks[1].Text != "想" {
		t.Errorf("reasoning 文本丢失: %q", blocks[1].Text)
	}
	if blocks[1].Signature == "" {
		t.Error("thinkingSignature 丢失")
	}
	if blocks[2].Kind != "tool_call" {
		t.Errorf("块 2 应是 tool_call，实际 %q", blocks[2].Kind)
	}
	if blocks[2].ID != "c1" || blocks[2].Name != "write" {
		t.Errorf("tool_call 字段丢失: %v", blocks[2])
	}
}

// TestReasoningSurvivesJSONRoundTrip 加密内容原样透传，不被破坏。
func TestReasoningSurvivesJSONRoundTrip(t *testing.T) {
	sig := `[{"data":"rt1.0.pBTHwQ5hlHhBhX0t","format":"openai-responses-v1","id":"rs_01a24e64","index":0,"type":"reasoning.encrypted"}]`
	part := map[string]any{
		"type": "reasoning", "text": "", "thinkingSignature": sig,
	}
	block, ok := decodeReasoningPart(part)
	if !ok {
		t.Fatal("应解出块")
	}
	if block.Signature != sig {
		t.Fatalf("签名被破坏:\n  want=%s\n  got =%s", sig, block.Signature)
	}

	// 写回 Chat 后签名仍完整
	msg := map[string]any{}
	applyChatReasoning(msg, []bridgeBlock{block})
	encoded, _ := json.Marshal(msg)
	var back map[string]any
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatal(err)
	}
	if asStr(back["reasoning_signature"]) != sig {
		t.Fatalf("往返后签名丢失:\n%s", encoded)
	}
}
