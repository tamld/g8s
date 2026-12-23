package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/signing"
)

const s0Usage = "Usage: g8s s0 <keygen|approve> [flags]"

// s0Request is what a coordinator asks the human to sign. It grants nothing.
type s0Request struct {
	TaskID         string   `json:"task_id"`
	Worktree       string   `json:"worktree"`
	ApplyPaths     []string `json:"apply_paths"`
	DeletePaths    []string `json:"delete_paths"`
	ChecksDigest   string   `json:"checks_digest"`
	ArtifactDigest string   `json:"artifact_digest"`
}

// s0Prompter asks the human. Tests replace it; the real one needs a terminal.
type s0Prompter interface {
	Line(prompt string) (string, error)
	Secret(prompt string) ([]byte, error)
}

type terminalPrompter struct{ in *bufio.Reader }

var errS0Terminal = errors.New("this command must be run by the human operator in an interactive terminal")

func newTerminalPrompter() (s0Prompter, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stderr.Fd())) {
		return nil, errS0Terminal
	}
	return &terminalPrompter{in: bufio.NewReader(os.Stdin)}, nil
}

func (p *terminalPrompter) Line(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := p.in.ReadString('\n')
	return strings.TrimSpace(line), err
}

func (p *terminalPrompter) Secret(prompt string) ([]byte, error) {
	fmt.Fprint(os.Stderr, prompt)
	secret, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return secret, err
}

func runS0(args []string) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(s0Usage)
		return
	}
	sub := args[0]
	if sub != "keygen" && sub != "approve" {
		exitUsage("s0", sub, "", s0Usage, "", false)
	}
	fs := flag.NewFlagSet("s0 "+sub, flag.ContinueOnError)
	_, traceID, jsonl, _ := cli.AddCommonFlags(fs)
	var request, out, approver string
	ttl := time.Hour
	if sub == "approve" {
		fs.StringVar(&request, "request", "", "request file written by g8s deliver --s0-request")
		fs.StringVar(&out, "out", "", "file for the signed approval")
		fs.StringVar(&approver, "approved-by", "", "name recorded in the approval")
		fs.DurationVar(&ttl, "ttl", ttl, "how long the approval is valid, at most 24h")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		exitUsage("s0", sub, *traceID, err.Error(), s0Usage, *jsonl)
	}
	if fs.NArg() != 0 || (sub == "approve" && (request == "" || out == "" || strings.TrimSpace(approver) == "")) {
		exitUsage("s0", sub, *traceID, "g8s s0 approve needs --request, --out and --approved-by; keygen takes no arguments", s0Usage, *jsonl)
	}
	ask, err := newTerminalPrompter()
	if err != nil {
		exitRuntime("s0", sub, *traceID, cli.CodeDenied, err, "Open a terminal yourself. In Git Bash on Windows use PowerShell or winpty.", *jsonl)
	}
	dbPath, err := databasePath() // deliver looks for the public key beside it
	if err != nil {
		exitRuntime("s0", sub, *traceID, cli.CodeIO, err, "", *jsonl)
	}
	stateDir := filepath.Dir(dbPath)
	var data any
	if sub == "keygen" {
		data, err = s0Keygen(stateDir, ask)
	} else {
		data, err = s0Approve(stateDir, request, out, approver, ttl, time.Now().UTC(), ask, os.Stderr)
	}
	if err != nil {
		exitRuntime("s0", sub, *traceID, cli.CodeDenied, err, "See docs/security/s0-custody-runbook.md", *jsonl)
	}
	env := cli.NewEnvelope("s0_"+sub, "s0", sub, data)
	env.TraceID = *traceID
	if err := cli.WriteResponse(os.Stdout, env, *jsonl); err != nil {
		exitRuntime("s0", sub, *traceID, cli.CodeIO, err, "", *jsonl)
	}
}

