package worker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// publishFile makes path appear complete: a reader sees the old file or the
// whole new one, never a part of it.
func publishFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err == nil {
		// Windows refuses while somebody has the old file open for a moment.
		for try := 0; ; try++ {
			if err = os.Rename(f.Name(), path); err == nil || runtime.GOOS != "windows" || try == 20 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
