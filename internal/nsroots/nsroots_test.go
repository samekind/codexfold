package nsroots

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSettingsFileReplacesTheDefaults(t *testing.T) {
	t.Cleanup(func() { current.Store(nil) })
	home := t.TempDir()
	if err := Load(home); err != nil || !slices.Equal(Names(), []string{"sessions", "archived_sessions"}) {
		t.Fatalf("defaults = %v err=%v", Names(), err)
	}
	if !Contains("/sessions/2026/a.anything") || Contains("/sessions") || Contains("/sessions/../x") || Contains("/other/a") {
		t.Fatal("default routes are matched wrongly")
	}
	settings := `{"roots":[{"name":"sessions"},{"name":"cold_threads","archived":true}]}`
	if err := os.WriteFile(filepath.Join(home, Filename), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Load(home); err != nil {
		t.Fatal(err)
	}
	if !Is("/cold_threads") || !Archived("/cold_threads/a") || Archived("/sessions/a") || Contains("/archived_sessions/a") {
		t.Fatalf("settings were not applied: %v", All())
	}
	for _, bad := range []string{`{`, `{"roots":[]}`, `{"roots":[{"name":"../x"}]}`, `{"roots":[{"name":"a"},{"name":"a"}]}`} {
		if err := os.WriteFile(filepath.Join(home, Filename), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Load(home); err == nil {
			t.Fatalf("settings %s were accepted", bad)
		}
	}
	if !Is("/cold_threads") {
		t.Fatal("a settings file that cannot be read replaced the last good one")
	}
}
