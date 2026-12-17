package shadow

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

const feedbackBatch = 16

// Comparison counts first-choice hits only when every candidate was reviewed
// and both outcomes occur. Unlabeled examples are not negative evidence.
type Comparison struct {
	Generation    int    `json:"generation"`
	Source        string `json:"source"`
	Events        int    `json:"events"`
	Disagreements int    `json:"different_first"`
	Reviewed      int    `json:"reviewed_mixed"`
	Original      int    `json:"original_hits"`
	Shadow        int    `json:"shadow_hits"`
}

// Status reports future-only evidence for every deployed shadow generation.
type Status struct {
	Enabled     bool         `json:"enabled"`
	Generation  int          `json:"generation"`
	Pending     int          `json:"pending_changes"`
	Trained     int          `json:"trained_labels"`
	Used        int          `json:"used"`
	Skipped     int          `json:"skipped"`
	Unknown     int          `json:"unknown"`
	Comparisons []Comparison `json:"comparisons"`
}

// Status includes disagreements on unreviewed events but scores only completed ones.
func (j *Journal) Status() (Status, error) {
	s := Status{Comparisons: []Comparison{}}
	err := j.db.QueryRow(`SELECT enabled,generation,pending,trained,
    (SELECT count(*) FROM candidates WHERE outcome='used'),
    (SELECT count(*) FROM candidates WHERE outcome='skipped'),
    (SELECT count(*) FROM candidates WHERE outcome='unknown') FROM policy`).Scan(&s.Enabled, &s.Generation, &s.Pending, &s.Trained, &s.Used, &s.Skipped, &s.Unknown)
	if err != nil {
		return s, err
	}
	rows, err := j.db.Query(`WITH batches AS (
 SELECT e.generation,e.source,
 max(c.original=1 AND c.proposal!=1) AS changed,
 min(c.outcome!='unknown') AND count(DISTINCT c.outcome)=2 AS reviewed,
 max(c.original=1 AND c.outcome='used') AS original_hit,
 max(c.proposal=1 AND c.outcome='used') AS shadow_hit
 FROM events e JOIN candidates c ON e.id=c.event GROUP BY e.id
) SELECT generation,source,count(*),sum(changed),sum(reviewed),sum(reviewed*original_hit),sum(reviewed*shadow_hit)
FROM batches GROUP BY generation,source ORDER BY generation DESC,source`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Comparison
		if err = rows.Scan(&c.Generation, &c.Source, &c.Events, &c.Disagreements, &c.Reviewed, &c.Original, &c.Shadow); err != nil {
			return s, err
		}
		s.Comparisons = append(s.Comparisons, c)
	}
	return s, rows.Err()
}

// Feedback applies one review atomically. A correction triggers a fresh fit
// immediately so that retracted labels cannot persist in the next generation.
func (j *Journal) Feedback(event int64, labels map[string]string) error {
	if event <= 0 || len(labels) == 0 {
		return fmt.Errorf("feedback requires an event and at least one label")
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var changes int
	var correction bool
	for id, label := range labels {
		if label != "used" && label != "skipped" && label != "unknown" {
			return fmt.Errorf("invalid outcome")
		}
		var prev string
		if err = tx.QueryRow("SELECT outcome FROM candidates WHERE event=? AND memory=?", event, id).Scan(&prev); err != nil {
			return fmt.Errorf("feedback must name a recorded event and candidate: %w", err)
		}
		if prev == label {
			continue
		}
		if _, err = tx.Exec("UPDATE candidates SET outcome=? WHERE event=? AND memory=?", label, event, id); err != nil {
			return err
		}
		changes++
		correction = correction || prev != "unknown"
	}
	if changes > 0 {
		var pending int
		var enabled bool
		if err = tx.QueryRow("UPDATE policy SET pending=pending+? RETURNING pending,enabled", changes).Scan(&pending, &enabled); err != nil {
			return err
		}
		if !enabled {
			return fmt.Errorf("shadow is disabled")
		}
		if correction || pending >= feedbackBatch {
			if err = fit(tx, correction); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Train consumes pending feedback on demand. The automatic cadence is every
// feedbackBatch label changes, independent of idle time and observation volume.
func (j *Journal) Train() error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var enabled bool
	var pending int
	if err = tx.QueryRow("SELECT enabled,pending FROM policy").Scan(&enabled, &pending); err != nil {
		return err
	}
	if !enabled {
		return fmt.Errorf("shadow is disabled")
	}
	if pending == 0 {
		return fmt.Errorf("no new explicit feedback")
	}
	if err = fit(tx, false); err != nil {
		return err
	}
	var left int
	if err = tx.QueryRow("SELECT pending FROM policy").Scan(&left); err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("need both used and skipped examples")
	}
	return tx.Commit()
}

func fit(tx *sql.Tx, correction bool) error {
	rows, err := tx.Query(`SELECT features,outcome FROM candidates WHERE outcome!='unknown'
ORDER BY event DESC,original LIMIT 1024`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var data []example
	var used int
	for rows.Next() {
		var b []byte
		var outcome string
		if err = rows.Scan(&b, &outcome); err != nil {
			return err
		}
		var x Features
		if err = json.Unmarshal(b, &x); err != nil {
			return err
		}
		if outcome == "used" {
			used++
		}
		data = append(data, example{x: x, used: outcome == "used"})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if used == 0 || used == len(data) {
		if !correction {
			return nil
		}
		_, err = tx.Exec("UPDATE policy SET head=seed,generation=generation+1,pending=?,trained=0", len(data))
		return err
	}
	var seed []byte
	var h Head
	if err = tx.QueryRow("SELECT seed FROM policy").Scan(&seed); err != nil {
		return err
	}
	if err = json.Unmarshal(seed, &h); err != nil {
		return err
	}
	h, err = refit(h, data)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE policy SET head=?,generation=generation+1,pending=0,trained=?", raw, len(data))
	return err
}
