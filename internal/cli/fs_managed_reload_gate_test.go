package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// managedReloadGateStore builds a store with two session directories whose
// times are an hour old, as on a machine that has been idle.
func managedReloadGateStore(t *testing.T) string {
	t.Helper()
	store := t.TempDir()
	for _, directory := range []string{"fs/sessions/a", "fs/sessions/b", "fs/retired", "manifests", "packs"} {
		if err := os.MkdirAll(filepath.Join(store, filepath.FromSlash(directory)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(store, "fs", "sessions", "a", "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageManagedReloadGateStore(t, store)
	return store
}

func ageManagedReloadGateStore(t *testing.T, store string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	err := filepath.Walk(store, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func managedReloadGateFingerprint(t *testing.T, store string, version uint64) managedReloadFingerprint {
	t.Helper()
	fingerprint, err := managedReloadFingerprintOf(store, version)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint
}

func TestManagedReloadFingerprintSeesEveryPublicationTheReloadReads(t *testing.T) {
	store := managedReloadGateStore(t)
	base := managedReloadGateFingerprint(t, store, 7)
	if again := managedReloadGateFingerprint(t, store, 7); again.digest != base.digest {
		t.Fatal("an unchanged store produced a different fingerprint")
	}
	if other := managedReloadGateFingerprint(t, store, 8); other.version == base.version {
		t.Fatal("the namespace version is not part of the fingerprint")
	}

	changes := map[string]func(t *testing.T, store string){
		"a state renamed into place": func(t *testing.T, store string) {
			directory := filepath.Join(store, "fs", "sessions", "a")
			temporary := filepath.Join(directory, ".state-primary-1.tmp")
			if err := os.WriteFile(temporary, []byte(`{"generation":2}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(temporary, filepath.Join(directory, "state.json")); err != nil {
				t.Fatal(err)
			}
		},
		"a retirement request": func(t *testing.T, store string) {
			if err := os.WriteFile(filepath.Join(store, "fs", "sessions", "b", "retire.request.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a new session": func(t *testing.T, store string) {
			if err := os.Mkdir(filepath.Join(store, "fs", "sessions", "c"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a new pack generation": func(t *testing.T, store string) {
			if err := os.WriteFile(filepath.Join(store, "packs", "CURRENT"), []byte("gen-2"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a namespace publication": func(t *testing.T, store string) {
			if err := os.WriteFile(filepath.Join(store, "fs", "namespace.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a lock file appearing beside the sessions": func(t *testing.T, store string) {
			if err := os.WriteFile(filepath.Join(store, "fs", "sessions", ".codexfold-initial-x.lease"), []byte("1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a missing directory appearing": func(t *testing.T, store string) {
			if err := os.Mkdir(filepath.Join(store, "fs", "deletions"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			store := managedReloadGateStore(t)
			before := managedReloadGateFingerprint(t, store, 1)
			change(t, store)
			after := managedReloadGateFingerprint(t, store, 1)
			if after.digest == before.digest {
				t.Fatal("the fingerprint did not change")
			}
			if !after.newest.After(before.newest) {
				t.Fatalf("newest change %s did not move past %s", after.newest, before.newest)
			}
		})
	}
}

func TestManagedReloadGateSkipsOnlySettledUnchangedPasses(t *testing.T) {
	store := managedReloadGateStore(t)
	now := time.Now()
	gate := newManagedReloadGate(5 * time.Minute)
	gate.now = func() time.Time { return now }
	fingerprint := managedReloadGateFingerprint(t, store, 3)

	if gate.skip(fingerprint) {
		t.Fatal("skipped before any full pass")
	}
	gate.finish(fingerprint, now, true)
	if !gate.skip(fingerprint) {
		t.Fatal("did not skip an unchanged store after a settled pass")
	}
	if gate.skip(managedReloadGateFingerprint(t, store, 4)) {
		t.Fatal("skipped after the namespace changed")
	}

	if err := os.Mkdir(filepath.Join(store, "fs", "sessions", "c"), 0o700); err != nil {
		t.Fatal(err)
	}
	if gate.skip(managedReloadGateFingerprint(t, store, 3)) {
		t.Fatal("skipped after a session appeared")
	}

	gate.invalidate()
	if gate.skip(fingerprint) {
		t.Fatal("skipped after an in-process change invalidated the gate")
	}

	gate.finish(fingerprint, now, false)
	if gate.skip(fingerprint) {
		t.Fatal("skipped after a pass that left work pending")
	}

	gate.finish(fingerprint, now, true)
	now = now.Add(5 * time.Minute)
	if gate.skip(fingerprint) {
		t.Fatal("skipped past the safety interval")
	}
}

func TestManagedReloadGateDistrustsAFingerprintWithAFreshChange(t *testing.T) {
	store := managedReloadGateStore(t)
	if err := os.Mkdir(filepath.Join(store, "fs", "sessions", "fresh"), 0o700); err != nil {
		t.Fatal(err)
	}
	fingerprint := managedReloadGateFingerprint(t, store, 1)
	gate := newManagedReloadGate(5 * time.Minute)
	gate.finish(fingerprint, time.Now(), true)
	if gate.skip(fingerprint) {
		t.Fatal("trusted a fingerprint whose newest change is inside the timestamp margin")
	}
	ageManagedReloadGateStore(t, store)
	aged := managedReloadGateFingerprint(t, store, 1)
	gate.finish(aged, time.Now(), true)
	if !gate.skip(aged) {
		t.Fatal("did not trust a fingerprint once its changes were old")
	}
}
