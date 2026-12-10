package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
	var prompts []string
	for scanner.Scan() {
		raw := scanner.Bytes()
		var line claudeLine
		if json.Unmarshal(raw, &line) != nil || line.Type != "user" ||
			line.IsMeta || line.Message == nil || line.Message.Role != "user" {
			continue
		}
		text := messageText(raw)
		if text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "Caveat:") {
			prompts = append(prompts, text)
		}
	}
	return prompts, scanner.Err()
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
			s, state, ok := resumeClaudeTranscript(f, prev, cache != nil)
			if s.Repo != "" {
				s.Project = resolveProjectRoot(s.Repo, gitRootCache)
			}
			return s, state, ok
		}, refreshClaudeStatus)
}

func refreshClaudeStatus(s *session.Session, modTime time.Time) {
	applyClaudeStatus(s, s.Meta["stop_reason"], modTime)
}

func applyClaudeStatus(s *session.Session, stop string, modTime time.Time) {
	s.Status, s.CurrentState = claudeCurrentState(stop, modTime)
	s.Meta["current_state_source"] = claudeCurrentStateSource(stop, modTime)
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

func resumeClaudeTranscript(
	transcript shared.TranscriptFile,
	prev []byte,
	keepCheckpoint bool,
) (session.Session, []byte, bool) {
	file, err := os.Open(transcript.Path)
	if err != nil {
		return session.Session{}, nil, false
	}
	defer func() { _ = file.Close() }()

	st, ok := resumeState(file, prev)
	if !ok {
		st = transcriptState{Usage: make(map[string]tokenUsage)}
	}
	if _, err := file.Seek(st.Offset, io.SeekStart); err != nil {
		return session.Session{}, nil, false
	}

	fileID := sessionIDFromPath(transcript.Path)
	lines := newLineReader(file)
	for {
		line, n, complete, err := lines.next()
		if complete {
			st.apply(line, fileID)
			st.Offset += int64(n)
			continue
		}
		if !errors.Is(err, io.EOF) {
			return session.Session{}, nil, false
		}
		// Count a valid tail for this result, but checkpoint before it so
		// the next poll can reread it when the writer finishes the line.
		var state []byte
		if keepCheckpoint {
			state = st.checkpoint(file)
		}
		st.apply(line, fileID)
		return st.session(transcript, fileID), state, true
	}
}

// resumeMinBytes keeps resume state out of the cache for the many small
// transcripts, which are cheaper to reread than to store state for.
var resumeMinBytes int64 = 1 << 20

// ponytail: check the prefix and assume a growing Claude transcript is
// append-only. A rewrite that grows the file and keeps the prefix can go
// undetected; validate more of the prior content if Claude starts doing that.
const headBytes = 4096

// transcriptState is everything the session is derived from, as of Offset.
type transcriptState struct {
	Offset   int64  `json:"offset"`
	HeadHash uint64 `json:"head_hash"`

	SessionID    string    `json:"session_id"`
	Slug         string    `json:"slug"`
	Model        string    `json:"model"`
	Cwd          string    `json:"cwd"`
	Branch       string    `json:"branch"`
	FirstSummary string    `json:"first_summary"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
	StopReason   string    `json:"stop_reason"`
	// ponytail: keep exact usage by message ID; move it to per-message
	// cache rows if serializing this map starts to dominate polls.
	Usage     map[string]tokenUsage `json:"usage"`
	Anonymous tokenUsage            `json:"anonymous"`
}

type tokenUsage struct {
	In  int `json:"in"`
	Out int `json:"out"`
}

// resumeState decodes prev and checks the file is still the one it describes:
// no shorter than what was read, and starting with the same bytes.
func resumeState(file *os.File, prev []byte) (transcriptState, bool) {
	if len(prev) == 0 {
		return transcriptState{}, false
	}
	var st transcriptState
	if err := json.Unmarshal(prev, &st); err != nil || st.Offset <= 0 || st.Usage == nil {
		return transcriptState{}, false
	}
	info, err := file.Stat()
	if err != nil || info.Size() < st.Offset {
		return transcriptState{}, false
	}
	if hash, err := headFingerprint(file, st.Offset); err != nil || hash != st.HeadHash {
		return transcriptState{}, false
	}
	return st, true
}

func headFingerprint(file *os.File, offset int64) (uint64, error) {
	buf := make([]byte, min(offset, headBytes))
	if _, err := file.ReadAt(buf, 0); err != nil {
		return 0, err
	}
	h := fnv.New64a()
	_, _ = h.Write(buf)
	return h.Sum64(), nil
}

func (st *transcriptState) checkpoint(file *os.File) []byte {
	if st.Offset <= 0 || st.Offset < resumeMinBytes {
		return nil
	}
	hash, err := headFingerprint(file, st.Offset)
	if err != nil {
		return nil
	}
	st.HeadHash = hash
	state, _ := json.Marshal(st)
	return state
}

// apply folds one transcript line into the state. Message content is decoded
// only while the first prompt is still missing: tool results make up most of
// a long transcript and nothing else needs them.
func (st *transcriptState) apply(raw []byte, fileID string) {
	if len(raw) == 0 {
		return
	}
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

	if line.SessionID != "" && (st.SessionID == "" || st.SessionID == fileID) {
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
		if text := messageText(raw); text != "" {
			st.FirstSummary = summarizeUserMessage(text)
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
			usage := tokenUsage{In: msg.Usage.totalInput(), Out: msg.Usage.OutputTokens}
			if msg.ID == "" {
				st.Anonymous.In += usage.In
				st.Anonymous.Out += usage.Out
			} else {
				st.Usage[msg.ID] = usage
			}
		}
	}
}

func (st *transcriptState) session(
	transcript shared.TranscriptFile,
	fileID string,
) session.Session {
	s := session.Session{
		ID:             st.SessionID,
		Slug:           st.Slug,
		Model:          st.Model,
		Repo:           st.Cwd,
		Branch:         st.Branch,
		Tool:           "claude",
		Project:        transcript.Project,
		StartedAt:      transcript.ModTime,
		EndedAt:        transcript.ModTime,
		TranscriptPath: transcript.Path,
		Tags:           []string{"auto-imported"},
		Meta:           map[string]string{},
	}
	if s.ID == "" {
		s.ID = fileID
	}
	if s.Slug == "" {
		s.Slug = fileID
	}
	if !st.StartedAt.IsZero() {
		s.StartedAt = st.StartedAt
	}
	if !st.EndedAt.IsZero() {
		s.EndedAt = st.EndedAt
	}
	s.TokensIn, s.TokensOut = st.Anonymous.In, st.Anonymous.Out
	for _, u := range st.Usage {
		s.TokensIn += u.In
		s.TokensOut += u.Out
	}

	// Use cwd for project name — it's the actual path, not slug-encoded.
	if s.Repo != "" {
		s.Project = s.Repo
	} else if s.Project == "" {
		s.Project = "unknown"
	}

	s.Summary = st.FirstSummary
	if s.Summary == "" {
		s.Summary = "Imported session"
	}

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
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10)}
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
		if err == nil {
			chunk = chunk[:len(chunk)-1]
			if n == len(chunk)+1 && len(chunk) <= maxLineBytes {
				return chunk, n, true, nil
			}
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
			return lr.buf, n, true, nil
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

func messageText(raw []byte) string {
	var line claudeContentLine
	if json.Unmarshal(raw, &line) != nil {
		return ""
	}
	return extractTextContent(line.Message.Content)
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
