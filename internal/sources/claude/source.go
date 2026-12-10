package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adinhodovic/ai-dash/internal/config"
	"github.com/adinhodovic/ai-dash/internal/session"
	"github.com/adinhodovic/ai-dash/internal/sources/shared"
)

type Source struct {
	pathOverride string
	cache        *shared.Cache
}

var (
	_ shared.SessionProvider    = Source{}
	_ shared.SubagentClassifier = Source{}
	_ shared.PromptReader       = Source{}
	_ shared.HeadlessRunner     = Source{}
)

func New(cfg config.Config, cache *shared.Cache) Source {
	return Source{pathOverride: cfg.SourcePath("claude", ""), cache: cache}
}

func (Source) Name() string { return "claude" }

func (s Source) Discover() (shared.Result, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return shared.Result{}, err
	}

	projectsPath := filepath.Join(home, ".claude/projects")
	if s.pathOverride != "" {
		projectsPath = s.pathOverride
	}

	result := shared.Result{
		Sources: []shared.Source{
			shared.NewSource("claude", "jsonl", projectsPath, "Claude Code transcripts"),
		},
	}

	transcripts, err := discoverTranscripts(projectsPath)
	result.Transcripts = transcripts
	result.Sessions = importTranscriptSessions(s.cache, transcripts)
	return result, err
}

func (Source) ResumeArgs(sessionID, projectDir string) []string {
	q := shared.ShellQuote
	if projectDir != "" {
		return []string{"cd", q(projectDir), "&&", "claude", "--resume", q(sessionID)}
	}
	return []string{"claude", "--resume", q(sessionID)}
}

func (Source) NewSessionArgs(projectDir string) []string {
	q := shared.ShellQuote
	return []string{"cd", q(projectDir), "&&", "claude"}
}

func (Source) PromptArgs(prompt string) []string {
	return []string{shared.ShellQuote(prompt)}
}

func (Source) ParentSessionID(s session.Session) string {
	return subagentParentID(s.TranscriptPath)
}

// HeadlessArgs uses haiku with no tools: titling needs neither, and it's fast.
func (Source) HeadlessArgs(prompt string) []string {
	return []string{
		"claude", "-p", "--no-session-persistence", "--model", "haiku", "--tools=", prompt,
	}
}

// UserPrompts returns the user's typed messages, skipping tool results and
// harness-injected messages (slash command output, reminders, notifications).
func (Source) UserPrompts(s session.Session) ([]string, error) {
	file, err := os.Open(s.TranscriptPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	var prompts []string
	lines := newLineReader(file)
	for {
		raw, _, _, err := lines.next()
		var line claudeLine
		if len(raw) > 0 && json.Unmarshal(raw, &line) == nil &&
			line.Type == "user" && !line.IsMeta && line.Message != nil &&
			line.Message.Role == "user" {
			var withContent claudeContentLine
			if json.Unmarshal(raw, &withContent) == nil {
				text := extractTextContent(withContent.Message.Content)
				if text != "" && !strings.HasPrefix(text, "<") &&
					!strings.HasPrefix(text, "Caveat:") {
					prompts = append(prompts, text)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return prompts, nil
		}
		if err != nil {
			return prompts, err
		}
	}
}

func discoverTranscripts(root string) ([]shared.TranscriptFile, error) {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}

	var transcripts []shared.TranscriptFile
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		transcripts = append(transcripts, shared.TranscriptFile{
			Tool:    "claude",
			Path:    path,
			Project: projectNameFromPath(root, path),
			ModTime: info.ModTime(),
			Size:    info.Size(),
		})
		return nil
	})
	return transcripts, err
}

func projectNameFromPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) == 0 {
		return ""
	}
	return sanitizeProjectName(parts[0])
}

