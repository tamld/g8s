package quota

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Cooldown is a provider refusal with a bounded retry time.
type Cooldown struct {
	Provider string    `json:"provider"`
	Window   string    `json:"window,omitempty"`
	Until    time.Time `json:"until"`
	Message  string    `json:"message"`
}

const maxCooldown = 7 * 24 * time.Hour

// longestCooldown bounds a refusal by the window it names.
func longestCooldown(window string) time.Duration {
	if window == Window5h {
		return 5 * time.Hour
	}
	return maxCooldown
}

var (
	commandLimit = regexp.MustCompile(`^You've reached your (5-hour|weekly|monthly) usage limit\.(?: Resets in (.*))?$`)
	codexLimit   = regexp.MustCompile(`^You've hit your usage limit(?:$|[.,: ]+)`)
	retryIn      = regexp.MustCompile(`(?i)try\s+again\s+in\s+(.+)$`)
	durationPart = regexp.MustCompile(`(?i)^([0-9]+)\s*(days?|d|hours?|h|minutes?|m)`)
)

// PlainQuotes replaces the typographic apostrophe that codex prints in its
// refusals, so that one spelling matches.
func PlainQuotes(s string) string { return strings.ReplaceAll(s, "\u2019", "'") }

// ParseLimit accepts a provider diagnostic only at the start of a line.
func ParseLimit(family, stderr string, now time.Time) (Cooldown, bool) {
	stderr = PlainQuotes(stderr)
	if family == "commandcode" {
		// The CLI ends with its refusal. Earlier lines can come from the tools
		// a worker ran, and must not lock the provider.
		stderr = strings.TrimSpace(stderr)
		stderr = stderr[strings.LastIndex(stderr, "\n")+1:]
	}
	for raw := range strings.Lines(stderr) {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "ERROR:") || strings.HasPrefix(line, "Error:") {
			line = strings.TrimSpace(line[6:])
		}
		if len(line) > 2048 {
			continue
		}
		window, delay, ok := limitLine(family, line, now)
		if !ok {
			continue
		}
		if delay <= 0 {
			delay = 15 * time.Minute
		}
		return Cooldown{Provider: family, Window: window, Until: now.Add(min(delay, longestCooldown(window))), Message: line}, true
	}
	return Cooldown{}, false
}

func limitLine(family, line string, now time.Time) (string, time.Duration, bool) {
	if family == "commandcode" {
		if m := commandLimit.FindStringSubmatch(line); m != nil {
			return windowByLabel(m[1]), parseDelay(m[2]), true
		}
	}
	if family != "codex" || !codexLimit.MatchString(line) {
		return "", 0, false
	}
	if m := retryIn.FindStringSubmatch(line); m != nil {
		return "", parseDelay(m[1]), true
	}
	if at, err := time.Parse(time.RFC3339, ProviderRetryAt(line, now)); err == nil {
		return "", at.Sub(now), true
	}
	return "", 0, true
}

func parseDelay(raw string) time.Duration {
	raw = strings.TrimSpace(strings.TrimSuffix(raw, "."))
	var total time.Duration
	for raw != "" {
		m := durationPart.FindStringSubmatch(raw)
		if m == nil {
			return 0
		}
		n, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil {
			return maxCooldown
		}
		unit := time.Minute
		switch strings.ToLower(m[2])[:1] {
		case "d":
			unit = 24 * time.Hour
		case "h":
			unit = time.Hour
		}
		total += time.Duration(min(n, 10080)) * unit
		if total >= maxCooldown {
			return maxCooldown
		}
		raw = strings.TrimSpace(raw[len(m[0]):])
	}
	return total
}

var providerRetryAtPattern = regexp.MustCompile(`(?i)try\s+again\s+at\s+(.+?)(?:\.|\s*$)`)

// ProviderRetryAt preserves the Codex CLI's clock or its original hint.
func ProviderRetryAt(stderr string, now time.Time) string {
	m := providerRetryAtPattern.FindStringSubmatch(stderr)
	if len(m) < 2 {
		return ""
	}
	raw := strings.TrimSpace(m[1])
	if raw == "" {
		return ""
	}
	loc := now.Location()
	layouts := []string{"3:04 PM", "3:04PM", "15:04", "15:04:05"}
	for _, layout := range layouts {
		if ts, err := time.ParseInLocation(layout, raw, loc); err == nil {
			combined := time.Date(now.Year(), now.Month(), now.Day(), ts.Hour(), ts.Minute(), ts.Second(), 0, loc)
			if combined.Before(now) {
				combined = combined.Add(24 * time.Hour)
			}
			return combined.Format(time.RFC3339)
		}
	}
	return raw
}

func cooldownPath(stateDir, family string) string {
	if stateDir == "" || (family != "codex" && family != "commandcode") {
		return ""
	}
	return filepath.Join(stateDir, "quota", "cooldown-"+family+".json")
}

func readCooldown(path string) (Cooldown, error) {
	var cd Cooldown
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cd, nil
	}
	if err != nil {
		return cd, err
	}
	err = json.Unmarshal(data, &cd)
	return cd, err
}

// SetCooldown serializes updates so a shorter refusal cannot end a longer one.
func SetCooldown(stateDir string, cd Cooldown) error {
	path := cooldownPath(stateDir, cd.Provider)
	if path == "" || cd.Until.IsZero() {
		return errors.New("invalid quota cooldown")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return withQuotaLock(ctx, path, func() error {
		old, err := readCooldown(path)
		if err != nil || !cd.Until.After(old.Until) {
			return err
		}
		data, err := json.Marshal(cd)
		if err != nil {
			return err
		}
		return writeCache(path, data)
	})
}

// ActiveCooldown returns a still-active refusal for this CLI family.
func ActiveCooldown(stateDir, family string, now time.Time) (Cooldown, bool) {
	path := cooldownPath(stateDir, family)
	if path == "" {
		return Cooldown{}, false
	}
	cd, err := readCooldown(path)
	if err != nil || cd.Provider != family || !cd.Until.After(now) {
		return Cooldown{}, false
	}
	return cd, true
}
