package shadow

import (
	"errors"
	"fmt"
	"math"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
)

// Features holds the intercept, automatic flag, reciprocal rank and set size,
// then the mean, minimum, maximum and population deviation of peer cosines.
type Features [8]float64

type cosineStats struct {
	n                int
	mean, lo, hi, m2 float64
}

func (s *cosineStats) add(c float64) {
	if s.n == 0 {
		s.lo, s.hi = c, c
	}
	s.lo, s.hi = min(s.lo, c), max(s.hi, c)
	s.n++
	// Welford's update avoids subtracting nearly equal squared means.
	delta := c - s.mean
	s.mean += delta / float64(s.n)
	s.m2 += delta * (c - s.mean)
}

// Cosine is scale invariant. Keep the usual float32 embeddings as-is, but
// prevent overflow or underflow when the embed helper squares extreme values.
func cosineInput(v []float64) []float64 {
	var peak float64
	for _, x := range v {
		peak = max(peak, math.Abs(x))
	}
	if peak >= math.SmallestNonzeroFloat32 && peak <= math.MaxFloat32 {
		return v
	}
	scaled := make([]float64, len(v))
	for i, x := range v {
		scaled[i] = x / peak
	}
	return scaled
}

func features(vectors [][]float64, automatic bool) []Features {
	n := len(vectors)
	rows := make([]Features, n)
	peers := make([]cosineStats, n)
	inputs := make([][]float64, n)
	for i, v := range vectors {
		inputs[i] = cosineInput(v)
		for j := range i {
			c := embed.CosineSimilarity(inputs[i], inputs[j])
			c = min(1, max(-1, c)) // Roundoff can put parallel vectors just outside [-1, 1].
			peers[i].add(c)
			peers[j].add(c)
		}
	}
	for i, s := range peers {
		rows[i] = Features{1, 0, 1 / float64(i+1), 1 / float64(n), s.mean, s.lo, s.hi}
		if automatic {
			rows[i][1] = 1
		}
		if s.n > 0 {
			rows[i][7] = math.Sqrt(max(0, s.m2) / float64(s.n))
		}
	}
	return rows
}

// Head stores Venn's rank-16 factors for the one-hot options unused and used.
type Head struct {
	Left  [16][8]float64 `json:"left"`
	Right [16][2]float64 `json:"right"`
}

func dot(row [8]float64, x Features) float64 {
	var sum float64
	for i, v := range x {
		sum += row[i] * v
	}
	return sum
}

// margin is the raw used score minus the unused score. The shared bias cancels.
func (h *Head) margin(x Features) float64 {
	var score float64
	for i, r := range h.Right {
		score += dot(h.Left[i], x) * (r[1] - r[0])
	}
	return score
}

func (h *Head) validate() error {
	const maxWeight = 16
	var effective Features
	for i, r := range h.Right {
		for _, row := range [][]float64{h.Left[i][:], r[:]} {
			for _, w := range row {
				if math.IsNaN(w) || math.Abs(w) > maxWeight {
					return errors.New("shadow head: non-finite or oversized weight")
				}
			}
		}
		for j, w := range h.Left[i] {
			effective[j] += w * (r[1] - r[0])
		}
	}
	// Even nonzero factors can cancel across ranks or tie both options.
	for _, w := range effective {
		if math.Abs(w) > 1e-12 {
			return nil
		}
	}
	return errors.New("shadow head: degenerate margin")
}

type example struct {
	x    Features
	used bool
}

// refit always starts from the original factors, in the supplied label order.
func refit(seed Head, data []example) (Head, error) {
	if err := seed.validate(); err != nil {
		return Head{}, fmt.Errorf("refit seed: %w", err)
	}
	if len(data) > 1024 {
		return Head{}, errors.New("shadow refit: more than 1024 labels")
	}
	used := 0
	for _, e := range data {
		if e.used {
			used++
		}
		for _, v := range e.x {
			if math.IsNaN(v) || math.Abs(v) > 1+1e-12 {
				return Head{}, errors.New("shadow refit: non-finite or out-of-range feature")
			}
		}
	}
	if used == 0 || used == len(data) {
		return Head{}, errors.New("shadow refit: both used and unused labels required")
	}

	h := seed
	for range 20 {
		h.batchStep(&seed, data)
	}
	if err := h.validate(); err != nil {
		return Head{}, fmt.Errorf("refit result: %w", err)
	}
	return h, nil
}

func (h *Head) batchStep(seed *Head, data []example) {
	// Accumulate the logistic loss gradient in the eight effective weights.
	// tanh keeps the derivative finite even for extreme signed margins.
	var grad Features
	for _, e := range data {
		y := -1.0
		if e.used {
			y = 1
		}
		slope := (math.Tanh(h.margin(e.x)/2) - y) / 2
		for j, v := range e.x {
			grad[j] += slope * v
		}
	}
	for j := range grad {
		grad[j] /= float64(len(data))
	}

	// Scale the step by the sensitivity of the effective weights to both
	// factors. A quadratic penalty pulls each factor back toward its seed.
	const anchor = 0.1
	var sensitivity float64
	for i, r := range h.Right {
		d := r[1] - r[0]
		sensitivity += d*d + 2*dot(h.Left[i], h.Left[i])
	}
	step := 0.25 / (1 + sensitivity)
	for i, r := range h.Right {
		d := r[1] - r[0]
		g := dot(h.Left[i], grad)
		for j, w := range h.Left[i] {
			h.Left[i][j] -= step * (d*grad[j] + anchor*(w-seed.Left[i][j]))
		}
		h.Right[i][0] -= step * (-g + anchor*(r[0]-seed.Right[i][0]))
		h.Right[i][1] -= step * (g + anchor*(r[1]-seed.Right[i][1]))
	}
}
