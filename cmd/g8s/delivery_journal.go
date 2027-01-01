package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/receipt"
)

// The plan is installed before touching a destination. Numbered backups
// capture the actual displaced file. A hard link publishes a complete file
// only into an empty name and identifies our own writes during rollback.
type deliveryPlan struct {
	Task, DB, Root, Publication string
	Files                       []deliveryFile
}
type deliveryFile struct {
	Path, Old, New string
}

func fingerprint(b []byte, mode os.FileMode) string {
	return fmt.Sprintf("%o-%x", mode.Perm(), sha256.Sum256(b))
}

func diskFingerprint(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", path)
	}
	b, err := os.ReadFile(path)
	return fingerprint(b, info.Mode()), err
}

func journalFile(dir string, i int, kind string) string {
	return filepath.Join(dir, fmt.Sprintf("%d.%s", i, kind))
}

func stageBytes(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (p *deliveryPlan) stage(dir, source, head string, apply, remove []string, snapshot map[string][]byte) error {
	for i, rel := range append(append([]string{}, apply...), remove...) {
		if !filepath.IsLocal(rel) || !deliverPathSafe(rel) {
			return fmt.Errorf("unsafe destination %q", rel)
		}
		f := deliveryFile{Path: rel}
		dest := filepath.Join(p.Root, rel)
		// Reject symlinked parents, including links to other worktrees.
		for d := filepath.Dir(dest); d != p.Root; d = filepath.Dir(d) {
			if d == filepath.Dir(d) {
				return fmt.Errorf("invalid destination %q", rel)
			}
			fi, err := os.Lstat(d)
			if !os.IsNotExist(err) && (err != nil || !fi.IsDir()) {
				return fmt.Errorf("unsafe parent %s", d)
			}
		}
		listing, err := exec.Command("git", "-C", p.Root, "--literal-pathspecs", "ls-tree", "-z", head, "--", rel).Output()
		if err != nil {
			return fmt.Errorf("read base of %s: %w", rel, err)
		}
		if len(listing) > 0 {
			if !strings.HasPrefix(string(listing), "100") {
				return fmt.Errorf("unsupported base file %s", rel)
			}
			f.Old, err = diskFingerprint(dest)
			if err != nil {
				return fmt.Errorf("changed destination %s: %w", rel, err)
			}
		} else if _, err = os.Lstat(dest); !os.IsNotExist(err) {
			return fmt.Errorf("untracked destination %s", rel)
		}
		if err = exec.Command("git", "-C", p.Root, "--literal-pathspecs", "diff", "--quiet", "--no-ext-diff", head, "--", rel).Run(); err != nil {
			return fmt.Errorf("dirty destination %s", rel)
		}
		if i < len(apply) {
			src := filepath.Join(source, rel)
			info, err := os.Lstat(src)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("cannot stage %s", rel)
			}
			var b []byte
			if snapshot != nil {
				// Tier B must use the exact bytes covered by the S0 approval.
				var ok bool
				b, ok = snapshot[rel]
				if !ok {
					if canon := harness.CanonicalizeTCBPaths([]string{rel}); len(canon) == 1 {
						b, ok = snapshot[canon[0]]
					}
				}
				if !ok {
					return fmt.Errorf("%s: missing approved content for %s", harness.CodeTrustRootDigestMismatch, rel)
				}
			} else if b, err = os.ReadFile(src); err != nil {
				return err
			}
			mode := info.Mode().Perm()
			if mode == 0 {
				mode = 0o644
			}
			if err = stageBytes(journalFile(dir, i, "new"), b, mode); err != nil {
				return err
			}
			f.New = fingerprint(b, mode)
		}
		p.Files = append(p.Files, f)
	}
	return nil
}

// A prepared verify-only Git transaction holds the ref lock until EOF,
// including when the parent dies. It never creates a commit or moves HEAD.
func pinHead(root, head string) (func() error, error) {
	cmd := exec.Command("git", "-C", root, "update-ref", "--stdin")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	release := func() error { return errors.Join(in.Close(), cmd.Wait()) }
	_, err = fmt.Fprintf(in, "start\nverify HEAD %s\nprepare\n", head)
	reader := bufio.NewReader(out)
	for _, want := range []string{"start: ok", "prepare: ok"} {
		line, readErr := reader.ReadString('\n')
		if err != nil || readErr != nil || strings.TrimSpace(line) != want {
			return nil, fmt.Errorf("STALE_HEAD: cannot lock HEAD at %s: %w", head, errors.Join(readErr, release()))
		}
	}
	return release, nil
}

func checkDeadline(until int64) error {
	if until != 0 && time.Now().Unix() >= until {
		return receipt.ErrClaimFenceStale
	}
	return nil
}

