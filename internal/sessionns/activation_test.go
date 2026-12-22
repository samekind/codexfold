package sessionns

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/samekind/codexfold/internal/nsroots"

	_ "modernc.org/sqlite"
)

func TestActivateAndDeactivatePreserveSessionTrees(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	mount := filepath.Join(root, "mount")
	nativeRoot := filepath.Join(home, "fold-native")
	writeFixture(t, filepath.Join(home, "sessions", "2026", "07", "12", "active.jsonl"), "active\n")
	writeFixture(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
	createStateDatabase(t, home)
	for _, directory := range []string{"sessions", "archived_sessions"} {
		if err := os.MkdirAll(filepath.Join(mount, directory), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(nativeRoot, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	result, err := Activate(Options{Home: home, Mount: mount, NativeRoot: nativeRoot, MountProbe: healthyMountProbe})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Active || result.Recovered {
		t.Fatalf("activation result = %#v", result)
	}
	assertLink(t, filepath.Join(home, "sessions"), filepath.Join(mount, "sessions"))
	assertLink(t, filepath.Join(home, "archived_sessions"), filepath.Join(mount, "archived_sessions"))
	assertFile(t, filepath.Join(nativeRoot, "sessions", "2026", "07", "12", "active.jsonl"), "active\n")
	assertFile(t, filepath.Join(nativeRoot, "archived_sessions", "archived.jsonl"), "archived\n")

	status, err := Inspect(Options{Home: home, Mount: mount, NativeRoot: nativeRoot})
	if err != nil || !status.Active {
		t.Fatalf("active status = %#v err=%v", status, err)
	}
	result, err = Deactivate(Options{Home: home, Mount: mount, NativeRoot: nativeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if result.Active {
		t.Fatalf("deactivation result = %#v", result)
	}
	assertFile(t, filepath.Join(home, "sessions", "2026", "07", "12", "active.jsonl"), "active\n")
	assertFile(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
	for _, directory := range []string{"sessions", "archived_sessions"} {
		info, err := os.Lstat(filepath.Join(home, directory))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("restored %s = %#v err=%v", directory, info, err)
		}
	}
}

func TestActivateRejectsOrdinaryDirectoryThatLooksLikeMount(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	mount := filepath.Join(root, "mount")
	nativeRoot := filepath.Join(home, "fold-native")
	writeFixture(t, filepath.Join(home, "sessions", "active.jsonl"), "active\n")
	writeFixture(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
	for _, directory := range []string{"sessions", "archived_sessions"} {
		if err := os.MkdirAll(filepath.Join(mount, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	_, err := Activate(Options{
		Home: home, Mount: mount, NativeRoot: nativeRoot,
		MountProbe: func(string) error { return os.ErrInvalid },
	})
	if err == nil {
		t.Fatal("activation must reject an ordinary directory even when it has canonical subdirectories")
	}
	assertFile(t, filepath.Join(home, "sessions", "active.jsonl"), "active\n")
	assertFile(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
}

func TestMountPathsKeepWorkingAfterDeactivation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "用户", ".codex")
	mount := filepath.Join(home, "fold-fs")
	options := Options{Home: home, Mount: mount, NativeRoot: filepath.Join(home, "fold-native"), MountProbe: healthyMountProbe}
	writeFixture(t, filepath.Join(home, "sessions", "a.bin"), "kept\n")
	mounted := filepath.Join(t.TempDir(), "mounted")
	for _, name := range nsroots.Names() {
		if err := os.MkdirAll(filepath.Join(mount, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// No Codex database, and no archived_sessions yet: neither is needed.
	if result, err := Activate(options); err != nil || !result.Active {
		t.Fatalf("activate = %#v err=%v", result, err)
	}
	if err := os.Rename(mount, mounted); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mount, 0o500); err != nil {
		t.Fatal(err)
	}
	result, err := Deactivate(options)
	if err != nil || result.Active || result.Warning != "" {
		t.Fatalf("deactivate = %#v err=%v", result, err)
	}
	assertFile(t, filepath.Join(home, "sessions", "a.bin"), "kept\n")
	assertFile(t, filepath.Join(mount, "sessions", "a.bin"), "kept\n")

	// The next start clears the way for the mount, and only that.
	writeFixture(t, filepath.Join(mount, "note"), "mine\n")
	for range 2 {
		if err := UnlinkRetiredMount(home); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(mount, "sessions")); !os.IsNotExist(err) {
		t.Fatalf("link was left in the mount point: %v", err)
	}
	assertFile(t, filepath.Join(mount, "note"), "mine\n")
	assertFile(t, filepath.Join(home, "sessions", "a.bin"), "kept\n")
}

func TestLegacyTriggersAreRemovedAndRowsLeftAlone(t *testing.T) {
	home := t.TempDir()
	if err := RemoveLegacyTriggers(home); err != nil {
		t.Fatalf("a home without a database: %v", err)
	}
	createStateDatabase(t, home)
	database, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec(`insert into threads values ('session', '/mount/sessions/a');
		create trigger codexfold_normalize_rollout_path_insert after insert on threads begin update threads set rollout_path = 'x'; end;
		create trigger someone_elses after insert on threads begin select 1; end;`); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLegacyTriggers(home); err != nil {
		t.Fatal(err)
	}
	var triggers, path string
	if err := database.QueryRow(`select group_concat(name), (select rollout_path from threads) from sqlite_master where type = 'trigger'`).Scan(&triggers, &path); err != nil {
		t.Fatal(err)
	}
	if triggers != "someone_elses" || path != "/mount/sessions/a" {
		t.Fatalf("triggers=%q path=%q", triggers, path)
	}
}

func TestActivateTakesInADirectoryAddedLater(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	options := Options{Home: home, Mount: mount, NativeRoot: filepath.Join(home, "fold-native"), MountProbe: healthyMountProbe}
	writeFixture(t, filepath.Join(home, "sessions", "a"), "a\n")
	writeFixture(t, filepath.Join(home, "drafts", "b"), "b\n")
	for _, name := range []string{"sessions", "archived_sessions", "drafts"} {
		if err := os.MkdirAll(filepath.Join(mount, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Activate(options); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(home, nsroots.Filename), `{"roots":[{"name":"sessions"},{"name":"archived_sessions","archived":true},{"name":"drafts"}]}`)
	if err := nsroots.Load(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nsroots.Load(t.TempDir()) })
	status, err := Inspect(options)
	if err != nil || status.Active || !slices.Equal(status.Missing, []string{"drafts"}) {
		t.Fatalf("before = %#v err=%v", status, err)
	}
	if status, err = Activate(options); err != nil || !status.Active {
		t.Fatalf("after = %#v err=%v", status, err)
	}
	assertLink(t, filepath.Join(home, "drafts"), filepath.Join(mount, "drafts"))
	assertFile(t, filepath.Join(options.NativeRoot, "sessions", "a"), "a\n")
	assertFile(t, filepath.Join(options.NativeRoot, "drafts", "b"), "b\n")

	// An interrupted move of the new directory puts back that one alone.
	if err := writeJournal(options, journal{Version: 1, Action: actionActivate, Roots: []string{"drafts"}}); err != nil {
		t.Fatal(err)
	}
	if status, err = Recover(options); err != nil || !slices.Equal(status.Missing, []string{"drafts"}) {
		t.Fatalf("recovered = %#v err=%v", status, err)
	}
	assertFile(t, filepath.Join(home, "drafts", "b"), "b\n")
	assertLink(t, filepath.Join(home, "sessions"), filepath.Join(mount, "sessions"))
}

func TestRecoverRollsBackInterruptedActivation(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	mount := filepath.Join(root, "mount")
	nativeRoot := filepath.Join(home, "fold-native")
	writeFixture(t, filepath.Join(home, "sessions", "active.jsonl"), "active\n")
	writeFixture(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
	if err := os.MkdirAll(nativeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(home, "sessions"), filepath.Join(nativeRoot, "sessions")); err != nil {
		t.Fatal(err)
	}
	options := Options{Home: home, Mount: mount, NativeRoot: nativeRoot}
	if err := writeJournal(options, journal{Version: 1, Action: actionActivate}); err != nil {
		t.Fatal(err)
	}

	result, err := Recover(options)
	if err != nil {
		t.Fatal(err)
	}
	if result.Active || !result.Recovered {
		t.Fatalf("recovery result = %#v", result)
	}
	assertFile(t, filepath.Join(home, "sessions", "active.jsonl"), "active\n")
	assertFile(t, filepath.Join(home, "archived_sessions", "archived.jsonl"), "archived\n")
	if _, err := os.Stat(journalPath(options)); !os.IsNotExist(err) {
		t.Fatalf("journal remained after recovery: %v", err)
	}
}

func writeFixture(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("file %s = %q err=%v", path, got, err)
	}
}

func assertLink(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.Readlink(path)
	if err != nil || filepath.Clean(got) != filepath.Clean(want) {
		t.Fatalf("link %s = %q err=%v", path, got, err)
	}
}

func healthyMountProbe(string) error { return nil }

func createStateDatabase(t *testing.T, home string) {
	t.Helper()
	database, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`create table threads (id text primary key, rollout_path text not null)`); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
}
