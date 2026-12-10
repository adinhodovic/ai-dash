package claude

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adinhodovic/ai-dash/internal/session"
	"github.com/adinhodovic/ai-dash/internal/sources/shared"
)

// resumeFixture is a transcript, a cache, and the two ways of reading it: a
// poll through the cache, which resumes, and a cold parse to compare against.
type resumeFixture struct {
	t     *testing.T
	root  string
	path  string
	cache *shared.Cache
	turn  int
}

func newResumeFixture(t *testing.T) *resumeFixture {
	t.Helper()
	keepResumeState(t)
	root, path := syntheticProject(t)
	cache, err := shared.OpenCache(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return &resumeFixture{t: t, root: root, path: path, cache: cache}
}

// keepResumeState stores state for files of any size, so tests stay small.
func keepResumeState(t *testing.T) {
	t.Helper()
	prev := resumeMinBytes
	resumeMinBytes = 0
	t.Cleanup(func() { resumeMinBytes = prev })
}

func (f *resumeFixture) appendTurns(n int) {
	f.t.Helper()
	file, err := os.OpenFile(f.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	w := bufio.NewWriter(file)
	for range n {
		if err := syntheticTurn(w, f.turn, 2000); err != nil {
			f.t.Fatal(err)
		}
		f.turn++
	}
	if err := w.Flush(); err != nil {
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *resumeFixture) appendRaw(s string) {
	f.t.Helper()
	file, err := os.OpenFile(f.path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := file.WriteString(s); err != nil {
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *resumeFixture) files() []shared.TranscriptFile {
	f.t.Helper()
	files, err := discoverTranscripts(f.root)
	if err != nil || len(files) != 1 {
		f.t.Fatalf("files=%d err=%v", len(files), err)
	}
	return files
}

func (f *resumeFixture) poll() session.Session {
	f.t.Helper()
	return importTranscriptSessions(f.cache, f.files())[0]
}

func (f *resumeFixture) cold() session.Session {
	f.t.Helper()
	return importTranscriptSessions(nil, f.files())[0]
}

// resumeState is what the next poll would pick up from.
func (f *resumeFixture) resumeState() transcriptState {
	f.t.Helper()
	_, raw, _ := resumeClaudeTranscript(f.files()[0], nil, true)
	var st transcriptState
	if err := json.Unmarshal(raw, &st); err != nil {
		f.t.Fatalf("resume state: %v", err)
	}
	return st
}

func assertSameSession(t *testing.T, got, want session.Session) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("resumed session differs from a full parse\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

func TestResumeMatchesFullParseAsTranscriptGrows(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(5)
	for range 4 {
		assertSameSession(t, f.poll(), f.cold())
		f.appendTurns(2)
	}
	got := f.poll()
	assertSameSession(t, got, f.cold())
	// Each turn's split assistant lines repeat one message's usage.
	if want := f.turn * 250; got.TokensOut != want {
		t.Fatalf("TokensOut = %d, want %d", got.TokensOut, want)
	}
}

func TestResumePreservesUsageForOldAndAnonymousMessages(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(65)
	anonymous := `{"type":"assistant","message":{"usage":{"output_tokens":5}}}` + "\n"
	f.appendRaw(strings.Repeat(anonymous, 65))
	first := f.poll()

	f.appendRaw(anonymous +
		`{"type":"assistant","message":{"id":"msg_00000000","usage":{"output_tokens":257}}}` + "\n")
	got := f.poll()
	assertSameSession(t, got, f.cold())
	if want := first.TokensOut + 5 + 7; got.TokensOut != want {
		t.Fatalf("TokensOut = %d, want %d", got.TokensOut, want)
	}
}

func TestResumeReadsOnlyAppendedLines(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(6)
	f.poll()

	// Backdate a line that was already read, past the fingerprinted head.
	// Only a reader that starts over would see it.
	body, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	at := headBytes + bytes.Index(body[headBytes:], []byte(`"timestamp":"2026-`))
	if at < headBytes {
		t.Fatal("fixture is missing a timestamp beyond the fingerprinted head")
	}
	copy(body[at:], `"timestamp":"2025-`)
	if err := os.WriteFile(f.path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f.appendTurns(1)

	resumed := f.poll()
	if resumed.StartedAt.Year() != 2026 {
		t.Fatalf("resumed StartedAt = %v; old lines were read again", resumed.StartedAt)
	}
	if cold := f.cold(); cold.StartedAt.Year() != 2025 {
		t.Fatalf("cold StartedAt = %v, want the backdated line", cold.StartedAt)
	}
}

func TestResumeRereadsSameSizeRewrite(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(4)
	line := `{"type":"assistant","message":{"usage":{"output_tokens":5}}}` + "\n"
	f.appendRaw(line)
	before := f.files()[0]
	f.poll()

	file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	offset := before.Size - int64(len(line)) + int64(strings.LastIndex(line, "5"))
	_, writeErr := file.WriteAt([]byte("9"), offset)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	now := before.ModTime.Add(time.Second)
	if err := os.Chtimes(f.path, now, now); err != nil {
		t.Fatal(err)
	}
	got := f.poll()
	assertSameSession(t, got, f.cold())
	if got.TokensOut != 4*250+9 {
		t.Fatalf("TokensOut = %d, want the rewritten usage", got.TokensOut)
	}
}

func TestImportSkipsTranscriptThatDisappearedAfterDiscovery(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(1)
	files := f.files()
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := importTranscriptSessions(f.cache, files); len(got) != 0 {
			t.Fatalf("imported a transcript that no longer exists: %#v", got)
		}
	}
}

func TestResumeRereadsTruncatedTranscript(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(8)
	f.poll()

	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.turn = 100
	f.appendTurns(2)
	got := f.poll()
	assertSameSession(t, got, f.cold())
	if got.TokensOut != 2*250 {
		t.Fatalf("TokensOut = %d, want only the new file's usage", got.TokensOut)
	}
}

func TestResumeRereadsReplacedTranscript(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(2)
	f.poll()

	// Same path, longer, different from the first byte.
	if err := os.WriteFile(f.path, []byte(`{"type":"user","sessionId":"other",`+
		`"message":{"role":"user","content":"replaced"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.turn = 100
	f.appendTurns(4)
	got := f.poll()
	assertSameSession(t, got, f.cold())
	if got.ID != "other" || got.Summary != "replaced" {
		t.Fatalf("got ID=%q Summary=%q, want the replacement's", got.ID, got.Summary)
	}
}

func TestResumeRereadsUnfinishedLastLine(t *testing.T) {
	f := newResumeFixture(t)
	f.appendTurns(2)
	f.poll()

	line := `{"type":"assistant","timestamp":"2026-05-01T00:00:00Z",` +
		`"message":{"id":"msg_tail","role":"assistant","stop_reason":"end_turn",` +
		`"usage":{"output_tokens":7}}}`

	// Half written: not valid JSON yet, so nothing is counted.
	half := len(line) / 2
	f.appendRaw(line[:half])
	assertSameSession(t, f.poll(), f.cold())
	if offset, size := f.resumeState().Offset, f.files()[0].Size; offset != size-int64(half) {
		t.Fatalf("resume offset = %d, want the start of the unfinished line", offset)
	}

	// Complete but without its newline: counted, as a full parse would.
	f.appendRaw(line[half:])
	got := f.poll()
	assertSameSession(t, got, f.cold())
	if got.TokensOut != 2*250+7 {
		t.Fatalf("TokensOut = %d, want the finished tail counted", got.TokensOut)
	}

	// Its newline lands: counted once, not again on top of the last poll.
	f.appendRaw("\n")
	got = f.poll()
	assertSameSession(t, got, f.cold())
	if got.TokensOut != 2*250+7 {
		t.Fatalf("TokensOut = %d, want the tail counted once", got.TokensOut)
	}
	if offset, size := f.resumeState().Offset, f.files()[0].Size; offset != size {
		t.Fatalf("resume offset = %d, want %d", offset, size)
	}
}

func TestParseSkipsOverlongLineAndContinues(t *testing.T) {
	prev := maxLineBytes
	maxLineBytes = 1 << 10
	t.Cleanup(func() { maxLineBytes = prev })

	path := filepath.Join(t.TempDir(), "long.jsonl")
	prompt := `{"type":"user","message":{"role":"user","content":"hello"}}`
	toolResult := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"`
	body := strings.Join([]string{
		prompt + strings.Repeat(" ", maxLineBytes-len(prompt)),
		toolResult + strings.Repeat("x", 4<<10) + `"}]}}`,
		toolResult + strings.Repeat("x", 128<<10) + `"}]}}`,
		`{"type":"assistant","message":{"id":"m1","role":"assistant",` +
			`"stop_reason":"end_turn","usage":{"output_tokens":5}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s := parseClaudeTranscript(shared.TranscriptFile{Path: path})
	if s.Summary != "hello" {
		t.Fatalf("Summary = %q, want the line exactly at the limit parsed", s.Summary)
	}
	if s.TokensOut != 5 || s.Meta["stop_reason"] != "end_turn" {
		t.Fatalf("TokensOut=%d stop_reason=%q, want the line after the long one read",
			s.TokensOut, s.Meta["stop_reason"])
	}
}