func sanitizeProjectName(value string) string {
	original := strings.Trim(value, "-")
	if original == "" {
		return "unknown"
	}
	// Claude encodes project paths by replacing / with -.
	// e.g. /home/user/projects/myapp -> -home-user-projects-myapp
	// We can't perfectly reverse this (- is ambiguous), but we can match
	// against the home directory slug to strip the known prefix.
	if !strings.HasPrefix(value, "-") {
		return original
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return original
	}
	homeSlug := strings.ReplaceAll(strings.TrimPrefix(home, "/"), "/", "-")
	if rest, ok := strings.CutPrefix(original, homeSlug+"-"); ok {
		return rest
	}
	return original
}

// claudeLine represents a single JSONL entry in a Claude Code transcript.
type claudeLine struct {
	Type      string `json:"type"`
	IsMeta    bool   `json:"isMeta"`
	SessionID string `json:"sessionId"`
	Slug      string `json:"slug"`
	Version   string `json:"version"`
	Cwd       string `json:"cwd"`
	GitBranch string `json:"gitBranch"`
	Timestamp string `json:"timestamp"`
	Message   *struct {
		ID         string       `json:"id"`
		Role       string       `json:"role"`
		Model      string       `json:"model"`
		StopReason string       `json:"stop_reason"`
		Usage      *claudeUsage `json:"usage"`
	} `json:"message"`
}

