package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/storage"
	"github.com/spf13/cobra"
)

type packCollectResult struct {
	Ran    bool                    `json:"ran"`
	Result storage.StorageGCResult `json:"result"`
}

// newPackCollectCommand is the child the service hands old-generation cleanup
// to: proving that nothing else needs a generation reads and hashes a lot.
func newPackCollectCommand() *cobra.Command {
	var codexHome, storeDir string
	var healthyOnly bool
	command := &cobra.Command{
		Use: "collect", Short: "Remove pack generations that CURRENT replaced", Args: cobra.NoArgs, Hidden: true,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			store := resolveFoldStore(home, storeDir)
			collected := packCollectResult{Ran: true}
			if healthyOnly {
				collected.Result, collected.Ran, err = startupStorageGC(command.Context(), store)
			} else {
				collected.Result, err = collectOldGenerations(command.Context(), store)
			}
			if err != nil {
				return err
			}
			return writeJSON(command, collected)
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().BoolVar(&healthyOnly, "healthy-only", false, "Skip a store that fails verification")
	return command
}

func collectInChild(ctx context.Context, store string, healthyOnly bool) (storage.StorageGCResult, bool, error) {
	args := []string{"pack", "collect", "--store", store}
	if healthyOnly {
		args = append(args, "--healthy-only")
	}
	output, err := runEnrollmentChild(ctx, args)
	if err != nil {
		return storage.StorageGCResult{}, false, err
	}
	var collected packCollectResult
	if err := json.Unmarshal(output, &collected); err != nil {
		return storage.StorageGCResult{}, false, fmt.Errorf("decode collection result: %w", err)
	}
	return collected.Result, collected.Ran, nil
}

// serviceStartupStorageGC is startupStorageGC for the running service.
func serviceStartupStorageGC(ctx context.Context, store string) (storage.StorageGCResult, bool, error) {
	if !hasPotentialStartupPackGCCandidate(store) {
		_, _ = pack.RemoveAbandonedBuilds(store)
		return storage.StorageGCResult{}, false, nil
	}
	return collectInChild(withBackgroundWork(ctx), store, true)
}

// isManagedSessionBusy also recognises the refusal of a child process, which
// arrives as text.
func isManagedSessionBusy(err error) bool {
	return err != nil && (errors.Is(err, storage.ErrManagedSessionBusy) || strings.Contains(err.Error(), storage.ErrManagedSessionBusy.Error()))
}
