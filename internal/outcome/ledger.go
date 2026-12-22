// Package outcome records verified worker outcomes and compares packet and model failures.
package outcome

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

type Cost struct {
	Unit   string  `json:"unit"`
	Window string  `json:"window"`
	Value  float64 `json:"value"`
}

type Entry struct {
	TaskID            string    `json:"task_id"`
	TaskClass         string    `json:"task_class"`
	PacketFingerprint string    `json:"packet_fingerprint"`
	PacketExplicit    bool      `json:"packet_explicit"`
	Provider          string    `json:"provider"`
	Model             string    `json:"model"`
	Effort            string    `json:"effort"`
	Verified          string    `json:"verified"`
	Missed            []string  `json:"missed"`
	WrongForm         []string  `json:"wrong_form"`
	Attribution       string    `json:"attribution"`
	Cost              *Cost     `json:"cost,omitempty"`
	Note              string    `json:"note"`
	RecordedAt        time.Time `json:"recorded_at"`
}

func Fingerprint(prompt string) string {
	normalized := strings.TrimRightFunc(strings.ReplaceAll(prompt, "\r\n", "\n"), unicode.IsSpace)
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func (c Cost) validate() error {
	if math.IsNaN(c.Value) || math.IsInf(c.Value, 0) || c.Value < 0 {
		return errors.New("cost value must be finite and non-negative")
	}
	if c.Unit == "usd" && c.Window == "api" {
		return nil
	}
	if c.Unit == "window_pct" && (c.Window == "5h" || c.Window == "week" || c.Window == "month") {
		return nil
	}
	return errors.New("cost requires usd with api or window_pct with 5h, week or month")
}

func fields(names []string) []string {
	result := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			result = append(result, name)
		}
	}
	slices.Sort(result)
	return slices.Compact(result)
}

// Normalize makes the field lists and default attribution canonical before storage.
func (e *Entry) Normalize() {
	e.Missed = fields(e.Missed)
	e.WrongForm = fields(e.WrongForm)
	if e.Attribution == "" {
		e.Attribution = "unknown"
	}
}

func (e Entry) Validate() error {
	e.Normalize()
	return e.validateNormalized()
}

func (e Entry) validateNormalized() error {
	for _, v := range []string{e.TaskClass, e.Provider, e.Model, e.PacketFingerprint} {
		if strings.TrimSpace(v) == "" {
			return errors.New("task_class, provider, model and packet_fingerprint are required")
		}
	}
	switch e.Attribution {
	case "packet", "capability", "unknown":
	default:
		return errors.New("attribution must be packet, capability or unknown")
	}
	hasErrors := len(e.Missed)+len(e.WrongForm) > 0
	switch e.Verified {
	case "fail":
		if !hasErrors {
			return errors.New("fail requires missed or wrong_form fields")
		}
	case "pass":
		if hasErrors {
			return errors.New("pass cannot have missed or wrong_form fields")
		}
	default:
		return errors.New("verified must be pass or fail")
	}
	if e.Cost != nil {
		return e.Cost.validate()
	}
	return nil
}

// Append writes a complete record with a single O_APPEND write, as in routing's scorecard.
// The caller supplies RecordedAt so tests and imported outcomes can use a fixed clock.
func Append(stateDir string, e Entry) error {
	e.Normalize()
	if err := e.validateNormalized(); err != nil {
		return err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "outcomes.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// Read returns complete records in append order. A writer may still be finishing the last line.
func Read(stateDir string) ([]Entry, error) {
	entries := []Entry{}
	f, err := os.Open(filepath.Join(stateDir, "outcomes.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return entries, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	for line := 1; ; line++ {
		b, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, fmt.Errorf("outcomes.jsonl line %d: %w", line, err)
		}
		e.Normalize()
		if err := e.validateNormalized(); err != nil {
			return nil, fmt.Errorf("outcomes.jsonl line %d: %w", line, err)
		}
		entries = append(entries, e)
	}
}