func (p *deliveryPlan) publish(temp, dir string, until int64) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = stageBytes(filepath.Join(temp, "plan"), b, 0o600); err != nil {
		return err
	}
	if err = os.Rename(temp, dir); err != nil {
		return err
	}
	deliveryPoint("claimed")
	for i, f := range p.Files {
		dest := filepath.Join(p.Root, f.Path)
		if err = os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err = checkDeadline(until); err != nil {
			return err
		}
		if f.Old != "" {
			backup := journalFile(dir, i, "old")
			if err = os.Rename(dest, backup); err != nil {
				return err
			}
			if got, err := diskFingerprint(backup); err != nil || got != f.Old {
				return fmt.Errorf("changed destination %s", f.Path)
			}
		}
		if f.New != "" {
			if err = checkDeadline(until); err != nil {
				return err
			}
			if err = os.Link(journalFile(dir, i, "new"), dest); err != nil {
				return fmt.Errorf("publish %s without overwriting: %w", f.Path, err)
			}
		}
		deliveryPoint("landed")
		if f.New == "" {
			deliveryPoint("deleted")
		}
	}
	return checkDeadline(until)
}

// Rollback is itself restartable. Never remove another writer's replacement
// or overwrite a new file to restore a backup.
func (p *deliveryPlan) undo(dir string) error {
	for i := len(p.Files) - 1; i >= 0; i-- {
		f := p.Files[i]
		if !filepath.IsLocal(f.Path) || !deliverPathSafe(f.Path) {
			return fmt.Errorf("invalid journal entry %q", f.Path)
		}
		dest := filepath.Join(p.Root, f.Path)
		backup := journalFile(dir, i, "old")
		staged := journalFile(dir, i, "new")
		aside := journalFile(dir, i, "undo")
		if f.New != "" {
			src, err := os.Lstat(staged)
			if err != nil {
				return err
			}
			if live, e := os.Lstat(dest); e == nil && os.SameFile(src, live) {
				if _, e = os.Lstat(aside); !os.IsNotExist(e) {
					return fmt.Errorf("inspect rollback conflict for %s in %s", dest, dir)
				}
				if e = os.Rename(dest, aside); e != nil {
					return e
				}
			}
			if moved, e := os.Lstat(aside); e == nil {
				got, readErr := diskFingerprint(aside)
				if !os.SameFile(src, moved) || readErr != nil || got != f.New {
					if e = os.Link(aside, dest); e != nil {
						return fmt.Errorf("preserved later edit at %s: %w", aside, e)
					}
					if e = os.Remove(aside); e != nil {
						return e
					}
				}
			} else if !os.IsNotExist(e) {
				return e
			}
		}
		old, e := os.Lstat(backup)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if live, e := os.Lstat(dest); e == nil && os.SameFile(live, old) {
			continue
		}
		if e = os.Link(backup, dest); e != nil {
			return fmt.Errorf("original kept at %s, move conflicting file aside and retry: %w", backup, e)
		}
	}
	return nil
}

func recoverDelivery(store *controlplane.Store, dir, db, root string, dry bool) error {
	data, err := os.ReadFile(filepath.Join(dir, "plan"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var p deliveryPlan
	if err = json.Unmarshal(data, &p); err != nil {
		return err
	}
	if dry || p.DB != db || p.Root != root {
		return fmt.Errorf("unfinished delivery in %s, run G8S_DB=%q g8s deliver %s in %s", dir, p.DB, p.Task, p.Root)
	}
	committed, err := store.DeliveryCommitted(context.Background(), p.Task, p.Publication)
	if err != nil {
		return err
	}
	if !committed {
		if err = p.undo(dir); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "recovered interrupted delivery %s (committed=%t)\n", p.Task, committed)
	return clearJournal(dir)
}

func clearJournal(dir string) error {
	// Retire the plan and its data together. A crash during cleanup must
	// never strand a half-removed journal at the live name.
	trash, err := os.MkdirTemp(filepath.Dir(dir), "g8s-retired-")
	if err != nil {
		return err
	}
	if err = os.Rename(dir, filepath.Join(trash, "done")); err != nil {
		return err
	}
	return os.RemoveAll(trash)
}

func (p *deliveryPlan) run(dir, source, head, actor string, apply, remove []string, snapshot map[string][]byte, store *controlplane.Store, task *controlplane.Task, m *receipt.Manager, rc *receipt.WriteReceipt) error {
	temp, err := os.MkdirTemp(filepath.Dir(dir), "g8s-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	p.Publication = filepath.Base(temp)
	if err = checkOneDrive(temp, p.Root); err != nil {
		return err
	}
	if err = p.stage(temp, source, head, apply, remove, snapshot); err != nil {
		return err
	}
	deliveryPoint("staged")
	release, err := pinHead(p.Root, head)
	if err != nil {
		return err
	}
	defer func() {
		if err := release(); err != nil {
			fmt.Fprintf(os.Stderr, "[warn] release HEAD of %s: %v\n", p.Root, err)
		}
	}()
	if !rc.Consumed {
		if _, err = m.ValidateAndConsume(rc.ReceiptID, p.Task); err != nil {
			return err
		}
	}
	return underClaim(rc.ClaimBinding, func(until int64) error {
		err := store.PublishDelivery(context.Background(), p.Task, actor, head, p.Publication, task, func() error {
			return p.publish(temp, dir, until)
		})
		if err != nil {
			return errors.Join(err, recoverDelivery(store, dir, p.DB, p.Root, false))
		}
		deliveryPoint("committed")
		return clearJournal(dir)
	})
}
