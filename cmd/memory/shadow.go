package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/mnemon-dev/mnemon/internal/memory/search"
	"github.com/mnemon-dev/mnemon/internal/memory/shadow"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
	"github.com/spf13/cobra"
)

// Direct CLI reads may opt into a local comparison. OmO reports the final
// client selection instead, after merging queries and removing duplicates.
func observeCLI(db *store.DB, results []search.RecallResult) {
	if readOnly || os.Getenv("MNEMON_SHADOW_CLIENT") == "omo" || len(results) == 0 || len(results) > 128 {
		return
	}
	name := filepath.Base(filepath.Dir(db.Path()))
	if !shadow.Available(dataDir, name) {
		return
	}
	ids := make([]string, 0, len(results))
	for _, row := range results {
		if !row.Superseded {
			ids = append(ids, row.Insight.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	journal, err := shadow.Open(dataDir, name, false)
	if err != nil {
		return
	}
	defer journal.Close()
	// A shadow write must never change the exit code or the output of recall.
	_, _ = journal.Observe(db, "cli", ids)
}

func newShadowCmd() *cobra.Command {
	root := &cobra.Command{Use: "shadow", Short: "Compare a local shadow ranker without changing recall", Long: `Observe the original and proposed orders separately. No score feeds back into recall.
Review an event and label its candidates used, skipped or unknown. Unknown never trains.
The journal is local to the selected store and keeps the last 2048 events.`}
	var seed, source string
	var limit int
	var used, skipped, unknown []string
	run := func(cmd *cobra.Command, args []string) error {
		action := cmd.Name()
		name := resolveStoreName()
		if action != "status" && action != "review" && action != "observe" {
			if err := requireWritableMode("shadow " + action); err != nil {
				return err
			}
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		if action == "observe" && !shadow.Available(dataDir, name) {
			return enc.Encode(nil)
		}
		journal, err := shadow.Open(dataDir, name, action == "enable")
		if action == "status" && errors.Is(err, os.ErrNotExist) {
			return enc.Encode(shadow.Status{})
		}
		if err != nil {
			return fmt.Errorf("open shadow journal: %w", err)
		}
		defer journal.Close()
		switch action {
		case "observe":
			// Only this explicit operation writes a sidecar with --readonly;
			// the primary store is always opened read-only and never migrated.
			db, err := store.OpenLiveReadOnly(cmd.Context(), dataDir, name)
			if err != nil {
				return err
			}
			defer db.Close()
			event, err := journal.Observe(db, source, args)
			if err != nil {
				return err
			}
			return enc.Encode(event)
		case "enable":
			var raw []byte
			if seed != "" {
				raw, err = os.ReadFile(seed)
				if err != nil {
					return err
				}
			}
			if err = journal.Enable(raw); err != nil {
				return err
			}
		case "disable":
			if err = journal.Disable(); err != nil {
				return err
			}
		case "review":
			events, err := journal.Recent(limit)
			if err != nil {
				return err
			}
			return enc.Encode(events)
		case "feedback":
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("expected numeric event ID: %w", err)
			}
			labels := make(map[string]string)
			for label, ids := range map[string][]string{"used": used, "skipped": skipped, "unknown": unknown} {
				for _, k := range ids {
					if _, exists := labels[k]; exists {
						return fmt.Errorf("one label per candidate per review")
					}
					labels[k] = label
				}
			}
			if err = journal.Feedback(id, labels); err != nil {
				return err
			}
		case "train":
			if err = journal.Train(); err != nil {
				return err
			}
		case "status":
		default:
			return fmt.Errorf("unknown shadow action %q", action)
		}
		status, err := journal.Status()
		if err != nil {
			return err
		}
		return enc.Encode(status)
	}
	add := func(use, help string, args cobra.PositionalArgs) *cobra.Command {
		c := &cobra.Command{Use: use, Short: help, Args: args, RunE: run}
		root.AddCommand(c)
		return c
	}
	add("status", "Compare the original and shadow first choices by generation", cobra.NoArgs)
	add("enable", "Initialize a journal or resume local observation", cobra.NoArgs).Flags().StringVar(&seed, "seed", "", "Venn head JSON for initial setup only")
	add("disable", "Pause observations and training, retaining the journal", cobra.NoArgs)
	add("review", "Show recent event IDs, both orders and current labels", cobra.NoArgs).Flags().IntVar(&limit, "limit", 5, "number of events (1-100)")
	add("train", "Fit pending explicit labels now instead of waiting for 16 changes", cobra.NoArgs)
	add("observe ID [ID...]", "Record a comparison in the local journal; primary DB always read-only", cobra.MinimumNArgs(1)).Flags().StringVar(&source, "source", "manual", "auto, manual or cli")
	fb := add("feedback EVENT", "Review a recorded event (one or more labels)", cobra.ExactArgs(1))
	fb.Flags().StringArrayVar(&used, "used", nil, "candidate ID that was useful (repeatable)")
	fb.Flags().StringArrayVar(&skipped, "skipped", nil, "candidate ID deliberately skipped (repeatable)")
	fb.Flags().StringArrayVar(&unknown, "unknown", nil, "candidate ID to withdraw from training (repeatable)")
	return root
}

func init() { rootCmd.AddCommand(newShadowCmd()) }
