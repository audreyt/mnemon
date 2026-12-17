package memory

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/shadow"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

func TestShadowCycle(t *testing.T) {
	oldDir, oldStore, oldRead := dataDir, storeName, readOnly
	dataDir, storeName, readOnly = t.TempDir(), "work", false
	t.Cleanup(func() { dataDir, storeName, readOnly = oldDir, oldStore, oldRead })
	t.Setenv("MNEMON_EMBED_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("MNEMON_SHADOW_CLIENT", "")
	db, err := store.Open(store.StoreDir(dataDir, storeName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for i, id := range []string{"a", "b"} {
		insertTestInsight(t, db, id, "private text "+id, "test", []string{"2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"}[i])
		if id == "b" {
			continue // This vector will exist only in the WAL during observe.
		}
		if err = db.UpdateEmbedding(id, embed.SerializeVector([]float64{0, 1})); err != nil {
			t.Fatal(err)
		}
	}
	var seed shadow.Head
	seed.Left[0][2] = 1
	seed.Right[0][0] = 1
	raw, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dataDir, "seed.json")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(ok bool, args ...string) string {
		t.Helper()
		cmd := newShadowCmd()
		var buf bytes.Buffer
		cmd.SetArgs(args)
		cmd.SetOut(&buf)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage = true
		err := cmd.Execute()
		if ok != (err == nil) {
			t.Fatalf("%v: %v %s", args, err, buf.String())
		}
		return buf.String()
	}
	status := func() shadow.Status {
		t.Helper()
		var s shadow.Status
		if err := json.Unmarshal([]byte(run(true, "status")), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	recall := func() string {
		t.Helper()
		var e error
		out := captureStdout(t, func() { e = recallCmd.RunE(recallCmd, []string{"private text b"}) })
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	baseline := recall()
	if status().Enabled || shadow.Available(dataDir, storeName) {
		t.Fatal("enabled without opt-in")
	}
	run(true, "enable", "--seed", file)
	if shadow.Available(dataDir, "other") {
		t.Fatal("another store inherited opt-in")
	}
	// The default --readonly path consumes checkpointed immutable snapshots.
	if _, err = db.Conn().Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	readOnly = true
	run(false, "disable")
	_ = recall()
	if len(status().Comparisons) != 0 {
		t.Fatal("ordinary readonly recall recorded a write")
	}
	// The explicit observer, unlike immutable recall, must see the active WAL.
	if err = db.UpdateEmbedding("b", embed.SerializeVector([]float64{1, 0})); err != nil {
		t.Fatal(err)
	}
	out := run(true, "observe", "--source", "auto", "a", "b")
	if strings.Contains(out, "private") || strings.Contains(out, "features") {
		t.Fatalf("leak: %s", out)
	}
	readOnly = false
	if got := status(); got.Unknown != 2 || got.Used+got.Skipped != 0 || got.Comparisons[0].Disagreements != 1 {
		t.Fatalf("bad first comparison %+v", got)
	}
	run(false, "feedback", "1", "--used", "a", "--skipped", "absent")
	run(false, "feedback", "1", "--used", "a", "--skipped", "a")
	if status().Pending != 0 {
		t.Fatal("partial feedback committed")
	}
	run(true, "feedback", "1", "--used", "a")
	run(true, "feedback", "1", "--used", "a")
	run(false, "train")
	if got := status(); got.Pending != 1 || got.Comparisons[0].Reviewed != 0 {
		t.Fatalf("credit for unanswered row: %+v", got)
	}
	run(true, "feedback", "1", "--skipped", "b")
	run(true, "train")
	run(true, "observe", "--source", "auto", "a", "b")
	var events []shadow.Event
	if err = json.Unmarshal([]byte(run(true, "review")), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Generation != 1 || events[1].Generation != 0 || events[1].Candidates[0].Margin != -1 || events[0].Candidates[0].Margin == -1 {
		t.Fatalf("history changed or training failed: %+v", events)
	}
	if c := status().Comparisons; c[0].Reviewed != 0 || c[1].Original != 1 || c[1].Shadow != 0 {
		t.Fatalf("retroactive scoring: %+v", c)
	}
	run(true, "feedback", "1", "--unknown", "b")
	if s := status(); s.Trained != 0 || s.Generation != 2 || s.Skipped != 0 {
		t.Fatalf("retraction failed: %+v", s)
	}
	if got := recall(); got != baseline {
		t.Fatalf("incumbent changed: %s vs %s", baseline, got)
	}
	count := status().Unknown
	t.Setenv("MNEMON_SHADOW_CLIENT", "omo")
	_ = recall()
	if status().Unknown != count || count != 5 {
		t.Fatal("native capture missing or OmO duplicate")
	}
	run(true, "disable")
	t.Setenv("MNEMON_SHADOW_CLIENT", "")
	if recall() != baseline || status().Unknown != count || status().Enabled {
		t.Fatal("disabled capture")
	}
	run(true, "enable")
	if status().Generation != 2 {
		t.Fatal("resuming reset history")
	}
}
