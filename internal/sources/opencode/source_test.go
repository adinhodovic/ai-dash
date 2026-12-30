package opencode

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/adinhodovic/ai-dash/internal/config"
	_ "modernc.org/sqlite"
)

func createTestDB(t *testing.T) string {
	t.Helper()
	dbFile := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`CREATE TABLE session (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		parent_id TEXT,
		slug TEXT NOT NULL,
		directory TEXT NOT NULL,
		title TEXT NOT NULL,
		version TEXT NOT NULL,
		share_url TEXT,
		summary_additions INTEGER,
		summary_deletions INTEGER,
		summary_files INTEGER,
		summary_diffs TEXT,
		revert TEXT,
		permission TEXT,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL,
		time_compacting INTEGER,
		time_archived INTEGER,
		workspace_id TEXT
	)`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE message (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL,
		data TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create message table: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE part (
		id TEXT PRIMARY KEY,
		message_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL,
		data TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create part table: %v", err)
	}

	now := time.Now().UnixMilli()
	_, err = db.Exec(
		`INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"ses_test123",
		"proj1",
		"cool-slug",
		"/home/user/myproject",
		"Fix the bug",
		"1.0.0",
		now-60000,
		now,
	)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}

	_, err = db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?)`,
		"msg_1",
		"ses_test123",
		now-60000,
		now,
		`{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-6"}}`,
	)
	if err != nil {
		t.Fatalf("insert message: %v", err)
	}

	_, err = db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?)`,
		"msg_2",
		"ses_test123",
		now-1000,
		now,
		`{"role":"assistant","finish":"stop","time":{"created":1,"completed":2},`+
			`"tokens":{"input":400,"output":90,"reasoning":30,"cache":{"read":5000,"write":700}}}`,
	)
	if err != nil {
		t.Fatalf("insert assistant message: %v", err)
	}
	return dbFile
}

func TestLoadFromDB(t *testing.T) {
	dbFile := createTestDB(t)
	sessions := loadFromDB(dbFile)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	s := sessions[0]
	if s.ID != "ses_test123" {
		t.Errorf("id = %q", s.ID)
	}
	if s.Tool != "opencode" {
		t.Errorf("tool = %q", s.Tool)
	}
	if s.Project != "/home/user/myproject" {
		t.Errorf("project = %q", s.Project)
	}
	if s.Model != "claude-sonnet-4-6" {
		t.Errorf("model = %q, want claude-sonnet-4-6", s.Model)
	}
	if s.Summary != "Fix the bug" {
		t.Errorf("summary = %q", s.Summary)
	}
	if s.StartedAt.IsZero() || s.EndedAt.IsZero() {
		t.Error("timestamps should be set")
	}
	if s.Status != "active" {
		t.Errorf("status = %q, want active", s.Status)
	}
	if s.CurrentState != "waiting" {
		t.Errorf("CurrentState = %q, want waiting", s.CurrentState)
	}
	if s.TokensIn != 400+5000+700 || s.TokensOut != 90+30 {
		t.Errorf("tokens = %d/%d, want 6100/120", s.TokensIn, s.TokensOut)
	}
}

func TestLoadFromDBV2(t *testing.T) {
	dbFile := createTestDB(t)
	db, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()
	createV2Tables(t, db)

	now := time.Now().UnixMilli()
	_, err = db.Exec(`
		INSERT INTO session_v2 (
			id, parent_id, slug, directory, title, version,
			summary_additions, summary_deletions, summary_files, model,
			tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
			time_created, time_updated
		) VALUES
			('ses_test123', NULL, 'cool-slug', '/home/user/myproject', 'Updated in V2', '2.4.6',
			 0, 0, 0, '{"id":"legacy-model"}', 1, 2, 3, 4, 5, ?, ?),
			('ses_v2mini', NULL, 'mini-slug', '/home/user/miniproject', NULL, '2.4.6',
			 0, 0, 0, '{"id":"k3.1-pro"}', 400, 90, 30, 5000, 700, ?, ?)
	`, now, now+1000, now+2000, now+3000)
	if err != nil {
		t.Fatalf("insert v2 sessions: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data)
		VALUES
			('msg_v2user', 'ses_v2mini', 'user', 1, ?, ?, '{"time":{"created":1}}'),
			('msg_v2assistant', 'ses_v2mini', 'assistant', 2, ?, ?,
			 '{"finish":"stop","time":{"created":1,"completed":2}}')
	`, now+2000, now+2000, now+3000, now+3000)
	if err != nil {
		t.Fatalf("insert v2 messages: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO session_part (message_id, session_id, ordinal, type, time_created, time_updated, data)
		VALUES ('msg_v2assistant', 'ses_v2mini', 0, 'text', ?, ?, '{"type":"text"}')
	`, now+3000, now+3000)
	if err != nil {
		t.Fatalf("insert v2 part: %v", err)
	}

	sessions := loadFromDB(dbFile)
	if len(sessions) != 2 {
		t.Fatalf("expected 2 deduplicated sessions, got %d", len(sessions))
	}

	mini := sessions[0]
	if mini.ID != "ses_v2mini" {
		t.Errorf("first session = %q, want ses_v2mini", mini.ID)
	}
	if mini.Project != "/home/user/miniproject" {
		t.Errorf("project = %q, want /home/user/miniproject", mini.Project)
	}
	if mini.Summary != "" {
		t.Errorf("summary = %q, want empty for a NULL V2 title", mini.Summary)
	}
	if mini.Model != "k3.1-pro" {
		t.Errorf("model = %q, want k3.1-pro", mini.Model)
	}
	if mini.TokensIn != 400+5000+700 || mini.TokensOut != 90+30 {
		t.Errorf("tokens = %d/%d, want 6100/120", mini.TokensIn, mini.TokensOut)
	}
	if mini.Status != "active" || mini.CurrentState != "waiting" {
		t.Errorf("state = %s/%s, want active/waiting", mini.Status, mini.CurrentState)
	}

	migrated := sessions[1]
	if migrated.ID != "ses_test123" || migrated.Summary != "Updated in V2" {
		t.Errorf(
			"migrated session = %q/%q, want ses_test123/Updated in V2",
			migrated.ID,
			migrated.Summary,
		)
	}
	if migrated.Model != "legacy-model" {
		t.Errorf("migrated model = %q, want legacy-model", migrated.Model)
	}
}

func TestLoadFromDBV2Only(t *testing.T) {
	dbFile := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()
	createV2Tables(t, db)

	now := time.Now().UnixMilli()
	_, err = db.Exec(`
		INSERT INTO session_v2 (id, slug, directory, title, version, time_created, time_updated)
		VALUES ('ses_v2only', 'v2-only', '/home/user/v2only', NULL, '2.4.6', ?, ?)
	`, now, now)
	if err != nil {
		t.Fatalf("insert v2 session: %v", err)
	}

	sessions := loadFromDB(dbFile)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 V2 session without legacy tables, got %d", len(sessions))
	}
	if sessions[0].ID != "ses_v2only" {
		t.Errorf("id = %q, want ses_v2only", sessions[0].ID)
	}
	if sessions[0].Model != "2.4.6" {
		t.Errorf("model = %q, want version fallback 2.4.6", sessions[0].Model)
	}
}

func TestOpenCodeStatus(t *testing.T) {
	tests := []struct {
		name            string
		latestRole      string
		latestFinish    string
		latestCompleted int64
		latestError     string
		lastFinish      string
		partType        string
		partStatus      string
		wantStatus      string
		wantState       string
	}{
		{"aborted", "assistant", "", 1, "MessageAbortedError", "", "", "", "aborted", "aborted"},
		{"running", "assistant", "", 0, "", "", "", "", "active", "running"},
		{
			"tool call from part",
			"assistant",
			"",
			0,
			"",
			"",
			"tool",
			"running",
			"active",
			"tool call",
		},
		{"tool call", "assistant", "tool-calls", 1, "", "", "", "", "active", "tool call"},
		{
			"tool call placeholder",
			"assistant",
			"",
			0,
			"",
			"tool-calls",
			"",
			"",
			"active",
			"tool call",
		},
		{"waiting placeholder", "assistant", "", 0, "", "stop", "", "", "active", "waiting"},
		{"waiting", "assistant", "stop", 1, "", "", "", "", "active", "waiting"},
		{
			"max tokens placeholder",
			"assistant",
			"",
			0,
			"",
			"length",
			"",
			"",
			"active",
			"max tokens",
		},
		{"max tokens", "assistant", "length", 1, "", "", "", "", "active", "max tokens"},
		{"done fallback", "assistant", "", 1, "", "", "", "", "completed", "done"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotStatus, gotState := openCodeStatus(
				time.Now().Add(-10*time.Minute),
				tt.latestRole,
				tt.latestFinish,
				tt.latestCompleted,
				tt.latestError,
				tt.lastFinish,
				tt.partType,
				tt.partStatus,
			)
			if gotStatus != tt.wantStatus || gotState != tt.wantState {
				t.Fatalf(
					"openCodeStatus() = (%q, %q), want (%q, %q)",
					gotStatus,
					gotState,
					tt.wantStatus,
					tt.wantState,
				)
			}
		})
	}
}

func TestDiscoverUsesEnvOverride(t *testing.T) {
	dbFile := createTestDB(t)

	result, err := New(config.Config{OpencodePath: dbFile}).Discover()
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(result.Sources) == 0 {
		t.Fatal("expected sources")
	}
	if result.Sources[0].Path != dbFile {
		t.Errorf("source path = %q, want %q", result.Sources[0].Path, dbFile)
	}
	if len(result.Sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(result.Sessions))
	}
}

func TestLoadFromDBMissing(t *testing.T) {
	sessions := loadFromDB("/nonexistent/path.db")
	if len(sessions) != 0 {
		t.Errorf("expected 0 sessions for missing db, got %d", len(sessions))
	}
}

func TestResumeArgs(t *testing.T) {
	args := New(config.Config{}).ResumeArgs("ses_abc", "/home/user/project")
	// cd /home/user/project && opencode -s ses_abc
	if len(args) != 6 || args[0] != "cd" || args[3] != "opencode" {
		t.Errorf("unexpected args: %v", args)
	}
}

func TestResumeArgsNoDir(t *testing.T) {
	args := New(config.Config{}).ResumeArgs("ses_abc", "")
	// opencode -s ses_abc
	if len(args) != 3 || args[0] != "opencode" {
		t.Errorf("unexpected args: %v", args)
	}
}

func TestResumeArgsMini(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		want []string
	}{
		{
			"with dir",
			"/home/user/project",
			[]string{
				"cd", "'/home/user/project'", "&&", "opencode-mini", "-s",
				"'ses_c0ef748f8e2c0356953ffe1c'",
			},
		},
		{
			"no dir",
			"",
			[]string{"opencode-mini", "-s", "'ses_c0ef748f8e2c0356953ffe1c'"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := New(config.Config{}).ResumeArgs(
				"ses_c0ef748f8e2c0356953ffe1c", tt.dir,
			)
			if len(args) != len(tt.want) {
				t.Fatalf("args = %v, want %v", args, tt.want)
			}
			for i := range tt.want {
				if args[i] != tt.want[i] {
					t.Errorf("arg[%d] = %q, want %q", i, args[i], tt.want[i])
				}
			}
		})
	}
}

func TestDbPathConfigOverride(t *testing.T) {
	s := New(config.Config{OpencodePath: "/custom/path.db"})
	if got := s.dbPath(); got != "/custom/path.db" {
		t.Errorf("dbPath() = %q, want /custom/path.db", got)
	}
}

func TestDbPathDefault(t *testing.T) {
	t.Setenv("AIDASH_OPENCODE_DB", "")
	t.Setenv("XDG_DATA_HOME", "/tmp/testdata")
	got := (Source{}).dbPath()
	want := "/tmp/testdata/opencode/opencode.db"
	if got != want {
		t.Errorf("dbPath() = %q, want %q", got, want)
	}
}

func TestDbPathDefaultHome(t *testing.T) {
	t.Setenv("AIDASH_OPENCODE_DB", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", t.TempDir())
	got := (Source{}).dbPath()
	home, _ := os.UserHomeDir()
	var want string
	if runtime.GOOS == "darwin" {
		want = filepath.Join(home, "Library", "Application Support", "opencode", "opencode.db")
	} else {
		want = filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	}
	if got != want {
		t.Errorf("dbPath() = %q, want %q", got, want)
	}
}

func TestDbPathPrefersExistingMacFallbackOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only path preference")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")

	linuxStyle := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(linuxStyle), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(linuxStyle, []byte("db"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	if got := (Source{}).dbPath(); got != linuxStyle {
		t.Fatalf("dbPath() = %q, want %q", got, linuxStyle)
	}
}

func TestDefaultDBPathsReturnsTwo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	paths := defaultDBPaths()
	if len(paths) != 2 {
		t.Fatalf("expected 2 candidate paths, got %d: %v", len(paths), paths)
	}
	if paths[0] == paths[1] {
		t.Fatalf("paths should differ, got %q twice", paths[0])
	}
}

func TestPromptArgs(t *testing.T) {
	args := New(config.Config{}).PromptArgs("it's done")
	want := []string{"--prompt", `'it'"'"'s done'`}
	if len(args) != 2 || args[0] != want[0] || args[1] != want[1] {
		t.Errorf("PromptArgs = %v, want %v", args, want)
	}
}

func createV2Tables(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`CREATE TABLE session_v2 (
		id TEXT PRIMARY KEY,
		parent_id TEXT,
		slug TEXT NOT NULL,
		directory TEXT NOT NULL,
		title TEXT,
		version TEXT NOT NULL,
		summary_additions INTEGER,
		summary_deletions INTEGER,
		summary_files INTEGER,
		model TEXT,
		tokens_input INTEGER DEFAULT 0 NOT NULL,
		tokens_output INTEGER DEFAULT 0 NOT NULL,
		tokens_reasoning INTEGER DEFAULT 0 NOT NULL,
		tokens_cache_read INTEGER DEFAULT 0 NOT NULL,
		tokens_cache_write INTEGER DEFAULT 0 NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create v2 session table: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE session_message (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		type TEXT NOT NULL,
		seq INTEGER NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL,
		data TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create v2 message table: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE session_part (
		message_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		ordinal INTEGER NOT NULL,
		type TEXT NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL,
		data TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create v2 part table: %v", err)
	}
}
