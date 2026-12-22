package cli

import (
	"fmt"
	"time"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/spf13/cobra"
)

func newPackCommand() *cobra.Command {
	command := &cobra.Command{Use: "pack", Short: "Build and verify packed object generations"}
	command.AddCommand(newPackBuildCommand())
	command.AddCommand(newPackDoctorCommand())
	command.AddCommand(newPackRetireLooseCommand())
	command.AddCommand(newPackCollectCommand())
	return command
}

func newPackRetireLooseCommand() *cobra.Command {
	var workers int
	var codexHome string
	var storeDir string
	var apply bool
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "retire-loose",
		Short: "Retire loose objects only after pack-only recovery verification",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			result, err := pack.RetireLoose(command.Context(), resolveFoldStore(home, storeDir), pack.RetireLooseOptions{Apply: apply, Workers: workers})
			if err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(command, result)
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "generation=%s dry_run=%t candidates=%d candidate_bytes=%s retired=%d retired_bytes=%s actual_reclaimed=%s\n", result.Generation, result.DryRun, result.CandidateCount, formatBytes(result.CandidateBytes), result.RetiredCount, formatBytes(result.RetiredBytes), formatBytes(result.ActualReclaimedBytes))
			return err
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().BoolVar(&apply, "apply", false, "Delete eligible loose objects after pack-only verification")
	command.Flags().IntVar(&workers, "workers", 0, "Verification workers (0: size-aware automatic, at most 4; 1-16: explicit limit)")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}

func newPackBuildCommand() *cobra.Command {
	var codexHome string
	var storeDir string
	var options pack.BuildOptions
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "build",
		Short: "Build a verified immutable pack generation",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			result, err := pack.Build(command.Context(), resolveFoldStore(home, storeDir), options)
			if err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(command, result)
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "generation=%s objects=%d blocks=%d packs=%d raw=%s stored=%s\n", result.Generation, result.ObjectCount, result.BlockCount, result.PackCount, formatBytes(result.RawBytes), formatBytes(result.StoredBytes))
			return err
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().Int64Var(&options.BlockBytes, "block-bytes", 0, "Uncompressed bytes per independently compressed block")
	command.Flags().BoolVar(&options.Incremental, "incremental", true, "Reuse immutable pack files for append-only builds; automatically compact deleted objects or 16+ files; false always compacts")
	command.Flags().Int64Var(&options.PackBytes, "pack-bytes", 0, "Maximum stored bytes per pack file")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}

// packRereadAge is how long a pack file counts as checked before a folding
// cycle rereads it.
const packRereadAge = 30 * 24 * time.Hour

func newPackDoctorCommand() *cobra.Command {
	var codexHome string
	var storeDir string
	var jsonOutput bool
	var newOnly bool
	var rereadBytes int64
	command := &cobra.Command{
		Use:   "doctor",
		Short: "Verify packed objects and complete manifest reconstruction",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			verify := pack.Doctor
			if newOnly {
				verify = pack.ProveCurrent
			}
			store := resolveFoldStore(home, storeDir)
			result, err := verify(command.Context(), store)
			if err != nil {
				return err
			}
			if newOnly && rereadBytes > 0 {
				if _, err := pack.ScrubProven(command.Context(), store, packRereadAge, rereadBytes); err != nil {
					return err
				}
			}
			if newOnly && result.IssueCount != 0 {
				// A folding cycle acts on the exit status alone.
				return fmt.Errorf("pack doctor reported %d issue(s): %s", result.IssueCount, result.Issues[0].Message)
			}
			if jsonOutput {
				return writeJSON(command, result)
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "generation=%s objects=%d verified=%d manifests=%d verified_manifests=%d issues=%d\n", result.Generation, result.ObjectCount, result.VerifiedCount, result.ManifestCount, result.VerifiedManifestCount, result.IssueCount)
			return err
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().Int64Var(&rereadBytes, "reread-bytes", 0, "With --new-only, also reread about this many bytes that were last checked a month ago")
	command.Flags().BoolVar(&newOnly, "new-only", false, "Read back only what no earlier check proved, and fail when something is damaged")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}