func s0Keygen(stateDir string, ask s0Prompter) (any, error) {
	keyPath := filepath.Join(stateDir, signing.S0PrivateKeyFile)
	pubPath := filepath.Join(stateDir, signing.S0PublicKeyFile)
	for _, path := range []string{keyPath, pubPath} {
		if _, err := os.Lstat(path); err == nil {
			return nil, fmt.Errorf("%s exists; move the old key away first to rotate it", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("check %s: %w", path, err)
		}
	}
	pass, err := ask.Secret(fmt.Sprintf("New S0 passphrase (at least %d characters): ", signing.MinS0PassphraseLen))
	if err != nil {
		return nil, fmt.Errorf("read passphrase: %w", err)
	}
	defer clear(pass)
	again, err := ask.Secret("Repeat the passphrase: ")
	if err != nil {
		return nil, fmt.Errorf("read passphrase: %w", err)
	}
	defer clear(again)
	if !bytes.Equal(pass, again) {
		return nil, errors.New("the passphrases differ")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate S0 key: %w", err)
	}
	defer clear(priv)
	sealed, err := signing.EncryptS0Key(priv, pass)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	if err := writeNewFile(keyPath, sealed); err != nil {
		return nil, err
	}
	if err := writeNewFile(pubPath, []byte(hex.EncodeToString(pub)+"\n")); err != nil {
		return nil, errors.Join(err, os.Remove(keyPath))
	}
	return map[string]any{"private_key": keyPath, "public_key": pubPath, "encrypted": true}, nil
}

func s0Approve(stateDir, requestPath, out, approver string, ttl time.Duration, now time.Time, ask s0Prompter, show io.Writer) (any, error) {
	if ttl <= 0 || ttl > harness.MaxS0ApprovalTTL {
		return nil, fmt.Errorf("--ttl must be above 0 and at most %s", harness.MaxS0ApprovalTTL)
	}
	raw, err := os.ReadFile(filepath.Clean(requestPath))
	if err != nil {
		return nil, fmt.Errorf("read request: %w", err)
	}
	var req s0Request
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("parse request: %w", err)
	}
	digest, contents, err := harness.ComputeDeliverableArtifactDigestWithContents(req.Worktree, req.ApplyPaths, req.DeletePaths)
	if err != nil {
		return nil, fmt.Errorf("read the files to approve: %w", err)
	}
	if digest != req.ArtifactDigest {
		return nil, errors.New("the files changed after the request was written; write a new request")
	}

	// %q keeps control characters in worker-chosen names off the terminal.
	fmt.Fprintf(show, "Task %q asks to change trusted files. Changes against HEAD of the current directory:\n", req.TaskID)
	for _, p := range harness.CanonicalizeTCBPaths(req.ApplyPaths) {
		content, ok := contents[p]
		if !ok {
			return nil, fmt.Errorf("the request names %q in an unusual form; write a new request", p)
		}
		fmt.Fprintf(show, "\n  write  %q%s\n%s\n", p, trustedMark(p), printable(s0Diff(p, content)))
	}
	for _, p := range harness.CanonicalizeTCBPaths(req.DeletePaths) {
		fmt.Fprintf(show, "  delete %q%s\n", p, trustedMark(p))
	}
	fmt.Fprintf(show, "Files digest: %s\nValid for: %s\n", digest, ttl)
	answer, err := ask.Line("Type approve to sign exactly these files: ")
	if err != nil {
		return nil, fmt.Errorf("read answer: %w", err)
	}
	if answer != "approve" {
		return nil, errors.New("not approved; nothing was signed")
	}
	priv, err := unlockS0Key(stateDir, ask)
	if err != nil {
		return nil, err
	}
	defer clear(priv)

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("read random nonce: %w", err)
	}
	att := harness.S0ApprovalAttestation{
		ApprovedBy: "human:" + strings.TrimSpace(approver), PrincipalStratum: "S0", Nonce: hex.EncodeToString(nonce),
		IssuedAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(ttl).Format(time.RFC3339Nano),
		TargetPaths:               harness.CanonicalizeTCBPaths(append(append([]string{}, req.ApplyPaths...), req.DeletePaths...)),
		DeterministicChecksPassed: true, ChecksDigest: req.ChecksDigest, ArtifactDigest: digest,
	}
	if err := harness.SignS0ApprovalAttestation(&att, priv); err != nil {
		return nil, err
	}
	signed, err := json.MarshalIndent(att, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode approval: %w", err)
	}
	if err := writeNewFile(filepath.Clean(out), append(signed, '\n')); err != nil {
		return nil, err
	}
	return map[string]any{"approval": out, "task_id": req.TaskID, "expires_at": att.ExpiresAt, "target_paths": att.TargetPaths}, nil
}

// s0Diff shows the snapshot that is about to be signed. The files in the
// worktree can change while the human reads, so the human must not review those.
func s0Diff(path string, content []byte) []byte {
	base, err := exec.Command("git", "show", "HEAD:"+path).Output()
	if err != nil {
		return content // a new file, or no checkout here: show all of it
	}
	old, err := os.CreateTemp("", "g8s-s0-*")
	if err != nil {
		return content
	}
	defer os.Remove(old.Name())
	_, err = old.Write(base)
	if errors.Join(err, old.Close()) != nil {
		return content
	}
	cmd := exec.Command("git", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color", "--text", "--", old.Name(), "-")
	cmd.Stdin = bytes.NewReader(content)
	diff, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(diff) > 0 { // 1 means the files differ
		return diff
	}
	return content
}

// printable escapes what could hide or rewrite text on the terminal, such as
// escape sequences and characters that change the reading direction.
func printable(data []byte) string {
	var b strings.Builder
	for _, r := range string(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))) {
		if r == '\n' || r == '\t' || strconv.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		}
	}
	return b.String()
}

func trustedMark(path string) string {
	if harness.IsTCBPath(path) {
		return "  (trusted)"
	}
	return ""
}

func unlockS0Key(stateDir string, ask s0Prompter) (ed25519.PrivateKey, error) {
	sealed, err := os.ReadFile(filepath.Join(stateDir, signing.S0PrivateKeyFile))
	if err != nil {
		return nil, fmt.Errorf("read the S0 key (create it with g8s s0 keygen): %w", err)
	}
	if !signing.IsEncryptedS0Key(sealed) {
		return nil, errors.New("the S0 key is stored without a passphrase; rotate it with g8s s0 keygen")
	}
	pass, err := ask.Secret("S0 passphrase: ")
	if err != nil {
		return nil, fmt.Errorf("read passphrase: %w", err)
	}
	defer clear(pass)
	priv, err := signing.DecryptS0Key(sealed, pass)
	if err != nil {
		return nil, err
	}
	pinned, err := signing.LoadPublicKeyFile(filepath.Join(stateDir, signing.S0PublicKeyFile))
	if err != nil {
		return nil, err
	}
	if pub, ok := priv.Public().(ed25519.PublicKey); !ok || !pub.Equal(pinned) {
		return nil, errors.New("the S0 public key does not belong to this private key")
	}
	return priv, nil
}

// writeNewFile refuses to replace a file, so a key or approval is never lost.
func writeNewFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, errors.Join(err, os.Remove(path)))
	}
	return nil
}
