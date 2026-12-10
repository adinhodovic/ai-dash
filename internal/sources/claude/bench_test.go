package claude

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adinhodovic/ai-dash/internal/sources/shared"
)

// benchTranscriptBytes sizes the synthetic transcript. Override with
// AIDASH_BENCH_MB to profile against something closer to a long session.
func benchTranscriptBytes() int64 {
	if mb, err := strconv.Atoi(os.Getenv("AIDASH_BENCH_MB")); err == nil && mb > 0 {
		return int64(mb) << 20
	}
	return 64 << 20
}

// syntheticTurn writes one turn in the shape Claude Code records: a user
// prompt, an assistant response split into a line per content block, and a
// tool result that is repeated in toolUseResult, which is what makes long
// transcripts large.
func syntheticTurn(w *bufio.Writer, turn int, resultBytes int) error {
	ts := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(turn) * time.Second)
	base := map[string]any{
		"isSidechain": false,
		"userType":    "external",
		"cwd":         "/tmp/demo",
		"sessionId":   "sess-bench",
		"version":     "2.0.0",
		"gitBranch":   "main",
		"slug":        "bench-session",
	}
	line := func(i int, fields map[string]any) error {
		for k, v := range base {
			fields[k] = v
		}
		fields["timestamp"] = ts.Format(time.RFC3339Nano)
		fields["uuid"] = fmt.Sprintf("uuid-%d-%d", turn, i)
		switch {
		case i > 0:
			fields["parentUuid"] = fmt.Sprintf("uuid-%d-%d", turn, i-1)
		case turn > 0:
			fields["parentUuid"] = fmt.Sprintf("uuid-%d-3", turn-1)
		default:
			fields["parentUuid"] = nil
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		if _, err := w.Write(raw); err != nil {
			return err
		}
		return w.WriteByte('\n')
	}

	msgID := fmt.Sprintf("msg_%08d", turn)
	usage := map[string]any{
		"input_tokens":                3,
		"cache_creation_input_tokens": 1200,
		"cache_read_input_tokens":     40000,
		"output_tokens":               250,
	}
	result := strings.Repeat("output line from a tool call\n", resultBytes/29+1)[:resultBytes]
	toolID := fmt.Sprintf("toolu_%08d", turn)

	lines := []map[string]any{
		{"type": "user", "message": map[string]any{
			"role": "user", "content": fmt.Sprintf("please run step %d", turn),
		}},
		{"type": "assistant", "requestId": "req_" + msgID, "message": map[string]any{
			"id": msgID, "role": "assistant", "model": "claude-opus-4-5",
			"content":     []any{map[string]any{"type": "text", "text": "Running it now."}},
			"stop_reason": nil, "usage": usage,
		}},
		{"type": "assistant", "requestId": "req_" + msgID, "message": map[string]any{
			"id": msgID, "role": "assistant", "model": "claude-opus-4-5",
			"content": []any{map[string]any{
				"type": "tool_use", "id": toolID, "name": "Bash",
				"input": map[string]any{"command": "make test"},
			}},
			"stop_reason": "tool_use", "usage": usage,
		}},
		{
			"type": "user",
			"message": map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": toolID, "content": result,
			}}},
			"toolUseResult": map[string]any{"stdout": result, "stderr": "", "interrupted": false},
		},
	}
	for i, l := range lines {
		if err := line(i, l); err != nil {
			return err
		}
	}
	return nil
}

// writeSyntheticTranscript appends turns to path until it holds at least
// target bytes, starting from turn, and returns the next turn number.
func writeSyntheticTranscript(tb testing.TB, path string, turn int, target int64) int {
	tb.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		tb.Fatal(err)
	}
	w := bufio.NewWriterSize(file, 1<<20)
	var written int64
	for written < target {
		// Tool results range from a few hundred bytes to ~200 KB.
		size := 300 + (turn*7919)%(200<<10)
		if err := syntheticTurn(w, turn, size); err != nil {
			tb.Fatal(err)
		}
		written += int64(size)*2 + 2000
		turn++
	}
	if err := w.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := file.Close(); err != nil {
		tb.Fatal(err)
	}
	return turn
}

func syntheticProject(tb testing.TB) (root, path string) {
	tb.Helper()
	root = tb.TempDir()
	dir := filepath.Join(root, "-tmp-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	return root, filepath.Join(dir, "sess-bench.jsonl")
}

// BenchmarkParseLargeTranscript is a cold parse: no cache, whole file.
func BenchmarkParseLargeTranscript(b *testing.B) {
	root, path := syntheticProject(b)
	writeSyntheticTranscript(b, path, 0, benchTranscriptBytes())
	files, err := discoverTranscripts(root)
	if err != nil || len(files) != 1 {
		b.Fatalf("files=%d err=%v", len(files), err)
	}
	b.SetBytes(files[0].Size)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		importTranscriptSessions(nil, files)
	}
}

// BenchmarkPollGrowingTranscript is one dashboard poll while a session is
// running: a few turns are appended to a large transcript between polls.
func BenchmarkPollGrowingTranscript(b *testing.B) {
	root, path := syntheticProject(b)
	turn := writeSyntheticTranscript(b, path, 0, benchTranscriptBytes())
	cache, err := shared.OpenCache(filepath.Join(b.TempDir(), "sessions.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = cache.Close() })
	files, err := discoverTranscripts(root)
	if err != nil {
		b.Fatal(err)
	}
	importTranscriptSessions(cache, files)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		turn = writeSyntheticTranscript(b, path, turn, 64<<10)
		b.StartTimer()
		files, err := discoverTranscripts(root)
		if err != nil {
			b.Fatal(err)
		}
		importTranscriptSessions(cache, files)
	}
}
