package quota

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	maxDatabaseBytes = 64 << 20
	maxMessages      = 2048
	compactThreshold = 4 << 20
)

var usageID = regexp.MustCompile(`^[a-zA-Z0-9._:/@+-]{1,128}$`)

type ledgerEntry struct {
	At time.Time `json:"time"`
	openCodeMessage
}

func validTokens(t openCodeTokens) bool {
	for _, v := range []float64{t.Input, t.Output, t.Reasoning, t.Cache.Read, t.Cache.Write} {
		if v < 0 || v > 100_000_000 || math.Trunc(v) != v {
			return false
		}
	}
	return true
}

func (u *Usage) addMessage(msg openCodeMessage) {
	if u.Models == nil {
		u.Models = make(map[string]openCodeTokens)
	}
	t := u.Models[msg.Model.ID]
	t.Input += msg.Tokens.Input
	t.Output += msg.Tokens.Output
	t.Reasoning += msg.Tokens.Reasoning
	t.Cache.Read += msg.Tokens.Cache.Read
	t.Cache.Write += msg.Tokens.Cache.Write
	u.Models[msg.Model.ID] = t
}

// SQLite opens sidecars by name. Give it only private copies of checked
// regular files, including any uncheckpointed WAL after cancellation.
func copyDatabaseFile(src *os.File, path string) error {
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, io.LimitReader(src, maxDatabaseBytes))
	return errors.Join(err, dst.Close())
}

func harvestOpenCode(ctx context.Context, root *os.Root, path string, start, now time.Time) (u Usage, err error) {
	rel := filepath.FromSlash(".local/share/opencode/opencode.db")
	db, err := openRegular(root, rel, maxDatabaseBytes)
	if err != nil || db == nil {
		return u, err
	}
	defer db.Close()
	tmp, err := os.MkdirTemp("", "g8s-usage-*")
	if err != nil {
		return u, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	local := filepath.Join(tmp, "opencode.db")
	if err := copyDatabaseFile(db, local); err != nil {
		return u, err
	}
	wal, err := openRegular(root, rel+"-wal", maxDatabaseBytes)
	if err != nil {
		return u, err
	}
	if wal != nil {
		defer wal.Close()
		if err := copyDatabaseFile(wal, local+"-wal"); err != nil {
			return u, err
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	err = eachOpenCodeMessage(ctx, local, start, maxMessages, func(at time.Time, msg openCodeMessage) error {
		if at.Before(start) || at.After(now) || !validTokens(msg.Tokens) || !usageID.MatchString(msg.Model.ID) || !usageID.MatchString(msg.Model.ProviderID) {
			return nil
		}
		u.addMessage(msg)
		return enc.Encode(ledgerEntry{at, msg})
	})
	if err != nil || buf.Len() == 0 {
		return u, err
	}
	return u, withQuotaLock(ctx, path, func() error { return appendLedger(ctx, path, buf.Bytes(), now) })
}

func appendLedger(ctx context.Context, path string, data []byte, now time.Time) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() <= compactThreshold {
		return err
	}
	var kept bytes.Buffer
	enc := json.NewEncoder(&kept)
	err = readLedger(ctx, path, now.AddDate(0, 0, -32), func(at time.Time, msg openCodeMessage) error {
		return enc.Encode(ledgerEntry{at, msg})
	})
	if err != nil {
		return err
	}
	if int64(kept.Len()) >= info.Size() {
		return nil
	}
	return writeCache(path, kept.Bytes())
}

func readLedger(ctx context.Context, path string, since time.Time, visit func(time.Time, openCodeMessage) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row ledgerEntry
		if json.Unmarshal(scanner.Bytes(), &row) != nil {
			continue // a crash can leave one partial line; keep the rest
		}
		if !row.At.Before(since) {
			if err := visit(row.At, row.openCodeMessage); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}
