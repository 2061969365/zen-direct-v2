package main

// 可诊断性转储：把请求、上游原始帧、429 现场落盘，用于事后定责。
//
// 背景：2026-11 一个月里踩了三个彼此独立的上游缺陷（描述字面匹配 429、
// 帧内 null 占位、并行调用漏发 name/id）。每次定位都卡在「看不到上游到底
// 发了什么」，只能靠本地代理 + CDP 驱动客户端复现。生产节点（GitHub
// Actions 里的 Linux 容器）根本没有这个条件。
//
// 原实现有四处写死 Windows 路径：
//
//	F:/worker/zen-direct-v2/incoming/...
//
// 节点全是 Linux，这些写全部静默失败（错误被 `_ =` 吞掉），也就是说
// ZEN_DUMP_INCOMING 在生产环境从未生效过。
//
// 现在统一走这里：
//
//	ZEN_DUMP_DIR=/var/lib/zen/dump   不设 = 完全不转储，零开销
//	ZEN_DUMP_INCOMING=1              入站请求体
//	ZEN_DUMP_UPSTREAM=1              上游原始 SSE 帧（定责关键）
//
// 每文件上限 dumpMaxBytes，超出截断并留标记。文件名含 request-id，
// 便于和客户端报错里的 requestId 对上。

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// dumpMaxBytes 单个转储文件的上限。上游帧可能很大（长上下文 + 多工具），
// 但不该无限增长；超出截断并写标记，保证能看出来是截断而非完整。
const dumpMaxBytes = 2 << 20

var (
	dumpOnce     sync.Once
	dumpDir      string
	dumpIncoming bool
	dumpUpstream bool
)

// initDump 解析转储配置。未设置 ZEN_DUMP_DIR 时全部关闭。
func initDump() {
	dumpOnce.Do(func() {
		dumpDir = strings.TrimSpace(os.Getenv("ZEN_DUMP_DIR"))
		if dumpDir == "" {
			return
		}
		if err := os.MkdirAll(dumpDir, 0o755); err != nil {
			log.Printf("[dump] 无法创建目录 %s: %v，转储关闭", dumpDir, err)
			dumpDir = ""
			return
		}
		dumpIncoming = envOn("ZEN_DUMP_INCOMING")
		dumpUpstream = envOn("ZEN_DUMP_UPSTREAM")
		if dumpIncoming || dumpUpstream {
			log.Printf("[dump] 已启用 dir=%s incoming=%v upstream=%v",
				dumpDir, dumpIncoming, dumpUpstream)
		}
	})
}

// envOn 报告开关是否打开（1/on/true/yes）。
func envOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// dumpEnabled 报告该类别是否需要转储。
func dumpEnabled(upstream bool) bool {
	initDump()
	if dumpDir == "" {
		return false
	}
	if upstream {
		return dumpUpstream
	}
	return dumpIncoming
}

// dumpWrite 落盘一个转储文件。失败只记日志，不影响主流程。
//
// requestID 参与文件名：客户端报错里的 requestId 可以直接对应到文件。
// 同一 request 可能有多个转储（入站/上游/429），用 label 区分。
func dumpWrite(requestID, label string, data []byte) {
	if dumpDir == "" || len(data) == 0 {
		return
	}
	safeReq := sanitizeDumpName(requestID)
	if safeReq == "" {
		safeReq = "unknown"
	}
	name := fmt.Sprintf("%s-%s-%s.bin", time.Now().Format("20060102-150405.000"), safeReq, label)
	path := filepath.Join(dumpDir, name)

	payload := data
	truncated := false
	if len(payload) > dumpMaxBytes {
		payload = payload[:dumpMaxBytes]
		truncated = true
	}
	if truncated {
		payload = append(payload, []byte(fmt.Sprintf(
			"\n\n[网关转储] 原始 %d 字节，已截断到 %d 字节\n",
			len(data), dumpMaxBytes))...)
	}
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		log.Printf("[dump] 写 %s 失败: %v", path, err)
	}
}

// sanitizeDumpName 把 request-id 里不适合做文件名的字符换掉。
func sanitizeDumpName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var sb strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
		if sb.Len() >= 64 {
			break
		}
	}
	return sb.String()
}

// dumpIncomingRequest 转储入站请求体（ZEN_DUMP_INCOMING）。
func dumpIncomingRequest(requestID string, raw []byte) {
	if !dumpEnabled(false) {
		return
	}
	dumpWrite(requestID, "incoming", raw)
}

// dumpUpstreamFrames 转储上游原始 SSE 帧（ZEN_DUMP_UPSTREAM）。
//
// 这是定责的关键：能直接看出上游是「没发 name」还是「发了空 name」、
// 是否断流、id 长什么样。2026-11-25 并行调用漏发 name/id 的缺陷就是靠
// 拿到这种帧才定论的。
func dumpUpstreamFrames(requestID string, raw []byte) {
	if !dumpEnabled(true) {
		return
	}
	dumpWrite(requestID, "upstream", raw)
}

// dump429Scene 转储免费额度 429 时的上游请求体与响应头。
func dump429Scene(requestID string, upBody, respPeek []byte) {
	if !dumpEnabled(false) {
		return
	}
	dumpWrite(requestID, "429-upbody", upBody)
	dumpWrite(requestID, "429-resp", respPeek)
}

// teeDumpReader 在读取上游流的同时把原始字节旁路到 buffer，供流结束后转储。
// 只在上游帧转储开启时才包装（关闭时零开销）。
type teeDumpReader struct {
	source io.Reader
	buf    *bytes.Buffer
	limit  int
}

func (t *teeDumpReader) Read(p []byte) (int, error) {
	n, err := t.source.Read(p)
	if n > 0 && t.buf.Len() < t.limit {
		room := t.limit - t.buf.Len()
		chunk := p[:n]
		if len(chunk) > room {
			chunk = chunk[:room]
		}
		t.buf.Write(chunk)
	}
	return n, err
}

// wrapDumpUpstream 按需包装上游 reader；未开启时原样返回。
// 返回的 finish 在流结束后调用一次即可完成落盘。
func wrapDumpUpstream(requestID string, reader io.Reader) (io.Reader, func()) {
	if !dumpEnabled(true) {
		return reader, func() {}
	}
	tee := &teeDumpReader{source: reader, buf: &bytes.Buffer{}, limit: dumpMaxBytes + 1}
	return tee, func() {
		dumpWrite(requestID, "upstream", tee.buf.Bytes())
	}
}
