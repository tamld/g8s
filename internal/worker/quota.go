package worker

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/provider"
	"github.com/tamld/g8s/internal/quota"
)

func (s *Supervisor) attemptStateDir() string {
	if dir := s.scorecardStateDir(); dir != "" {
		return dir
	}
	return filepath.Dir(pathutil.DefaultDatabasePath())
}

func (s *Supervisor) providerCooldown(req taskRequest, code int, stderr string) *quota.Cooldown {
	if code <= 0 {
		return nil
	}
	family := firstNonEmpty(req.family, req.Provider)
	if family == "codex" {
		stderr = provider.RefusalStderr(stderr)
	}
	now := s.clock()
	cd, ok := quota.ParseLimit(family, stderr, now)
	if !ok {
		return nil
	}
	dir := s.attemptStateDir()
	if err := quota.SetCooldown(dir, cd); err != nil {
		fmt.Fprintf(os.Stderr, "[warn] worker: save provider cooldown: %v\n", err)
	}
	if stored, active := quota.ActiveCooldown(dir, family, now); active && stored.Until.After(cd.Until) {
		cd.Until = stored.Until
	}
	return &cd
}
