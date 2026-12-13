package tokens

import (
	"math"
	"slices"
)

// Sample is a text and the tokens measured for it.
type Sample struct {
	Text   string
	Tokens float64
	// Synthetic marks a generated text that covers characters real texts
	// rarely carry (emoji, kana, base64): it is fitted to, never scored.
	Synthetic bool
}

// MinScoredTokens is the smallest measured sample the error counts: below it
// the few tokens a measurement can be off by (Quick's own prompt varies by
// about five) dominate the ratio. The fit weighs its errors relative to it
// too.
const MinScoredTokens = 200

// Accuracy is how far predictions were from measurements, over the real
// samples of at least MinScoredTokens tokens.
type Accuracy struct {
	Scored       int     `json:"scored"`
	MeanAbsError float64 `json:"mean_abs_error"`
	P90AbsError  float64 `json:"p90_abs_error"`
	MaxAbsError  float64 `json:"max_abs_error"`
	// TotalError is the summed prediction against the summed measurement.
	TotalError float64 `json:"total_error"`
}

// row is one sample as the fit reads it: its features with a constant 1 for
// the intercept, its tokens and the weight of its error.
type row struct {
	x [numFeatures + 1]float64
	y float64
	w float64
}

func rowsOf(samples []Sample) []row {
	rows := make([]row, len(samples))
	for i, sample := range samples {
		f := features(sample.Text)
		copy(rows[i].x[:], f[:])
		rows[i].x[numFeatures] = 1
		rows[i].y = sample.Tokens
		rows[i].w = 1 / max(sample.Tokens, MinScoredTokens)
	}
	return rows
}

// Fit returns the non-negative weights that best predict the samples'
// tokens, minimizing the squared error relative to each sample's size. The
// caller fills in the rest of the calibration.
func Fit(samples []Sample) Calibration {
	rows := rowsOf(samples)
	x := nnls(rows, nil)
	c := Calibration{Version: calibrationVersion, Samples: len(samples), Intercept: x[numFeatures], Weights: make(map[string]float64, numFeatures)}
	for i, name := range featureNames {
		c.Weights[name] = x[i]
	}
	return c
}

// CrossValidate predicts each real sample with weights fitted without it:
// the real samples are dealt into folds in order, and each fold is predicted
// by a fit to the other folds and every synthetic sample. Synthetic samples
// get no prediction (0).
func CrossValidate(samples []Sample, folds int) []float64 {
	rows := rowsOf(samples)
	fold := make([]int, len(samples))
	dealt := 0
	for i, sample := range samples {
		fold[i] = -1
		if !sample.Synthetic {
			fold[i] = dealt % folds
			dealt++
		}
	}
	predicted := make([]float64, len(samples))
	train := make([]int, 0, len(samples))
	for k := range folds {
		train = train[:0]
		for i := range rows {
			if fold[i] != k {
				train = append(train, i)
			}
		}
		x := nnls(rows, train)
		for i := range rows {
			if fold[i] == k {
				predicted[i] = predict(x, rows[i].x)
			}
		}
	}
	return predicted
}

// Predict returns m's count of each sample's text, unrounded.
func (m *Counter) Predict(samples []Sample) []float64 {
	out := make([]float64, len(samples))
	for i, sample := range samples {
		out[i] = m.estimate(sample.Text)
	}
	return out
}

// Score compares predictions with the measurements of the real samples of at
// least MinScoredTokens tokens.
func Score(samples []Sample, predicted []float64) Accuracy {
	var errs []float64
	var measured, sum float64
	for i, sample := range samples {
		if sample.Synthetic || sample.Tokens < MinScoredTokens {
			continue
		}
		errs = append(errs, math.Abs(predicted[i]/sample.Tokens-1))
		measured += sample.Tokens
		sum += predicted[i]
	}
	if len(errs) == 0 {
		return Accuracy{}
	}
	slices.Sort(errs)
	mean := 0.0
	for _, e := range errs {
		mean += e
	}
	return Accuracy{
		Scored:       len(errs),
		MeanAbsError: mean / float64(len(errs)),
		P90AbsError:  errs[int(math.Ceil(0.9*float64(len(errs))))-1],
		MaxAbsError:  errs[len(errs)-1],
		TotalError:   sum/measured - 1,
	}
}

// predict is a fit's estimate for a row's features, at least one token as
// Counter.estimate counts it.
func predict(x, f [numFeatures + 1]float64) float64 {
	tokens := 0.0
	for i, w := range x {
		tokens += w * f[i]
	}
	return max(tokens, 1)
}

// maxSweeps bounds the coordinate descent. The problem has numFeatures+1
// unknowns, so a sweep is cheap; on real measurements about a thousand reach
// the optimum to many digits.
const maxSweeps = 100_000

// nnls minimizes Σ w²(x·features - tokens)² over the rows at idx (all rows
// when idx is nil) subject to x ≥ 0, by cyclic coordinate descent on the
// normal equations: each step minimizes over one weight exactly, so the
// objective never rises and the iteration ends at the constrained optimum.
func nnls(rows []row, idx []int) [numFeatures + 1]float64 {
	const n = numFeatures + 1
	var h [n][n]float64
	var g [n]float64
	scale := 0.0
	add := func(r *row) {
		w2 := r.w * r.w
		for j := range n {
			if r.x[j] == 0 {
				continue
			}
			g[j] += w2 * r.y * r.x[j]
			for k := range n {
				h[j][k] += w2 * r.x[j] * r.x[k]
			}
		}
		scale += w2 * r.y * r.y
	}
	if idx == nil {
		for i := range rows {
			add(&rows[i])
		}
	} else {
		for _, i := range idx {
			add(&rows[i])
		}
	}
	tolerance := 1e-10 * math.Sqrt(scale)
	var x, grad [n]float64
	for j := range n {
		grad[j] = -g[j]
	}
	for range maxSweeps {
		step := 0.0
		for j := range n {
			if h[j][j] <= 0 {
				continue // a feature no row has
			}
			next := max(0, x[j]-grad[j]/h[j][j])
			d := next - x[j]
			if d == 0 {
				continue
			}
			for k := range n {
				grad[k] += h[k][j] * d
			}
			x[j] = next
			step = max(step, math.Abs(d)*math.Sqrt(h[j][j]))
		}
		if step <= tolerance {
			break
		}
	}
	return x
}
