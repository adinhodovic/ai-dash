package opencode

import (
	"database/sql"

	"github.com/adinhodovic/ai-dash/internal/session"
)

func loadV2Sessions(db *sql.DB) []session.Session {
	rows, err := db.Query(`
		SELECT s.id, COALESCE(s.parent_id,''), s.slug, s.directory, COALESCE(s.title,''), s.version,
		       COALESCE(s.summary_additions,0), COALESCE(s.summary_deletions,0), COALESCE(s.summary_files,0),
		       s.time_created, s.time_updated,
		       COALESCE(json_extract(s.model, '$.id'), json_extract(s.model, '$.modelID'), ''),
		       COALESCE((
		           SELECT m.type
		           FROM session_message m
		           WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		           ORDER BY m.seq DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.finish')
		           FROM session_message m
		           WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		           ORDER BY m.seq DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.time.completed')
		           FROM session_message m
		           WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		           ORDER BY m.seq DESC LIMIT 1
		       ), 0),
		       COALESCE((
		           SELECT COALESCE(json_extract(m.data, '$.error.name'), json_extract(m.data, '$.error.type'), '')
		           FROM session_message m
		           WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		           ORDER BY m.seq DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(m.data, '$.finish')
		           FROM session_message m
		           WHERE m.session_id = s.id
		             AND m.type = 'assistant'
		             AND COALESCE(json_extract(m.data, '$.time.completed'), 0) != 0
		           ORDER BY m.seq DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT p.type
		           FROM session_part p
		           WHERE p.message_id = (
		               SELECT m.id
		               FROM session_message m
		               WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		               ORDER BY m.seq DESC LIMIT 1
		           )
		           ORDER BY p.ordinal DESC LIMIT 1
		       ), ''),
		       COALESCE((
		           SELECT json_extract(p.data, '$.state.status')
		           FROM session_part p
		           WHERE p.message_id = (
		               SELECT m.id
		               FROM session_message m
		               WHERE m.session_id = s.id AND m.type IN ('user', 'assistant')
		               ORDER BY m.seq DESC LIMIT 1
		           )
		           ORDER BY p.ordinal DESC LIMIT 1
		       ), ''),
		       COALESCE(s.tokens_input,0) + COALESCE(s.tokens_cache_read,0) + COALESCE(s.tokens_cache_write,0),
		       COALESCE(s.tokens_output,0) + COALESCE(s.tokens_reasoning,0)
		FROM session_v2 s
		ORDER BY s.time_updated DESC
	`)
	if err != nil {
		return nil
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
	return sessions
}
