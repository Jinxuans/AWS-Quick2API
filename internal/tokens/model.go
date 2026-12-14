package tokens

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CalibrationFile is the name of a calibration in the data directory. The
// gateway reads it at startup; without one it counts with Builtin.
const CalibrationFile = "token_calibration.json"

// calibrationVersion names the feature set a calibration's weights belong to.
// Changing the features changes it, so a calibration of other features is
// refused instead of misread.
const calibrationVersion = 1

// Calibration is one measurement of Claude's tokenizer through Quick: a
// weight per feature fitted to the measured texts, and how far the fit was
// from texts it was not fitted to.
type Calibration struct {
	Version    int       `json:"version"`
	MeasuredAt time.Time `json:"measured_at"`
	// Model is the Quick model the texts were sent to. Quick's tiers share
	// one tokenizer, so the weights count for all of them.
	Model string `json:"model"`
	// Baseline is the prompt Quick reported for an empty text: its own
	// system prompt and tools, which every measurement subtracted.
	Baseline int `json:"baseline_tokens"`
	// Samples counts the measured texts the weights were fitted to.
	Samples   int                `json:"samples"`
	Accuracy  Accuracy           `json:"accuracy"`
	Intercept float64            `json:"intercept"`
	Weights   map[string]float64 `json:"weights"`
}

// Counter counts tokens with the weights of one calibration. It is safe for
// concurrent use: its weights never change, and the blocks it remembers
// having counted (countMemo) change how fast it counts, never what.
type Counter struct {
	weights   [numFeatures]float64
	intercept float64
	about     string
	memo      *countMemo
}

//go:embed builtin.json
var builtinJSON []byte

var builtin = sync.OnceValue(func() *Counter {
	var c Calibration
	if err := json.Unmarshal(builtinJSON, &c); err != nil {
		panic("tokens: built-in calibration: " + err.Error())
	}
	m, err := c.Counter()
	if err != nil {
		panic("tokens: built-in calibration: " + err.Error())
	}
	m.about = "built-in calibration, " + c.summary()
	return m
})

// Builtin returns the calibration measured for this version of the gateway.
func Builtin() *Counter { return builtin() }

// Load returns the calibration saved at path, and Builtin when no file is
// there.
func Load(path string) (*Counter, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Builtin(), nil
	}
	if err != nil {
		return nil, err
	}
	var c Calibration
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m, err := c.Counter()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m.about = path + ", " + c.summary()
	return m, nil
}

// Counter returns the counter of c's weights. Every feature needs a finite,
// non-negative weight and no other name may appear.
func (c Calibration) Counter() (*Counter, error) {
	if c.Version != calibrationVersion {
		return nil, fmt.Errorf("calibration version %d, this gateway reads version %d: run quick2api calibrate again", c.Version, calibrationVersion)
	}
	if len(c.Weights) != numFeatures {
		return nil, fmt.Errorf("calibration has %d weights, want %d", len(c.Weights), numFeatures)
	}
	m := &Counter{intercept: c.Intercept, memo: newCountMemo(countMemoGeneration)}
	for i, name := range featureNames {
		w, ok := c.Weights[name]
		if !ok {
			return nil, fmt.Errorf("calibration has no weight for %s", name)
		}
		m.weights[i] = w
	}
	for i := range numFeatures + 1 {
		w := m.intercept
		if i < numFeatures {
			w = m.weights[i]
		}
		if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
			return nil, fmt.Errorf("calibration weight %v is not a finite non-negative number", w)
		}
	}
	return m, nil
}

// Save writes c to path, replacing a file there whole.
func (c Calibration) Save(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(data, '\n'))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func (c Calibration) summary() string {
	return fmt.Sprintf("measured %s through %s on %d texts, held-out error %.1f%% per text, %+.1f%% in total",
		c.MeasuredAt.UTC().Format("2006-01-02"), c.Model, c.Samples, 100*c.Accuracy.MeanAbsError, 100*c.Accuracy.TotalError)
}

// String says which calibration m counts with.
func (m *Counter) String() string { return m.about }

// Text returns the tokens of text.
func (m *Counter) Text(text string) int { return int(math.Round(m.estimate(text))) }

// estimate is the unrounded count of text: at least one token for any text.
func (m *Counter) estimate(text string) float64 {
	if text == "" {
		return 0
	}
	f := features(text)
	tokens := m.intercept
	for i, w := range m.weights {
		tokens += w * f[i]
	}
	return max(tokens, 1)
}
