package codex

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/samekind/codexfold/internal/nsroots"

	_ "modernc.org/sqlite"
)

type Session struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	CWD           string `json:"cwd"`
	RolloutPath   string `json:"rollout_path"`
	ModelProvider string `json:"model_provider"`
	Model         string `json:"model"`
	UpdatedAt     int64  `json:"updated_at"`
	Archived      bool   `json:"archived"`
	GitBranch     string `json:"git_branch,omitempty"`
}

var ErrSessionNotFound = errors.New("Codex session not found")

// ResolveHome finds the Codex home and applies its served-directory settings.
func ResolveHome(explicit string) (string, error) {
	home, err := findHome(explicit)
	if err != nil {
		return "", err
	}
	return home, nsroots.Load(home)
}

func findHome(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return filepath.Clean(explicit), nil
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_HOME")); value != "" {
		return filepath.Clean(value), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

func LoadSessions(home string) ([]Session, error) {
	return loadSessions(home, nil)
}

// LoadSessionsByID reads one fresh snapshot of the requested rows. Missing rows
// remain absent so callers can preserve their existing missing-route handling.
func LoadSessionsByID(home string, ids []string) ([]Session, error) {
	if len(ids) == 0 {
		return []Session{}, nil
	}
	return loadSessions(home, ids)
}

func loadSessions(home string, ids []string) ([]Session, error) {
	dbPath := filepath.Join(home, "state_5.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("locate Codex state database %s: %w", dbPath, err)
	}
	dsn := sqliteReadOnlyDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open Codex state database: %w", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`pragma busy_timeout = 5000`); err != nil {
		return nil, fmt.Errorf("configure Codex state database: %w", err)
	}

	query := `
		select id, title, cwd, rollout_path, model_provider, coalesce(model, ''),
		       updated_at, archived, coalesce(git_branch, '')
		from threads
	`
	var args []any
	if len(ids) > 0 {
		query += " where id in (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	query += " order by updated_at desc"
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query Codex sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sessions := make([]Session, 0)
	for rows.Next() {
		var session Session
		var archived int64
		if err := rows.Scan(
			&session.ID,
			&session.Title,
			&session.CWD,
			&session.RolloutPath,
			&session.ModelProvider,
			&session.Model,
			&session.UpdatedAt,
			&archived,
			&session.GitBranch,
		); err != nil {
			return nil, fmt.Errorf("scan Codex session: %w", err)
		}
		session.Archived = archived != 0
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Codex sessions: %w", err)
	}
	return sessions, nil
}

// LoadSession reads one current session row for a cutover fence without
// materializing the full Codex thread table while the filesystem namespace is
// serialized.
func LoadSession(home string, sessionID string) (Session, error) {
	dbPath := filepath.Join(home, "state_5.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return Session{}, fmt.Errorf("locate Codex state database %s: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return Session{}, fmt.Errorf("open Codex state database: %w", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`pragma busy_timeout = 5000`); err != nil {
		return Session{}, fmt.Errorf("configure Codex state database: %w", err)
	}
	var session Session
	var archived int64
	err = db.QueryRow(`
		select id, title, cwd, rollout_path, model_provider, coalesce(model, ''),
		       updated_at, archived, coalesce(git_branch, '')
		from threads
		where id = ?
	`, sessionID).Scan(
		&session.ID,
		&session.Title,
		&session.CWD,
		&session.RolloutPath,
		&session.ModelProvider,
		&session.Model,
		&session.UpdatedAt,
		&archived,
		&session.GitBranch,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if err != nil {
		return Session{}, fmt.Errorf("read Codex session %s: %w", sessionID, err)
	}
	session.Archived = archived != 0
	return session, nil
}

func sqliteReadOnlyDSN(path string) string {
	return sqliteReadOnlyDSNForOS(path, runtime.GOOS)
}

func sqliteReadOnlyDSNForOS(path string, goos string) string {
	slashPath := filepath.ToSlash(path)
	if goos == "windows" {
		slashPath = strings.ReplaceAll(path, "\\", "/")
	}
	if goos == "windows" && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	uri := &url.URL{Scheme: "file", Path: slashPath}
	query := uri.Query()
	query.Set("mode", "ro")
	uri.RawQuery = query.Encode()
	return uri.String()
}
