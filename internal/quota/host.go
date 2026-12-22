package quota

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/tamld/g8s/internal/pathutil"
)

// HostEnv is the environment of the running process.
func HostEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // every probe then reports a missing source
	}
	return Env{
		Home:     home,
		StateDir: pathutil.DefaultStateDir(),
		CacheDir: filepath.Join(pathutil.DefaultStateDir(), "quota"),
		Now:      time.Now,
		Getenv:   os.Getenv,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
		Fetch: fetchPublic,
	}
}

func fetchPublic(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "g8s-quota/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}
