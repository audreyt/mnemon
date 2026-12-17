package shadow

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
)

func TestFeaturesPeerStatistics(t *testing.T) {
	vectors := [][]float64{{math.MaxFloat64, 0}, {math.SmallestNonzeroFloat64, 0}, {-3, 0}, {0, 2}}
	want := []Features{
		{1, 1, 1, 0.25, 0, -1, 1, math.Sqrt(2.0 / 3)},
		{1, 1, 0.5, 0.25, 0, -1, 1, math.Sqrt(2.0 / 3)},
		{1, 1, 1.0 / 3, 0.25, -2.0 / 3, -1, 0, math.Sqrt2 / 3},
		{1, 1, 0.25, 0.25, 0, 0, 0, 0},
	}

	got := features(vectors, true)
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d", len(got), len(want))
	}
	for i, row := range got {
		for j, v := range row {
			if math.IsNaN(v) || math.Abs(v-want[i][j]) > 1e-14 {
				t.Errorf("row %d feature %d = %v, want %v", i, j, v, want[i][j])
			}
		}
	}
	if vectors[0][0] != math.MaxFloat64 || vectors[1][0] != math.SmallestNonzeroFloat64 {
		t.Fatal("feature extraction rescaled the original vectors")
	}
}

func TestFeaturesZeroOrOnePeer(t *testing.T) {
	vectors := [][]float64{{3, 4}, {1, 0}}
	for n, want := range [][]Features{
		{},
		{{1, 0, 1, 1}},
		{{1, 0, 1, 0.5, 0.6, 0.6, 0.6, 0}, {1, 0, 0.5, 0.5, 0.6, 0.6, 0.6, 0}},
	} {
		if got := features(vectors[:n], false); !slices.Equal(got, want) {
			t.Errorf("n=%d: got %v, want %v", n, got, want)
		}
	}
}

func TestHeadPortableMargin(t *testing.T) {
	var h Head
	h.Left[0] = [8]float64{1, 2, 4}
	h.Left[15] = [8]float64{3: 4, 4: -2, 5: -1, 6: 2, 7: 2}
	h.Right[0], h.Right[15] = [2]float64{2, 5}, [2]float64{-1, -4}
	x := Features{1, 1, 0.5, 0.25, -0.5, -1, 1, 0.5}

	// The two nonzero projections are 5 and 6. Used scores 1, unused scores 4.
	if got := h.margin(x); got != -3 {
		t.Fatalf("margin = %v, want -3", got)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string][][]float64
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 2 || len(wire["left"]) != 16 || len(wire["right"]) != 16 ||
		!slices.Equal(wire["left"][15], h.Left[15][:]) || !slices.Equal(wire["right"][0], h.Right[0][:]) {
		t.Errorf("unexpected portable factors: %s", b)
	}
}

func TestHeadRejectsInvalidFactors(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Head)
	}{
		{"zero", func(h *Head) { *h = Head{} }},
		{"tied options", func(h *Head) { h.Right[0][0] = 1 }},
		{"cancelled ranks", func(h *Head) { h.Left[1][2], h.Right[1][0] = 1, 1 }},
		{"nan", func(h *Head) { h.Left[15][7] = math.NaN() }},
		{"infinity", func(h *Head) { h.Right[15][0] = math.Inf(-1) }},
		{"oversized left", func(h *Head) { h.Left[15][2] = -1e6 }},
		{"oversized right", func(h *Head) { h.Right[15][1] = 1e6 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h Head
			h.Left[0][2], h.Right[0][1] = 1, 1
			tc.edit(&h)
			if err := h.validate(); err == nil {
				t.Fatal("accepted invalid head")
			}
		})
	}
}

func TestRefitImprovesSeparationFromImmutableSeed(t *testing.T) {
	var seed Head
	seed.Left[0][4] = 0.25
	seed.Right[0] = [2]float64{0.5, -0.5}
	positive := Features{1, 0, 1, 0.5, 1, 1, 1, 0}
	negative := Features{1, 0, 1, 0.5, -1, -1, -1, 0}
	data := []example{{positive, true}, {negative, false}}
	original, labels := seed, slices.Clone(data)

	h, err := refit(seed, data)
	if err != nil {
		t.Fatal(err)
	}
	if seed != original || !slices.Equal(data, labels) {
		t.Fatal("refit changed the seed or labels")
	}
	if h.Left == seed.Left || h.Right == seed.Right {
		t.Fatal("expected both factors to learn")
	}
	before := seed.margin(positive) - seed.margin(negative)
	after := h.margin(positive) - h.margin(negative)
	if !(after > before && after > 0 && after < 6) {
		t.Fatalf("want a modest reversal of the wrong preference, gap %v -> %v", before, after)
	}
	again, err := refit(seed, data)
	if err != nil || again != h {
		t.Fatalf("refit did not reproduce the same factors: %v", err)
	}
}

func TestRefitFiniteAtBatchLimit(t *testing.T) {
	var seed Head
	seed.Left[0] = [8]float64{4: 12, 5: 12, 6: 12}
	seed.Right[0] = [2]float64{12, -12}
	data := make([]example, 1024)
	for i := range data {
		sign := float64(2*(i%2) - 1)
		data[i] = example{Features{1, 0, 1, 0.5, sign, sign, sign, 0}, sign > 0}
	}
	h, err := refit(seed, data)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.margin(data[1].x); !(got > -864 && got < 0) {
		t.Fatalf("expected a finite local correction to -864, got %v", got)
	}
}

func TestRefitRejectsUnsafeTraining(t *testing.T) {
	var seed Head
	seed.Left[0][2], seed.Right[0][1] = 1, 1
	pos := example{Features{1, 0, 1, 0.5}, true}
	neg := example{Features{1, 0, 0.5, 0.5}, false}
	batch := slices.Repeat([]example{pos, neg}, 513)
	for _, tc := range []struct {
		name string
		seed Head
		data []example
	}{
		{"bad seed", Head{}, []example{pos, neg}},
		{"empty", seed, nil},
		{"only used", seed, []example{pos, pos}},
		{"only unused", seed, []example{neg, neg}},
		{"too many labels", seed, batch[:1025]},
		{"non-finite", seed, []example{pos, {Features{1, math.NaN()}, false}}},
		{"oversized", seed, []example{neg, {Features{1, math.MaxFloat64}, true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := refit(tc.seed, tc.data); err == nil {
				t.Fatal("accepted unsafe training input")
			}
		})
	}
}