// claudeContentLine is the part of a line that holds message text. It is kept
// apart from claudeLine so the common path never decodes tool results.
type claudeContentLine struct {
	Message struct {
		Content any `json:"content"`
	} `json:"message"`
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

// totalInput counts cached prompt tokens too; with prompt caching,
// input_tokens alone is only the uncached tail of each request.
func (u claudeUsage) totalInput() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func importTranscriptSessions(
	cache *shared.Cache,
	transcripts []shared.TranscriptFile,
) []session.Session {
	gitRootCache := map[string]string{}
	return cache.ResumableSessions(
		"claude",
		transcripts,
		func(f shared.TranscriptFile, prev []byte) (session.Session, []byte, bool) {
			s, state := resumeClaudeTranscript(f, prev)
			if s.Repo != "" {
				s.Project = resolveProjectRoot(s.Repo, gitRootCache)
			}
			return s, state, true
		}, refreshClaudeStatus)
}

// refreshClaudeStatus needs no nil check: parseClaudeTranscript always sets Meta["current_state_source"], so Meta survives the cache's JSON round-trip.
func refreshClaudeStatus(s *session.Session, modTime time.Time) {
	applyClaudeStatus(s, s.Meta["stop_reason"], modTime)
}

func applyClaudeStatus(s *session.Session, stop string, modTime time.Time) {
	s.Status, s.CurrentState = claudeCurrentState(stop, modTime)
	s.Meta["current_state_source"] = claudeCurrentStateSource(stop, modTime)
	s.CurrentState = session.StatusLabel(*s)
}

// resolveProjectRoot returns the git repo root containing dir, or dir itself
// if no git root is found. The cache memoizes lookups within a single import
// pass so subdirectory sessions in the same repo collapse into one project.
func resolveProjectRoot(dir string, cache map[string]string) string {
	if dir == "" {
		return dir
	}
	if cached, ok := cache[dir]; ok {
		return cached
	}
	root := findGitRoot(dir)
	if root == "" {
		root = dir
	}
	cache[dir] = root
	return root
}

func findGitRoot(dir string) string {
	if _, err := os.Stat(dir); err != nil {
		return ""
	}
	current := dir
	for {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func parseClaudeTranscript(transcript shared.TranscriptFile) session.Session {
	s, _ := resumeClaudeTranscript(transcript, nil)
	return s
}

// resumeClaudeTranscript reads the lines added since prev, the state it
// returned for an earlier, shorter copy of the file, so a long running session
// costs only its new lines on each poll. It returns the state to resume from
// next time, or nil when the file is too small to be worth keeping it for.
func resumeClaudeTranscript(
	transcript shared.TranscriptFile,
	prev []byte,
) (session.Session, []byte) {
	file, err := os.Open(transcript.Path)
	if err != nil {
		return baseClaudeSession(transcript), nil
	}
	defer func() { _ = file.Close() }()

	st, ok := resumeState(file, prev)
	if !ok {
		st = newTranscriptState(sessionIDFromPath(transcript.Path))
	}
	if _, err := file.Seek(st.Offset, io.SeekStart); err != nil {
		return baseClaudeSession(transcript), nil
	}

	final := &st
	lines := newLineReader(file)
	for {
		line, n, complete, err := lines.next()
		if complete {
			st.apply(line)
			st.Offset += int64(n)
			continue
		}
		// The writer may be mid-line. Count the tail for this result, but
		// resume from its start so it is read again once it is finished.
		if len(line) > 0 {
			tail := st.clone()
			tail.apply(line)
			final = &tail
		}
		if err != nil {
			break
		}
	}

	s := final.session(transcript)
	if st.Offset < resumeMinBytes {
		return s, nil
	}
	st.HeadLen, st.HeadHash = headFingerprint(file, st.Offset)
	st.foldOldUsage()
	state, err := json.Marshal(st)
	if err != nil {
		return s, nil
	}
	return s, state
}

func baseClaudeSession(transcript shared.TranscriptFile) session.Session {
	sessionID := sessionIDFromPath(transcript.Path)
	project := transcript.Project
	if project == "" {
		project = "unknown"
	}
	return session.Session{
		ID:             sessionID,
		Slug:           sessionID,
		Tool:           "claude",
		Project:        project,
		Status:         string(session.StatusCompleted),
		StartedAt:      transcript.ModTime,
		EndedAt:        transcript.ModTime,
		TranscriptPath: transcript.Path,
		Tags:           []string{"auto-imported"},
	}
}

// resumeMinBytes keeps resume state out of the cache for the many small
// transcripts, which are cheaper to reread than to store state for.
var resumeMinBytes int64 = 1 << 20

// headBytes of the file are fingerprinted so a transcript replaced by a
// different file at least as long is read again from the start.
const headBytes = 4096

// transcriptState is everything the session is derived from, as of Offset.
type transcriptState struct {
	Offset   int64  `json:"offset"`
	HeadLen  int    `json:"head_len"`
	HeadHash uint64 `json:"head_hash"`

	SessionID    string    `json:"session_id"`
	FileID       string    `json:"file_id"`
	Slug         string    `json:"slug"`
	Model        string    `json:"model"`
	Cwd          string    `json:"cwd"`
	Branch       string    `json:"branch"`
	FirstSummary string    `json:"first_summary"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
	StopReason   string    `json:"stop_reason"`
	// One API response is split into a line per content block, each
	// repeating the same usage, so usage is kept per message ID, in order.
	Usage      []messageUsage `json:"usage"`
	usageIndex map[string]int
	// Folded is the usage of messages too old to be repeated, summed so
	// stored state stays small however long the session runs.
	FoldedIn  int `json:"folded_in"`
	FoldedOut int `json:"folded_out"`
}

// resumeUsageWindow is how many recent messages stored state keeps usage for.
// A message's lines are written back to back, so only the latest can repeat;
// across every transcript measured no repeat had another message in between.
const resumeUsageWindow = 64

type messageUsage struct {
	ID string `json:"id"`
	claudeUsage
}

func newTranscriptState(fileID string) transcriptState {
	return transcriptState{
		SessionID:  fileID,
		FileID:     fileID,
		Slug:       fileID,
		usageIndex: map[string]int{},
	}
}

// resumeState decodes prev and checks the file is still the one it describes:
// no shorter than what was read, and starting with the same bytes.
func resumeState(file *os.File, prev []byte) (transcriptState, bool) {
	if len(prev) == 0 {
		return transcriptState{}, false
	}
	var st transcriptState
	if err := json.Unmarshal(prev, &st); err != nil {
		return transcriptState{}, false
	}
	info, err := file.Stat()
	if err != nil || info.Size() < st.Offset {
		return transcriptState{}, false
	}
	if n, hash := headFingerprint(file, st.Offset); n != st.HeadLen || hash != st.HeadHash {
		return transcriptState{}, false
	}
	st.usageIndex = make(map[string]int, len(st.Usage))
	for i, u := range st.Usage {
		st.usageIndex[u.ID] = i
	}
	return st, true
}

func headFingerprint(file *os.File, offset int64) (int, uint64) {
	buf := make([]byte, min(offset, headBytes))
	n, err := file.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return -1, 0
	}
	h := fnv.New64a()
	_, _ = h.Write(buf[:n])
	return n, h.Sum64()
}

func (st *transcriptState) foldOldUsage() {
	old := max(len(st.Usage)-resumeUsageWindow, 0)
	for _, u := range st.Usage[:old] {
		st.FoldedIn += u.totalInput()
		st.FoldedOut += u.OutputTokens
	}
	st.Usage = st.Usage[old:]
}

func (st transcriptState) clone() transcriptState {
	st.Usage = slices.Clone(st.Usage)
	st.usageIndex = maps.Clone(st.usageIndex)
	return st
}

// apply folds one transcript line into the state. Message content is decoded
// only while the first prompt is still missing: tool results make up most of
// a long transcript and nothing else needs them.
func (st *transcriptState) apply(raw []byte) {
	var line claudeLine
	if err := json.Unmarshal(raw, &line); err != nil {
		return
	}

	if ts := parseTimestamp(line.Timestamp); !ts.IsZero() {
		if st.StartedAt.IsZero() || ts.Before(st.StartedAt) {
			st.StartedAt = ts
		}
		if st.EndedAt.IsZero() || ts.After(st.EndedAt) {
			st.EndedAt = ts
		}
	}

	if line.SessionID != "" && st.SessionID == st.FileID {
		st.SessionID = line.SessionID
	}
	if line.Slug != "" {
		st.Slug = line.Slug
	}
	if line.Version != "" {
		st.Model = line.Version
	}
	if line.Cwd != "" {
		st.Cwd = line.Cwd
	}
	if line.GitBranch != "" {
		st.Branch = line.GitBranch
	}

	msg := line.Message
	if line.Type == "user" && msg != nil && msg.Role == "user" && st.FirstSummary == "" {
		var withContent claudeContentLine
		if err := json.Unmarshal(raw, &withContent); err == nil {
			if text := extractTextContent(withContent.Message.Content); text != "" {
				st.FirstSummary = summarizeUserMessage(text)
			}
		}
	}

	if line.Type == "assistant" && msg != nil {
		if msg.Model != "" {
			st.Model = msg.Model
		}
		if msg.StopReason != "" {
			st.StopReason = msg.StopReason
		}
		if msg.Usage != nil {
			id := msg.ID
			if id == "" {
				id = strconv.Itoa(len(st.Usage))
			}
			if i, seen := st.usageIndex[id]; seen {
				st.Usage[i].claudeUsage = *msg.Usage
			} else {
				st.usageIndex[id] = len(st.Usage)
				st.Usage = append(st.Usage, messageUsage{ID: id, claudeUsage: *msg.Usage})
			}
		}
	}
}

func (st *transcriptState) session(transcript shared.TranscriptFile) session.Session {
	s := baseClaudeSession(transcript)
	s.ID = st.SessionID
	s.Slug = st.Slug
	s.Model = st.Model
	s.Repo = st.Cwd
	s.Branch = st.Branch
	if !st.StartedAt.IsZero() {
		s.StartedAt = st.StartedAt
	}
	if !st.EndedAt.IsZero() {
		s.EndedAt = st.EndedAt
	}
	s.TokensIn, s.TokensOut = st.FoldedIn, st.FoldedOut
	for _, u := range st.Usage {
		s.TokensIn += u.totalInput()
		s.TokensOut += u.OutputTokens
	}

	// Use cwd for project name — it's the actual path, not slug-encoded.
	if s.Repo != "" {
		s.Project = s.Repo
	}

	s.Summary = st.FirstSummary
	if s.Summary == "" {
		s.Summary = "Imported session"
	}

	s.Meta = map[string]string{}
	if s.Model != "" {
		s.Meta["model"] = s.Model
	}
	if st.StopReason != "" {
		s.Meta["stop_reason"] = st.StopReason
	}
	if s.Branch != "" {
		s.Meta["branch"] = s.Branch
	}

	applyClaudeStatus(&s, st.StopReason, transcript.ModTime)
	return s
}

// maxLineBytes bounds the memory one transcript line can take. Longer lines
// are skipped, and reading carries on after them.
var maxLineBytes = 64 << 20

type lineReader struct {
	r   *bufio.Reader
	buf []byte
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 256<<10)}
}

// next returns the next line without its newline, the bytes it took up in the
// file, and whether it ended in a newline. An overlong line comes back empty.
// The line is only valid until the next call.
func (lr *lineReader) next() (line []byte, n int, complete bool, err error) {
	lr.buf = lr.buf[:0]
	overlong := false
	for {
		chunk, err := lr.r.ReadSlice('\n')
		n += len(chunk)
		if err == nil && n == len(chunk) {
			return chunk[:len(chunk)-1], n, true, nil
		}
		if !overlong && len(lr.buf)+len(chunk) > maxLineBytes {
			overlong = true
			lr.buf = lr.buf[:0]
		}
		if !overlong {
			lr.buf = append(lr.buf, chunk...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == nil:
			return lr.buf[:len(lr.buf)-min(len(lr.buf), 1)], n, true, nil
		default:
			return lr.buf, n, false, err
		}
	}
}

func claudeCurrentState(lastStopReason string, modTime time.Time) (string, string) {
	if lastStopReason != "" {
		if lastStopReason == "end_turn" {
			return string(session.StatusCompleted), string(session.StateDone)
		}
		switch lastStopReason {
		case "pause_turn":
			return string(session.StatusActive), string(session.StateWaiting)
		case "tool_use":
			return string(session.StatusActive), string(session.StateToolCall)
		case "max_tokens":
			return string(session.StatusActive), string(session.StateMaxTokens)
		default:
			return string(session.StatusActive), string(session.StateRunning)
		}
	}
	if !modTime.IsZero() && time.Since(modTime) < 5*time.Minute {
		return string(session.StatusActive), string(session.StateRunning)
	}
	return string(session.StatusCompleted), string(session.StateDone)
}

func claudeCurrentStateSource(lastStopReason string, modTime time.Time) string {
	if lastStopReason != "" {
		return "stop_reason=" + lastStopReason
	}
	if !modTime.IsZero() && time.Since(modTime) < 5*time.Minute {
		return "transcript.modtime heuristic"
	}
	return "transcript complete"
}

func extractTextContent(content any) string {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if m["type"] == "text" {
					if text, ok := m["text"].(string); ok {
						return strings.TrimSpace(text)
					}
				}
			}
		}
	}
	return ""
}

func summarizeUserMessage(msg string) string {
	// Collapse whitespace
	msg = strings.Join(strings.Fields(msg), " ")
	// Skip system-like messages
	if strings.HasPrefix(msg, "<") || strings.Contains(msg, "AGENTS.md") {
		return "Imported session"
	}
	// The UI wraps and truncates summaries for display itself (up to two
	// lines), so this only needs to guard against pathologically long
	// messages, not pre-truncate to whatever a list row happens to fit.
	runes := []rune(msg)
	if len(runes) > 500 {
		return string(runes[:499]) + "~"
	}
	return msg
}

func parseTimestamp(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano} {
		if ts, err := time.Parse(layout, value); err == nil {
			return ts
		}
	}
	return time.Time{}
}

func subagentParentID(path string) string {
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for i, part := range parts {
		if part == "subagents" && i > 0 {
			return parts[i-1]
		}
	}
	return ""
}

func sessionIDFromPath(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}
