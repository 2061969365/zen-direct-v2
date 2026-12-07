package main

// reasoning 块的跨协议编解码。
//
// 背景：新一代 agent 客户端（DSH / Claude Code / ZCode）把模型的思考内容
// 与工具调用一起放在 assistant 的 content 数组里，并且带**签名**用于下一轮
// 回放校验：
//
//	Chat      {"type":"reasoning","text":"...","thinkingSignature":"..."}
//	          或 message 级 reasoning_content + reasoning_signature
//	Anthropic {"type":"thinking","thinking":"...","signature":"..."}
//	          以及 redacted_thinking（只有加密内容）
//	Responses {"type":"reasoning","summary":[...],"encrypted_content":"...","id":"rs_..."}
//
// 三种协议的语义不同但结构可以归一：
//
//	Kind="reasoning"
//	  Text       可见的思考文本（可能为空）
//	  Signature  签名（Chat 的 reasoning_signature / Anthropic 的 signature）
//	  Encrypted  加密内容（Anthropic redacted_thinking 的 data / Responses 的 encrypted_content）
//	  ID         上游给的 reasoning item id（Responses 的 rs_*，回放必须带上）
//
// 我们此前把 reasoning 一律丢弃，导致两类问题：
//   1. 客户端回放时上游校验签名失败（DSH 的 openai-responses-v1 签名）
//   2. 跨协议转换后思考上下文丢失
//
// 本文件只做**编解码**，不改动既有转换链路的判定逻辑；由调用方决定是否使用。

import (
	"fmt"
	"strings"
)

// decodeChatReasoning 读取 Chat 消息级的 reasoning。
//
// 优先级：reasoning_content 优先于 reasoning（后者是部分客户端的别名）。
// 空字符串视为「字段存在但无内容」，不产生块（避免向下游发送空 reasoning）。
func decodeChatReasoning(message map[string]any) []bridgeBlock {
	text := ""
	if v, ok := message["reasoning_content"].(string); ok {
		text = v
	} else if v, ok := message["reasoning"].(string); ok {
		text = v
	}
	signature := jsFirstString(
		jsStringAt(message, "reasoning_signature"),
		jsStringAt(message, "thinkingSignature"),
	)
	encrypted := jsStringAt(message, "encrypted_content")
	id := jsStringAt(message, "reasoning_id")

	if text == "" && signature == "" && encrypted == "" {
		return nil
	}
	return []bridgeBlock{{
		Kind:      "reasoning",
		Text:      text,
		Signature: signature,
		Encrypted: encrypted,
		ID:        id,
	}}
}

// decodeResponsesReasoning 把 Responses 的 reasoning item 折成一个块。
//
// summary 是可见摘要数组（元素形如 {"type":"summary_text","text":"..."}）；
// encrypted_content 是加密正文。两者都为空则该 item 无意义，返回 ok=false。
func decodeResponsesReasoning(item map[string]any) (bridgeBlock, bool) {
	var text strings.Builder
	for _, raw := range asArr(item["summary"]) {
		part := asMap(raw)
		if asStr(part["type"]) != "summary_text" {
			continue
		}
		text.WriteString(asStr(part["text"]))
	}
	// 部分客户端直接把 content 数组放在 reasoning item 上。
	if text.Len() == 0 {
		for _, raw := range asArr(item["content"]) {
			part := asMap(raw)
			if t := asStr(part["text"]); t != "" {
				text.WriteString(t)
			}
		}
	}
	encrypted := asStr(item["encrypted_content"])
	if text.Len() == 0 && encrypted == "" {
		return bridgeBlock{}, false
	}
	return bridgeBlock{
		Kind:      "reasoning",
		Text:      text.String(),
		Encrypted: encrypted,
		ID:        asStr(item["id"]),
	}, true
}

