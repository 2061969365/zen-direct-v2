package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// resetDump 重置包的 once 状态，让每个测试能重新读环境变量。
func resetDump(t *testing.T, dir string) {
	t.Helper()
	dumpOnce = sync.Once{}
	dumpDir, dumpIncoming, dumpUpstream = "", false, false
	t.Setenv("ZEN_DUMP_DIR", dir)
	t.Cleanup(func() {
		dumpOnce = sync.Once{}
		dumpDir, dumpIncoming, dumpUpstream = "", false, false
	})
}

// TestDumpDisabledWithoutDir 未设 ZEN_DUMP_DIR 时完全不转储。
func TestDumpDisabledWithoutDir(t *testing.T) {
	t.Setenv("ZEN_DUMP_DIR", "")
	resetDump(t, "")
	dumpWrite("req1", "incoming", []byte("x"))
	if dumpEnabled(false) || dumpEnabled(true) {
		t.Fatal("未设目录时不该启用")
	}
}

// TestDumpIncomingRequest 开启后落盘入站请求，文件名含 request-id。
func TestDumpIncomingRequest(t *testing.T) {
	dir := t.TempDir()
	resetDump(t, dir)
	t.Setenv("ZEN_DUMP_INCOMING", "1")
	dumpIncomingRequest("req-abc-123", []byte(`{"model":"m"}`))
	files, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
	if len(files) != 1 {
		t.Fatalf("应有 1 个转储文件，实际 %d", len(files))
	}
	if !strings.Contains(filepath.Base(files[0]), "req-abc-123") {
		t.Fatalf("文件名应含 request-id: %s", files[0])
	}
	data, _ := os.ReadFile(files[0])
	if string(data) != `{"model":"m"}` {
		t.Fatalf("内容不对: %s", data)
	}
}

// TestDumpUpstreamFrames 上游帧转储能拿到原始 SSE 字节。
func TestDumpUpstreamFrames(t *testing.T) {
	dir := t.TempDir()
	resetDump(t, dir)
	t.Setenv("ZEN_DUMP_UPSTREAM", "1")
	raw := []byte("data: {\"choices\":[]}\n\ndata: [DONE]\n\n")
	reader, finish := wrapDumpUpstream("req-up-1", bytes.NewReader(raw))
	buf := make([]byte, 128)
	n, _ := reader.Read(buf)
	if n != len(raw) {
		t.Fatalf("没读全: %d", n)
	}
	finish()
	files, _ := filepath.Glob(filepath.Join(dir, "*upstream*.bin"))
	if len(files) != 1 {
		t.Fatalf("应有上游转储文件，实际 %d", len(files))
	}
	data, _ := os.ReadFile(files[0])
	if string(data) != string(raw) {
		t.Fatalf("上游帧内容不对: %q", data)
	}
}

// TestDumpTruncatesOversize 超过上限时截断并留标记。
func TestDumpTruncatesOversize(t *testing.T) {
	dir := t.TempDir()
	resetDump(t, dir)
	t.Setenv("ZEN_DUMP_INCOMING", "1")
	big := bytes.Repeat([]byte("a"), dumpMaxBytes+1024)
	dumpIncomingRequest("req-big", big)
	files, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
	if len(files) != 1 {
		t.Fatalf("应有转储文件")
	}
	data, _ := os.ReadFile(files[0])
	if len(data) > dumpMaxBytes+512 {
		t.Fatalf("未截断: %d 字节", len(data))
	}
	if !strings.Contains(string(data), "已截断") {
		t.Fatalf("缺截断标记")
	}
}

// TestDumpSanitizesRequestID request-id 里的非法字符被替换，防路径穿越。
func TestDumpSanitizesRequestID(t *testing.T) {
	dir := t.TempDir()
	resetDump(t, dir)
	t.Setenv("ZEN_DUMP_INCOMING", "1")
	dumpIncomingRequest("../../etc/passwd", []byte("x"))
	files, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
	if len(files) != 1 {
		t.Fatalf("应落在指定目录内")
	}
	if strings.Contains(filepath.Base(files[0]), "..") {
		t.Fatalf("文件名不该含 ..: %s", files[0])
	}
}

// TestDumpDisabledDoesNotWrap 关闭时 wrap 返回原 reader，不产生转储。
func TestDumpDisabledDoesNotWrap(t *testing.T) {
	dir := t.TempDir()
	resetDump(t, dir)
	t.Setenv("ZEN_DUMP_UPSTREAM", "")
	raw := []byte("data: [DONE]\n\n")
	reader, finish := wrapDumpUpstream("r", bytes.NewReader(raw))
	finish()
	if _, ok := reader.(*teeDumpReader); ok {
		t.Fatal("关闭时不该包装 reader")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
	if len(files) != 0 {
		t.Fatalf("关闭时不该产生文件，实际 %d", len(files))
	}
}
