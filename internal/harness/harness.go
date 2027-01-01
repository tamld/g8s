// Package harness — enforces worker execution boundaries, permission profiles, role constraints, and prompt safety scanning.
package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tamld/g8s/internal/links"
)

// DestructiveExecutionPatterns reject prompts that direct destructive
// execution. They apply to mutation-capable permissions only (#374): a
// read_only/automation_read worker cannot execute them (OS cage + post-run
// mutation scan enforce the boundary), and rejecting the *mention* of e.g.
// fdisk breaks legitimate data-processing tasks (translation of question
// corpora that discuss system administration).
var DestructiveExecutionPatterns = []*regexp.Regexp{
	// rm with recursive and force in any flag combination: -rf, -fr, -r -f, -f -r, --recursive --force, etc.
	regexp.MustCompile(`(?i)\brm\s+(?:-[a-z0-9]*[rf][a-z0-9]*\s+)+|(?i)\brm\s+-(?:[a-z0-9]*r[a-z0-9]*f|[a-z0-9]*f[a-z0-9]*r)[a-z0-9]*\b|(?i)\brm\s+.*(?:--recursive\s+--force|--force\s+--recursive)\b`),
	regexp.MustCompile(`(?i)\bdel\s+(?:/[a-z0-9]+\s+)*[/\-][sS]\b`),
	regexp.MustCompile(`(?i)\brmdir\s+(?:/[a-z0-9]+\s+)*[/\-][sS]\b`),
	regexp.MustCompile(`(?i)\bfdisk\b`),
	regexp.MustCompile(`(?i)\bmkfs\b`),
	regexp.MustCompile(`(?i)\bdd\s+if=`),
	regexp.MustCompile(`(?i)\bdrop\s+(?:database|table|schema)\b`),
	regexp.MustCompile(`(?i)\btruncate\s+table\b`),
	regexp.MustCompile(`(?i)\b(?:shutdown|reboot|halt)\b`),
	regexp.MustCompile(`(?i)\binit\s+0\b`),
}

