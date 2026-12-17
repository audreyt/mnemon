package shadow

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

// Candidate records the actual and proposed positions for one stored insight.
type Candidate struct {
	ID       string  `json:"id"`
	Original int     `json:"original"`
	Proposal int     `json:"proposal"`
	Margin   float64 `json:"margin"`
	Outcome  string  `json:"outcome"`
}

// Event records what was predicted before feedback was available.
type Event struct {
	ID         int64       `json:"event"`
	Source     string      `json:"source"`
	Recorded   int64       `json:"recorded"`
	Generation int         `json:"generation"`
	Candidates []Candidate `json:"candidates"`
}

// Observe scores a complete batch or abstains from recording it. Mixing
// spaces or dropping individual IDs would change the comparison population.
func (j *Journal) Observe(db *store.DB, source string, ids []string) (*Event, error) {
	if source != "auto" && source != "manual" && source != "cli" {
		return nil, fmt.Errorf("expected auto, manual or cli")
	}
	if len(ids) == 0 || len(ids) > 128 {
		return nil, fmt.Errorf("expected 1 to 128 IDs")
	}
	var blobs map[string][]byte
	err := db.InTransaction(func() error {
		stale, err := db.GetSupersededIDs(ids)
		if err != nil {
			return err
		}
		if len(stale) > 0 {
			return fmt.Errorf("superseded candidate")
		}
		blobs, err = db.GetActiveEmbeddings(ids)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(blobs) != len(ids) {
		return nil, fmt.Errorf("missing or duplicate candidate")
	}
	vectors := make([][]float64, len(ids))
	for i, id := range ids {
		v := embed.DeserializeVector(blobs[id])
		var norm float64
		for _, x := range v {
			norm += x * x
		}
		if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) || (i > 0 && len(v) != len(vectors[0])) {
			return nil, fmt.Errorf("incompatible candidate vectors")
		}
		vectors[i] = v
	}
	inputs := features(vectors, source == "auto")
	tx, err := j.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	e := Event{Source: source, Candidates: make([]Candidate, len(ids))}
	var active bool
	var raw []byte
	if err = tx.QueryRow("SELECT enabled,head,generation FROM policy").Scan(&active, &raw, &e.Generation); err != nil {
		return nil, err
	}
	if !active {
		return nil, nil
	}
	var h Head
	if err = json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	if err = h.validate(); err != nil {
		return nil, err
	}
	if err = tx.QueryRow("INSERT INTO events(source,generation) VALUES(?,?) RETURNING id,recorded", source, e.Generation).Scan(&e.ID, &e.Recorded); err != nil {
		return nil, err
	}
	order := make([]int, len(ids))
	for i, id := range ids {
		order[i] = i
		e.Candidates[i] = Candidate{ID: id, Original: i + 1, Margin: h.margin(inputs[i]), Outcome: "unknown"}
	}
	sort.SliceStable(order, func(i, k int) bool { return e.Candidates[order[i]].Margin > e.Candidates[order[k]].Margin })
	for rank, i := range order {
		c := &e.Candidates[i]
		c.Proposal = rank + 1
		encoded, err := json.Marshal(inputs[i])
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT INTO candidates(event,memory,original,proposal,margin,features) VALUES(?,?,?,?,?,?)", e.ID, c.ID, c.Original, c.Proposal, c.Margin, encoded); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("DELETE FROM events WHERE id <= ?", e.ID-2048); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &e, nil
}

// Recent reads saved ranks, never predictions recomputed with today's model.
func (j *Journal) Recent(limit int) ([]Event, error) {
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("--limit must be between 1 and 100")
	}
	rows, err := j.db.Query(`SELECT e.id,e.source,e.recorded,e.generation,c.memory,c.original,c.proposal,c.margin,c.outcome
FROM (SELECT * FROM events ORDER BY id DESC LIMIT ?) e JOIN candidates c ON c.event=e.id
ORDER BY e.id DESC,c.original`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []Event{}
	for rows.Next() {
		var e Event
		var c Candidate
		if err = rows.Scan(&e.ID, &e.Source, &e.Recorded, &e.Generation, &c.ID, &c.Original, &c.Proposal, &c.Margin, &c.Outcome); err != nil {
			return nil, err
		}
		if len(events) == 0 || events[len(events)-1].ID != e.ID {
			events = append(events, e)
		}
		last := &events[len(events)-1]
		last.Candidates = append(last.Candidates, c)
	}
	return events, rows.Err()
}