// decodeAnthropicReasoning 把 Anthropic 的 thinking / redacted_thinking 折成块。
//
// thinking 块带可见文本与 signature；redacted_thinking 只有 data（加密）。
func decodeAnthropicReasoning(block map[string]any) (bridgeBlock, bool) {
	switch asStr(block["type"]) {
	case "thinking":
		text := asStr(block["thinking"])
		signature := asStr(block["signature"])
		if text == "" && signature == "" {
			return bridgeBlock{}, false
		}
		return bridgeBlock{
			Kind:      "reasoning",
			Text:      text,
			Signature: signature,
		}, true
	case "redacted_thinking":
		data := asStr(block["data"])
		if data == "" {
			return bridgeBlock{}, false
		}
		return bridgeBlock{
			Kind:      "reasoning",
			Encrypted: data,
		}, true
	}
	return bridgeBlock{}, false
}

// encodeResponsesReasoningInput 把 reasoning 块渲染成 Responses 的 input 项。
//
// 关键约束（OpenAI Responses 规范）：
//   - 只有加密内容、没有 id 的块**不能**作为 input 回放（上游无法识别来源）
//   - 有 id 时回放必须带上同一个 id，否则上游视为新的 reasoning 项
//
// 返回 ok=false 表示该块不该出现在 input 里。
func encodeResponsesReasoningInput(block bridgeBlock) (map[string]any, bool) {
	if block.ID == "" && block.Encrypted == "" {
		return nil, false
	}
	return encodeResponsesReasoning(block, false), true
}

// encodeResponsesReasoning 把块渲染成 Responses 的 reasoning item。
// completed=true 时输出完整形态（含 summary 与 encrypted_content）。
func encodeResponsesReasoning(block bridgeBlock, completed bool) map[string]any {
	item := map[string]any{"type": "reasoning"}
	if block.ID != "" {
		item["id"] = block.ID
	}
	summary := []any{}
	if block.Text != "" {
		summary = append(summary, map[string]any{
			"type": "summary_text", "text": block.Text,
		})
	}
	item["summary"] = summary
	if block.Encrypted != "" {
		item["encrypted_content"] = block.Encrypted
	}
	if completed {
		item["status"] = "completed"
	}
	return item
}

// bridgeReasoningText 把若干 reasoning 块合并成 Chat 侧的单一文本。
//
// Chat 协议一轮 assistant 只有一个 reasoning_content 字符串，多个块必须拼接。
// 只带加密内容的块用占位符表示（否则拼接结果里会缺一段，看起来像丢内容）。
// ok=false 表示没有任何块。
func bridgeReasoningText(blocks []bridgeBlock) (string, bool) {
	if len(blocks) == 0 {
		return "", false
	}
	var sb strings.Builder
	for _, block := range blocks {
		if block.Kind != "reasoning" {
			continue
		}
		switch {
		case block.Text != "":
			sb.WriteString(block.Text)
		case block.Encrypted != "":
			// 只有加密内容：Chat 装不下，用占位符保证块数可见。
			sb.WriteString("[encrypted reasoning]")
		}
	}
	if sb.Len() == 0 {
		return "", false
	}
	return sb.String(), true
}

// bridgeReasoningSignature 返回最后一个带签名的 reasoning 块的签名。
//
// Chat 侧只保留一个签名（reasoning_signature），多块时取最后一块——与上游
// 「签名绑定最近一次完整思考」的语义一致。
func bridgeReasoningSignature(blocks []bridgeBlock) string {
	for i := len(blocks) - 1; i >= 0; i-- {
		if blocks[i].Kind != "reasoning" {
			continue
		}
		if signature := blocks[i].Signature; signature != "" {
			return signature
		}
	}
	return ""
}

// bridgeReasoningEncrypted 返回第一个带加密内容的 reasoning 块的内容。
func bridgeReasoningEncrypted(blocks []bridgeBlock) string {
	for _, block := range blocks {
		if block.Kind == "reasoning" && block.Encrypted != "" {
			return block.Encrypted
		}
	}
	return ""
}

// isReasoningBlock 报告块是否是 reasoning。
func isReasoningBlock(block bridgeBlock) bool {
	return block.Kind == "reasoning"
}

// reasoningBlocks 过滤出 reasoning 块。
func reasoningBlocks(blocks []bridgeBlock) []bridgeBlock {
	var out []bridgeBlock
	for _, block := range blocks {
		if isReasoningBlock(block) {
			out = append(out, block)
		}
	}
	return out
}

