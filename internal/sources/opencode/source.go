package opencode

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/adinhodovic/ai-dash/internal/config"
	"github.com/adinhodovic/ai-dash/internal/session"
	"github.com/adinhodovic/ai-dash/internal/sources/shared"
)

type Source struct {
	pathOverride string
}

var _ shared.SessionProvider = Source{}

func New(cfg config.Config) Source {
	return Source{pathOverride: cfg.SourcePath("opencode", "")}
}

func (Source) Name() string { return "opencode" }

func (s Source) Discover() (shared.Result, error) {
	dbPath := s.dbPath()
	return shared.Result{
		Sources: []shared.Source{
			shared.NewSource("opencode", "sqlite", dbPath, "OpenCode SQLite database"),
		},
		Sessions: loadFromDB(dbPath),
	}, nil
}

func (Source) ResumeArgs(sessionID, projectDir string) []string {
	q := shared.ShellQuote
	command := "opencode"
	if isMiniSession(sessionID) {
		command = "opencode-mini"
	}
	if projectDir != "" {
		return []string{"cd", q(projectDir), "&&", command, "-s", q(sessionID)}
	}
	return []string{command, "-s", q(sessionID)}
}

// isMiniSession reports whether sessionID was minted by the OpenCode Mini launcher.
func isMiniSession(sessionID string) bool {
	suffix, ok := strings.CutPrefix(sessionID, "ses_")
	if !ok || len(suffix) != 24 {
		return false
	}
	for _, char := range suffix {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return false
		}
	}
	return true
}

func (Source) NewSessionArgs(projectDir string) []string {
	q := shared.ShellQuote
	return []string{"cd", q(projectDir), "&&", "opencode"}
}

func (Source) PromptArgs(prompt string) []string {
	return []string{"--prompt", shared.ShellQuote(prompt)}
}

func (s Source) dbPath() string {
	if s.pathOverride != "" {
		return s.pathOverride
	}
	if dataDir := os.Getenv("XDG_DATA_HOME"); dataDir != "" {
		return filepath.Join(dataDir, "opencode", "opencode.db")
	}
	paths := defaultDBPaths()
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

func defaultDBPaths() []string {
	home, _ := os.UserHomeDir()
	var paths []string
	if home != "" {
		if runtime.GOOS == "darwin" {
			paths = append(paths,
				filepath.Join(home, "Library", "Application Support", "opencode", "opencode.db"),
				filepath.Join(home, ".local", "share", "opencode", "opencode.db"),
			)
		} else {
			paths = append(paths,
				filepath.Join(home, ".local", "share", "opencode", "opencode.db"),
				filepath.Join(home, "Library", "Application Support", "opencode", "opencode.db"),
			)
		}
	}
	return paths
}

func loadFromDB(path string) []session.Session {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		return nil
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`
		SELECT s.id, COALESCE(s.parent_id,''), s.slug, s.directory, s.title, s.version,
		       COALESCE(s.summary_additions,0), COALESCE(s.summary_deletions,0), COALESCE(s.summary_files,0),
		       s.time_created, s.time_updated,
		       COALESCE((
		           SELECT json_extract(m.data, '$.model.modelID')
		           FROM message m WHERE m.session_id = s.id
		           ORDER BY m.time_created ASC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.role')
		           FROM message m WHERE m.session_id = s.id
		           ORDER BY m.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.finish')
		           FROM message m WHERE m.session_id = s.id
		           ORDER BY m.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.time.completed')
		           FROM message m WHERE m.session_id = s.id
		           ORDER BY m.time_created DESC LIMIT 1
		       ), 0),
		       COALESCE((
		           SELECT json_extract(m.data, '$.error.name')
		           FROM message m WHERE m.session_id = s.id
		           ORDER BY m.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.finish')
		           FROM message m
		           WHERE m.session_id = s.id
		             AND json_extract(m.data, '$.role') = 'assistant'
		             AND COALESCE(json_extract(m.data, '$.time.completed'), 0) != 0
		           ORDER BY m.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(p.data, '$.type')
		           FROM part p
		           WHERE p.message_id = (
		               SELECT m.id
		               FROM message m WHERE m.session_id = s.id
		               ORDER BY m.time_created DESC LIMIT 1
		           )
		           ORDER BY p.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(p.data, '$.state.status')
		           FROM part p
		           WHERE p.message_id = (
		               SELECT m.id
		               FROM message m WHERE m.session_id = s.id
		               ORDER BY m.time_created DESC LIMIT 1
		           )
		           ORDER BY p.time_created DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT SUM(
		               COALESCE(json_extract(m.data, '$.tokens.input'), 0) +
		               COALESCE(json_extract(m.data, '$.tokens.cache.read'), 0) +
		               COALESCE(json_extract(m.data, '$.tokens.cache.write'), 0)
		           )
		           FROM message m WHERE m.session_id = s.id
		       ), 0),
		       COALESCE((
		           SELECT SUM(
		               COALESCE(json_extract(m.data, '$.tokens.output'), 0) +
		               COALESCE(json_extract(m.data, '$.tokens.reasoning'), 0)
		           )
		           FROM message m WHERE m.session_id = s.id
		       ), 0)
		FROM session s
		ORDER BY s.time_updated DESC
	`)
	if err != nil {
		return loadV2Sessions(db)
	}
	defer func() { _ = rows.Close() }()

	var sessions []session.Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			continue
		}
		sessions = append(sessions, s)
	}

	byID := make(map[string]int, len(sessions))
	for i, s := range sessions {
		byID[s.ID] = i
	}
	for _, s := range loadV2Sessions(db) {
		if i, ok := byID[s.ID]; ok {
			sessions[i] = s
			continue
		}
		byID[s.ID] = len(sessions)
		sessions = append(sessions, s)
	}
	session.SortBy(sessions, session.SortUpdated, true)
	return sessions
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSession(row rowScanner) (session.Session, error) {
	var (
		id, parentID, slug, dir, title, version, modelID string
		latestRole, latestFinish, latestError            string
		lastCompletedFinish                              string
		latestPartType, latestPartStatus                 string
		additions, deletions, files                      int
		tokensIn, tokensOut                              int
		created, updated, latestCompleted                int64
	)
	if err := row.Scan(
		&id, &parentID, &slug, &dir, &title, &version,
		&additions, &deletions, &files,
		&created, &updated, &modelID,
		&latestRole, &latestFinish, &latestCompleted, &latestError, &lastCompletedFinish,
		&latestPartType, &latestPartStatus,
		&tokensIn, &tokensOut,
	); err != nil {
		return session.Session{}, err
	}
	startedAt := time.UnixMilli(created)
	endedAt := time.UnixMilli(updated)
	status, currentState := openCodeStatus(
		endedAt,
		latestRole,
		latestFinish,
		latestCompleted,
		latestError,
		lastCompletedFinish,
		latestPartType,
		latestPartStatus,
	)

	model := modelID
	if model == "" {
		model = version
	}

	meta := map[string]string{
		"app_version": version,
	}
	if currentState != "" {
		meta["current_state_source"] = openCodeStatusSource(
			latestRole,
			latestFinish,
			latestCompleted,
			latestError,
			lastCompletedFinish,
			latestPartType,
			latestPartStatus,
		)
	}
	if additions+deletions > 0 {
		meta["changes"] = fmt.Sprintf("+%d -%d in %d files", additions, deletions, files)
	}

	return session.Session{
		ID:           id,
		ParentID:     parentID,
		Slug:         slug,
		Tool:         "opencode",
		Project:      dir,
		Repo:         dir,
		Status:       status,
		CurrentState: currentState,
		StartedAt:    startedAt,
		EndedAt:      endedAt,
		Model:        model,
		Summary:      title,
		TokensIn:     tokensIn,
		TokensOut:    tokensOut,
		Tags:         []string{"opencode"},
		Meta:         meta,
	}, nil
}

