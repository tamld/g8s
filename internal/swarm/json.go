package swarm

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

type Item struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Source string `json:"source"`
}

type Claim struct {
	Claim    string `json:"claim"`
	Evidence string `json:"evidence"`
}

type Record struct {
	Item         string  `json:"item"`
	Verifier     string  `json:"verifier"`
	Verdict      string  `json:"verdict"`
	Claims       []Claim `json:"claims"`
	Error        string  `json:"error"`
	LatencyMs    int64   `json:"latency_ms"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
}

func decodeObject(raw string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if strings.TrimSpace(raw[dec.InputOffset():]) != "" || !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return errors.New("expected one JSON object")
	}
	return checkFields(raw)
}

// encoding/json accepts a later field overwriting an earlier vote or ID.
// Walk the already validated object, including its nested claim objects.
func checkFields(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	var objects []map[string]bool
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'):
			objects = append(objects, make(map[string]bool))
		case json.Delim('}'):
			objects = objects[:len(objects)-1]
		default:
			key, ok := token.(string)
			if !ok || !strings.HasPrefix(strings.TrimLeft(raw[dec.InputOffset():], " \t\r\n"), ":") {
				continue
			}
			seen := objects[len(objects)-1]
			if seen[key] || key != strings.ToLower(key) {
				return fmt.Errorf("duplicate or noncanonical field %q", key)
			}
			seen[key] = true
		}
	}
}

func readLines[T any](r io.Reader, validate func(*T) error) ([]T, error) {
	var rows []T
	reader := bufio.NewReader(r)
	for line := 1; ; line++ {
		raw, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if raw == "" {
			break
		}
		var row T
		if err := decodeObject(raw, &row); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if err := validate(&row); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, errors.New("empty JSONL input")
	}
	return rows, nil
}

func ReadItems(r io.Reader) ([]Item, error) {
	seen := make(map[string]bool)
	return readLines(r, func(item *Item) error {
		if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Text) == "" || strings.TrimSpace(item.Source) == "" {
			return errors.New("id, text and source must be non-empty")
		}
		if seen[item.ID] {
			return fmt.Errorf("duplicate item id %q", item.ID)
		}
		seen[item.ID] = true
		return nil
	})
}

func ReadRecords(r io.Reader) ([]Record, error) {
	return readLines(r, func(row *Record) error {
		if strings.TrimSpace(row.Item) == "" || strings.TrimSpace(row.Verifier) == "" {
			return errors.New("item and verifier must be non-empty")
		}
		if row.Error != "" {
			return nil
		}
		if err := row.validate(""); err != nil {
			row.Error = err.Error()
		}
		return nil
	})
}
