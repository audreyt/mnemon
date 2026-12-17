package shadow

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestAutomaticBatchAndAmbiguousSeed(t *testing.T) {
	base := filepath.Join(t.TempDir(), "store # % 中文")
	j, err := Open(base, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err = j.Enable([]byte(`{"left":[[1]],"right":[[0,1]]}`)); err == nil {
		t.Fatal("partial seed accepted")
	}
	var h Head
	h.Left[0][2] = 1
	h.Right[0][1] = 1
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.Enable(raw); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 8; i++ {
		if _, err = j.db.Exec(`INSERT INTO events(source,generation) VALUES('auto',0);`); err != nil {
			t.Fatal(err)
		}
		for _, r := range []struct {
			id   string
			rank int
			x    string
		}{{"a", 1, "[1,1,1,0.5,0,0,0,0]"}, {"b", 2, "[1,1,0.5,0.5,0,0,0,0]"}} {
			if _, err = j.db.Exec("INSERT INTO candidates(event,memory,original,proposal,margin,features) VALUES(?,?,?,?,0,?)", i, r.id, r.rank, r.rank, r.x); err != nil {
				t.Fatal(err)
			}
		}
		if err = j.Feedback(int64(i), map[string]string{"a": "skipped", "b": "used"}); err != nil {
			t.Fatal(err)
		}
		s, err := j.Status()
		if err != nil {
			t.Fatal(err)
		}
		if s.Generation != i/8 || s.Pending != 2*i%16 {
			t.Fatalf("unexpected training at %d: %+v", i, s)
		}
	}
}