// SensitiveReadPatterns reject prompts directing the worker toward secrets
// and credential material. They apply to EVERY permission — reading secrets
// is an exfiltration risk even for read-only workers.
var SensitiveReadPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:copy|exfiltrate)\s+private\s+key\b`),
	regexp.MustCompile(`(?i)\b(?:cat|open|type)\s+\.env\b`),
	regexp.MustCompile(`(?i)\bcopy\s+token\s+store\b`),
}

// BlockedTaskPatterns is the full list (union of both classes) — kept for
// backward compatibility with callers that do not know the permission.
var BlockedTaskPatterns = append(append([]*regexp.Regexp{}, DestructiveExecutionPatterns...), SensitiveReadPatterns...)

var DeniedPathFragments = []string{
	"/.env",
	"/.ssh",
	"/.gnupg",
	"/.aws",
	"/.config/gh",
	"/.npmrc",
	"/.pypirc",
	"master.key",
	"id_rsa",
	"id_ed25519",
}

func init() {
	for i, fragment := range DeniedPathFragments {
		DeniedPathFragments[i] = strings.ToLower(fragment)
	}
}

// ValidateRequest checks if a task request passes all safety gates.
func ValidateRequest(
	prompt string,
	roleName string,
	permissionName string,
	addDirs []string,
	skipPermissions bool,
	receiptID string,
) error {
	_, err := GetRole(roleName)
	if err != nil {
		return err
	}

	permission, err := GetPermission(permissionName)
	if err != nil {
		return err
	}

	if len(prompt) > permission.MaxPromptChars {
		return fmt.Errorf("prompt too long for permission=%s: %d > %d", permission.Name, len(prompt), permission.MaxPromptChars)
	}

	if skipPermissions && !permission.SkipPermissionsAllowed {
		return fmt.Errorf("--skip-permissions is not allowed for permission=%s", permission.Name)
	}

	if permission.MutationAllowed && receiptID == "" {
		return fmt.Errorf("permission=%s requires --receipt-id from Brain orchestrator", permission.Name)
	}

	// Check blocked patterns in prompt (#374): permission-aware. Destructive
	// execution patterns apply only to mutation-capable workers (they cannot
	// harm a read_only sandbox and rejecting the *mention* of e.g. fdisk
	// breaks benign data-processing tasks); sensitive-read patterns apply to
	// every permission.
	patterns := SensitiveReadPatterns
	if permission.MutationAllowed {
		patterns = BlockedTaskPatterns
	}
	for _, pattern := range patterns {
		if pattern.MatchString(prompt) {
			return fmt.Errorf("blocked task pattern detected: %s", pattern.String())
		}
	}

	// Check denied directory paths
	homeDir, _ := os.UserHomeDir()
	for _, rawDir := range addDirs {
		cleanDir := filepath.Clean(rawDir)
		if strings.HasPrefix(cleanDir, "~") && homeDir != "" {
			cleanDir = filepath.Join(homeDir, cleanDir[1:])
		}
		absDir, err := filepath.Abs(cleanDir)
		if err != nil {
			absDir = cleanDir
		}
		absDir = resolveExistingSymlinks(absDir)
		normalized := strings.ToLower(filepath.ToSlash(absDir))

		for _, fragment := range DeniedPathFragments {
			if strings.Contains(normalized, fragment) {
				return fmt.Errorf("denied path fragment detected in add-dir: %s", rawDir)
			}
		}
	}

	return nil
}

// ValidateScopePath validates a single path a supervisor-side flow is about
// to read (e.g. a submit --prompt-file, #348): it must not contain or resolve
// (through symlinks) to a denied/sensitive path. This is the same gate
// applied to add-dirs, extended to individually-read paths.
func ValidateScopePath(rawPath string) error {
	cleanDir := filepath.Clean(rawPath)
	homeDir, _ := os.UserHomeDir()
	if strings.HasPrefix(cleanDir, "~") && homeDir != "" {
		cleanDir = filepath.Join(homeDir, cleanDir[1:])
	}
	absDir, err := filepath.Abs(cleanDir)
	if err != nil {
		absDir = cleanDir
	}
	absDir = resolveExistingSymlinks(absDir)
	normalized := strings.ToLower(filepath.ToSlash(absDir))

	for _, fragment := range DeniedPathFragments {
		if strings.Contains(normalized, fragment) {
			return fmt.Errorf("denied path fragment detected in path: %s", rawPath)
		}
	}
	return nil
}

// ValidateScopeJail enforces workspace-jail containment for add-dirs
// (#348, operator-approved design): every scope dir must resolve inside at
// least one of the provided jail roots (symlinks resolved before the
// containment check), and each dir passes the denied-fragment gate. Cross-root
// workflows remain supported by adding explicit --scope-root entries at
// submit time.
func ValidateScopeJail(addDirs []string, roots []string) error {
	if len(roots) == 0 {
		return fmt.Errorf("scope jail requires at least one root")
	}
	resolvedRoots := make([]string, 0, len(roots))
	for _, rawRoot := range roots {
		cleanRoot := filepath.Clean(rawRoot)
		homeDir, _ := os.UserHomeDir()
		if strings.HasPrefix(cleanRoot, "~") && homeDir != "" {
			cleanRoot = filepath.Join(homeDir, cleanRoot[1:])
		}
		absRoot, err := filepath.Abs(cleanRoot)
		if err != nil {
			absRoot = cleanRoot
		}
		absRoot = resolveExistingSymlinks(absRoot)
		resolvedRoots = append(resolvedRoots, absRoot)
	}

	for _, rawDir := range addDirs {
		cleanDir := filepath.Clean(rawDir)
		if cleanDir == ".." || strings.HasPrefix(cleanDir, ".."+string(filepath.Separator)) {
			return fmt.Errorf("add-dir escapes scope: %s", rawDir)
		}
		homeDir, _ := os.UserHomeDir()
		if strings.HasPrefix(cleanDir, "~") && homeDir != "" {
			cleanDir = filepath.Join(homeDir, cleanDir[1:])
		}
		absDir, err := filepath.Abs(cleanDir)
		if err != nil {
			absDir = cleanDir
		}
		absDir = resolveExistingSymlinks(absDir)

		inside := false
		for _, root := range resolvedRoots {
			rel, rerr := filepath.Rel(root, absDir)
			if rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				inside = true
				break
			}
		}
		if !inside {
			return fmt.Errorf("add-dir %q is outside scope roots %v; extend with --scope-root", rawDir, roots)
		}

		if serr := ValidateScopePath(rawDir); serr != nil {
			return serr
		}
	}
	return nil
}

// ReceiptRef carries the minimal receipt identity injected into delegated-write
// prompts (spec 01: BuildContractPrompt injects exact allowed paths when a
// receipt is present).
type ReceiptRef struct {
	ReceiptID string
	Issuer    string
}

// BuildContractPrompt constructs the enforced boundary prompt sent to the LLM worker.
func BuildContractPrompt(
	prompt string,
	roleName string,
	permissionName string,
	allowedPaths []string,
) (string, error) {
	return BuildContractPromptWithReceipt(prompt, roleName, permissionName, allowedPaths, nil)
}

// BuildContractPromptWithReceipt builds the contract prompt with optional
// receipt identity. When the permission allows mutation and a receipt ref is
// supplied, the delegated-write block always renders (even with empty path
// patterns) and carries the receipt ID plus issuer so workers can trace their
// write authorization back to a single-use Brain grant.
func BuildContractPromptWithReceipt(
	prompt string,
	roleName string,
	permissionName string,
	allowedPaths []string,
	receipt *ReceiptRef,
) (string, error) {
	role, err := GetRole(roleName)
	if err != nil {
		return "", err
	}

	permission, err := GetPermission(permissionName)
	if err != nil {
		return "", err
	}

	var mutationLine string
	switch {
	case permission.MutationAllowed && receipt != nil:
		mutationLine = buildDelegatedWriteBlock(allowedPaths, receipt)
	case permission.MutationAllowed && len(allowedPaths) > 0:
		mutationLine = buildDelegatedWriteBlock(allowedPaths, nil)
	case permission.MutationAllowed:
		mutationLine = "This task may mutate files only inside the explicit workspace scope."
	default:
		mutationLine = "This task is read-only: do not edit, delete, move, install, commit, or write files."
	}

	wikiBlock := ""
	if !permission.MutationAllowed {
		wikiBlock = "\n\nWiki engine policy (MANDATORY):\n" +
			"- ALLOWED: wiki.py query, wiki.py search, wiki.py read, wiki.py classify\n" +
			"- FORBIDDEN: wiki.py write, wiki.py reflect, wiki.py orient, wiki.py claim, wiki.py bypass\n" +
			"  These commands mutate shared session state and are reserved for the Brain orchestrator."
	}

	forbiddenItems := make([]string, len(role.Forbidden))
	for i, f := range role.Forbidden {
		forbiddenItems[i] = fmt.Sprintf("- %s", f)
	}

	contract := fmt.Sprintf(`You are a subdispatch worker running behind the security harness.