// applyChatReasoning 把 reasoning 块写回 Chat 消息的 message 级字段。
//
// 按 Chat 协议惯例：
//   - 文本 → reasoning_content
//   - 签名 → reasoning_signature
//   - 加密内容 → encrypted_content（部分上游接受）
//
// 全部为空时不写任何键，保持请求体干净。
func applyChatReasoning(message map[string]any, blocks []bridgeBlock) {
	reasoning := reasoningBlocks(blocks)
	if len(reasoning) == 0 {
		return
	}
	if text, ok := bridgeReasoningText(reasoning); ok {
		message["reasoning_content"] = text
	}
	if signature := bridgeReasoningSignature(reasoning); signature != "" {
		message["reasoning_signature"] = signature
	}
	if encrypted := bridgeReasoningEncrypted(reasoning); encrypted != "" {
		message["encrypted_content"] = encrypted
	}
}

// encodeAnthropicReasoning 把块渲染成 Anthropic 的 thinking / redacted_thinking。
//
// 有加密内容且无可见文本时用 redacted_thinking（data 字段）；
// 否则用 thinking（thinking + signature）。
func encodeAnthropicReasoning(block bridgeBlock) (map[string]any, bool) {
	if block.Text == "" && block.Encrypted == "" {
		return nil, false
	}
	if block.Text == "" && block.Encrypted != "" {
		return map[string]any{
			"type": "redacted_thinking",
			"data": block.Encrypted,
		}, true
	}
	out := map[string]any{
		"type":     "thinking",
		"thinking": block.Text,
	}
	if block.Signature != "" {
		out["signature"] = block.Signature
	}
	return out, true
}

// validateReasoningBlock 校验块内部一致性，便于在出口做断言。
//
// 规则：Kind 必须是 reasoning；不能既无文本又无加密内容；
// Chat 的签名只在有文本时有意义（纯加密块用 encrypted_content 承载）。
func validateReasoningBlock(block bridgeBlock) error {
	if block.Kind != "reasoning" {
		return fmt.Errorf("block is not reasoning")
	}
	if block.Text == "" && block.Encrypted == "" {
		return fmt.Errorf("reasoning block has neither text nor encrypted content")
	}
	return nil
}

// decodeReasoningPart 从 content 数组里的单个块解析 reasoning。
//
// 兼容三种写法：
//
//	{"type":"reasoning","text":"...","thinkingSignature":"..."}       Chat / DSH
//	{"type":"thinking","thinking":"...","signature":"..."}           Anthropic
//	{"type":"redacted_thinking","data":"..."}                        Anthropic 加密
func decodeReasoningPart(part map[string]any) (bridgeBlock, bool) {
	if block, ok := decodeAnthropicReasoning(part); ok {
		return block, true
	}
	text := jsFirstString(jsStringAt(part, "text"), jsStringAt(part, "thinking"))
	signature := jsFirstString(
		jsStringAt(part, "thinkingSignature"),
		jsStringAt(part, "signature"),
		jsStringAt(part, "reasoning_signature"),
	)
	encrypted := jsFirstString(
		jsStringAt(part, "encrypted_content"),
		jsStringAt(part, "data"),
	)
	id := jsStringAt(part, "id")
	if text == "" && signature == "" && encrypted == "" {
		return bridgeBlock{}, false
	}
	return bridgeBlock{
		Kind:      "reasoning",
		Text:      text,
		Signature: signature,
		Encrypted: encrypted,
		ID:        id,
	}, true
}

// decodeToolCallPart 把 content 数组里的 tool-call 块转成 block。
func decodeToolCallPart(part map[string]any) bridgeBlock {
	return bridgeBlock{
		Kind:      "tool_call",
		ID:        jsFirstString(jsStringAt(part, "id"), jsStringAt(part, "call_id")),
		Name:      jsFirstString(jsStringAt(part, "name"), jsStringAt(part, "toolName")),
		Arguments: jsFirstString(jsStringAt(part, "arguments"), jsStringAt(part, "input")),
	}
}
