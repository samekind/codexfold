package sessionns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/nsroots"

	_ "modernc.org/sqlite"
)

// A client may remember a file by the mount's own path, since that is what
// the namespace links resolve to. Those paths must keep working after the
// namespace is deactivated and the mount is gone, so links back to the plain
// directories take the mount's place.

const retiredMountFile = ".codexfold-retired-mount"

// linkRetiredMount leaves <mount>/<root> pointing at <home>/<root>, and a note
// that it did. The mount must be gone.
func linkRetiredMount(options Options) error {
	if driveRoot(options.Mount) {
		return rewriteDrivePaths(options)
	}
	info, err := os.Lstat(options.Mount)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(options.Mount, 0o700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return nil
	} else if err := os.Chmod(options.Mount, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(options.Home, retiredMountFile), []byte(options.Mount+"\n"), 0o600); err != nil {
		return err
	}
	for _, name := range nsroots.Names() {
		link := filepath.Join(options.Mount, name)
		if _, err := os.Lstat(link); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := createNamespaceLink(filepath.Join(options.Home, name), link); err != nil {
			return fmt.Errorf("keep mount path %s usable: %w", link, err)
		}
	}
	return nil
}

// UnlinkRetiredMount removes the links linkRetiredMount left, before the
// directory becomes a mount point again. Without the note there are none, and
// the mount path is not touched: it may be a live mount waiting for this very
// process to answer.
func UnlinkRetiredMount(home string) error {
	note := filepath.Join(home, retiredMountFile)
	recorded, err := os.ReadFile(note)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	mount := strings.TrimSpace(string(recorded))
	if !filepath.IsAbs(mount) {
		return fmt.Errorf("%s does not name a mount path", note)
	}
	if err := os.Chmod(mount, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range nsroots.Names() {
		link := filepath.Join(mount, name)
		info, err := os.Lstat(link)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !isNamespaceLink(info) {
			continue
		}
		if target, err := os.Readlink(link); err != nil || filepath.Clean(target) != filepath.Join(filepath.Clean(home), name) {
			continue
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	}
	return os.Remove(note)
}

func driveRoot(mount string) bool {
	mount = filepath.Clean(mount)
	return runtime.GOOS == "windows" && len(mount) == 3 && filepath.Dir(mount) == mount
}

const legacyTriggerPrefix = "codexfold_normalize_rollout_path_"

// RemoveLegacyTriggers takes out the triggers versions up to v0.4.0-beta.3
// put in Codex's database. They name one of its columns, so SQLite would
// refuse a Codex upgrade that changes it. The database is only written when a
// trigger is there.
func RemoveLegacyTriggers(home string) error {
	database, err := openCodexDatabase(home)
	if database == nil || err != nil {
		return err
	}
	defer database.Close()
	rows, err := database.Query(`select name from sqlite_master where type = 'trigger' and substr(name, 1, ?) = ?`, len(legacyTriggerPrefix), legacyTriggerPrefix)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		names = append(names, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := database.Exec(`drop trigger if exists "` + strings.ReplaceAll(name, `"`, `""`) + `"`); err != nil {
			return fmt.Errorf("remove %s from Codex's database: %w", name, err)
		}
	}
	return nil
}

// openCodexDatabase returns nil when there is no database to open.
func openCodexDatabase(home string) (*sql.DB, error) {
	path := filepath.Join(home, "state_5.sqlite")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	database, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	if _, err := database.Exec(`pragma busy_timeout = 10000`); err != nil {
		return nil, errors.Join(err, database.Close())
	}
	return database, nil
}

// rewriteDrivePaths is linkRetiredMount for a Windows drive, which leaves
// nothing behind that could hold a link. It runs once, when the user turns
// CodexFold off, and does nothing if the table is not the one it knows.
func rewriteDrivePaths(options Options) error {
	database, err := openCodexDatabase(options.Home)
	if database == nil || err != nil {
		return err
	}
	defer database.Close()
	var known int
	if err := database.QueryRow(`select count(*) from pragma_table_info('threads') where name = 'rollout_path'`).Scan(&known); err != nil || known == 0 {
		return err
	}
	mount := filepath.Clean(options.Mount)
	unc := mountfs.WindowsUNCPath(options.Home, options.Mount)
	transaction, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	for _, prefix := range []string{mount, `\\?\` + mount, unc, `\\?\UNC\` + strings.TrimPrefix(unc, `\\`)} {
		for _, name := range nsroots.Names() {
			from := filepath.Join(prefix, name) + string(filepath.Separator)
			to := filepath.Join(options.Home, name) + string(filepath.Separator)
			if _, err := transaction.Exec(`update threads set rollout_path = ? || substr(rollout_path, length(?) + 1)
				where lower(substr(rollout_path, 1, length(?))) = lower(?)`, to, from, from, from); err != nil {
				return fmt.Errorf("point Codex at its plain directories: %w", err)
			}
		}
	}
	return transaction.Commit()
}