func openCodeStatus(
	endedAt time.Time,
	latestRole, latestFinish string,
	latestCompleted int64,
	latestError string,
	lastCompletedFinish string,
	latestPartType, latestPartStatus string,
) (string, string) {
	if latestError == "MessageAbortedError" || latestError == "aborted" {
		return string(session.StatusAborted), string(session.StateAborted)
	}
	if latestRole == "assistant" && latestCompleted == 0 {
		if latestPartType == "tool" && latestPartStatus == "running" {
			return string(session.StatusActive), string(session.StateToolCall)
		}
		switch lastCompletedFinish {
		case "tool-calls":
			return string(session.StatusActive), string(session.StateToolCall)
		case "stop":
			return string(session.StatusActive), string(session.StateWaiting)
		case "length":
			return string(session.StatusActive), string(session.StateMaxTokens)
		}
		return string(session.StatusActive), string(session.StateRunning)
	}

	switch latestFinish {
	case "tool-calls":
		return string(session.StatusActive), string(session.StateToolCall)
	case "stop":
		return string(session.StatusActive), string(session.StateWaiting)
	case "length":
		return string(session.StatusActive), string(session.StateMaxTokens)
	}

	if time.Since(endedAt) < 5*time.Minute {
		return string(session.StatusActive), string(session.StateRunning)
	}
	return string(session.StatusCompleted), string(session.StateDone)
}

func openCodeStatusSource(
	latestRole, latestFinish string,
	latestCompleted int64,
	latestError string,
	lastCompletedFinish string,
	latestPartType, latestPartStatus string,
) string {
	if latestError == "MessageAbortedError" {
		return "message.error.name=MessageAbortedError"
	}
	if latestError == "aborted" {
		return "message.error.type=aborted"
	}
	if latestRole == "assistant" && latestCompleted == 0 {
		if latestPartType == "tool" && latestPartStatus == "running" {
			return "part.type=tool + part.state.status=running"
		}
		switch lastCompletedFinish {
		case "tool-calls":
			return "message.pending + previous finish=tool-calls"
		case "stop":
			return "message.pending + previous finish=stop"
		case "length":
			return "message.pending + previous finish=length"
		default:
			return "message.pending"
		}
	}
	if latestFinish != "" {
		return fmt.Sprintf("message.finish=%s", latestFinish)
	}
	return "session.time_updated heuristic"
}
