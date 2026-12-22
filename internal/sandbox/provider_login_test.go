package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestFilterCodexLogin(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	login := func(expires time.Time) string {
		claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, expires.Unix()))
		return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":"h.%s.s","refresh_token":"SECRET-R","account_id":"a"},"last_refresh":"2020-01-01T00:00:00Z"}`, claims)
	}
	got, err := filterCodexLogin([]byte(login(now.Add(48*time.Hour))), now)
	if err != nil || strings.Contains(string(got), "SECRET-R") {
		t.Fatalf("the refresh token was copied: %v", err)
	}
	var out struct {
		Tokens      map[string]string `json:"tokens"`
		LastRefresh time.Time         `json:"last_refresh"`
	}
	if err := json.Unmarshal(got, &out); err != nil || out.Tokens["account_id"] != "a" || out.Tokens["access_token"] == "" || !out.LastRefresh.Equal(now) {
		t.Fatalf("login = %+v, %v", out, err)
	}
	for _, unchanged := range []string{login(now.Add(time.Hour)), `{"OPENAI_API_KEY":"k"}`, `{"tokens":{"access_token":"opaque","refresh_token":"r"}}`} {
		if got, err := filterCodexLogin([]byte(unchanged), now); err != nil || string(got) != unchanged {
			t.Errorf("got %s, %v", got, err)
		}
	}
	if _, err := filterCodexLogin([]byte("{broken"), now); err == nil || strings.Contains(err.Error(), "broken") {
		t.Fatalf("err = %v", err)
	}
}

func TestFilterOpenCodeLogins(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	in := fmt.Sprintf(`[{"id":"long","value":{"refresh":"R1","access":"A1","expires":%d}},{"id":"short","value":{"refresh":"R2","expires":%d}},{"id":"key","value":{"key":"K"}}]`,
		now.Add(24*time.Hour).UnixMilli(), now.Add(time.Minute).UnixMilli())
	got, count, err := filterOpenCodeLogins([]byte(in), now)
	if err != nil || count != 3 {
		t.Fatal(count, err)
	}
	for text, want := range map[string]bool{"R1": false, "A1": true, "R2": true, `"K"`: true} {
		if strings.Contains(string(got), text) != want {
			t.Errorf("%s present = %v", text, !want)
		}
	}
}