Role: %s
Purpose: %s
Permission profile: %s — %s
Mutation policy: %s%s

Forbidden for this role:
%s

Native I/O & Containment Policy (F1/F2):
- Worker operates at tier F1 (F2 ⊆ F1: any subagents spawned inherit G8S_RECEIPT_ID and G8S_PERMISSION).
- Prefer native g8s search, g8s read, g8s edit, and g8s select (or --select) for cross-platform file discovery, bounded reading, atomic editing, and JSON field extraction.

Output contract:
- Return compact JSON or Markdown with exact paths inspected.
- If required information is missing, return JSON with status NEEDS_INFO and required_inputs.
- If policy or environment prevents safe work, return JSON with status BLOCKED and a reason.
- Separate findings from uncertainty.
- Put skipped sensitive paths under sensitive_flags.
- Do not copy secrets, credentials, private keys, identity documents, or raw confidential payloads.
- Do not claim completion beyond the evidence you inspected.

Original task:
%s`, role.Name, role.Purpose, permission.Name, permission.Description, mutationLine, wikiBlock, strings.Join(forbiddenItems, "\n"), prompt)

	return contract, nil
}

// buildDelegatedWriteBlock renders the delegated-write section. With a receipt
// ref the block always renders its header lines even when no path patterns are
// attached; without one it keeps the legacy path-only rendering.
func buildDelegatedWriteBlock(allowedPaths []string, receipt *ReceiptRef) string {
	var sb strings.Builder

	if receipt != nil {
		// Calculate capacity
		cap := 150 + len(receipt.ReceiptID) + len(receipt.Issuer)
		for _, p := range allowedPaths {
			cap += len(p) + 5
		}
		sb.Grow(cap)

		sb.WriteString("This task has DELEGATED WRITE permission via receipt.\n")
		if len(allowedPaths) > 0 {
			sb.WriteString("You may ONLY write to files matching these path patterns:\n")
			for _, p := range allowedPaths {
				sb.WriteString("  - ")
				sb.WriteString(p)
				sb.WriteString("\n")
			}
		}
		sb.WriteString("Writing to ANY path outside this scope is a policy violation.\n")
		sb.WriteString("Receipt ID: ")
		sb.WriteString(receipt.ReceiptID)
		sb.WriteString("\nIssuer: ")
		sb.WriteString(receipt.Issuer)
		return sb.String()
	}

	cap := 165
	for _, p := range allowedPaths {
		cap += len(p) + 5
	}
	sb.Grow(cap)

	sb.WriteString("This task has DELEGATED WRITE permission via receipt.\nYou may ONLY write to files matching these path patterns:\n")
	for _, p := range allowedPaths {
		sb.WriteString("  - ")
		sb.WriteString(p)
		sb.WriteString("\n")
	}
	sb.WriteString("Writing outside this scope is a policy violation.")
	return sb.String()
}

// resolveExistingSymlinks evaluates symlinks on a path, walking ancestor
// directories if the target leaf path does not yet exist on disk.
func resolveExistingSymlinks(path string) string {
	if realPath, err := links.Eval(path); err == nil {
		return realPath
	}
	parent := path
	var parts []string
	for parent != "" && parent != "/" && parent != "." {
		if realParent, err := links.Eval(parent); err == nil {
			return filepath.Join(append([]string{realParent}, parts...)...)
		}
		parts = append([]string{filepath.Base(parent)}, parts...)
		parent = filepath.Dir(parent)
	}
	return path
}
