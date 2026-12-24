#!/usr/bin/env python3
"""Check that the g8s commands, flags and repository scripts named in the living documents exist.

usage: python3 tools/doc_commands_check.py --bin <g8s binary> [--repo DIR]

The program itself is the source of truth: each documented form is looked up in its --help output.
Decision records, audits, research and specs describe the past or the future, so they are not read.
A line that names something on purpose although it does not exist carries "doc-check: ignore".
Exit codes: 0 all exist, 1 something does not, 2 usage error.
"""
import argparse
import concurrent.futures
import os
import re
import subprocess
import sys
import tempfile

# Accepted by every command that prints JSON.
GLOBAL_FLAGS = {"help", "json", "select"}
HISTORY = re.compile(
    r"^(plans|reference|spec|docs/(decisions|research|audits|designs|lessons)|sites|CHANGELOG"
    r"|docs/(ORCA|REFACTORING_PLAN|RELEASE_READINESS)|offer/SCORECARD)|testdata")
CALL = re.compile(r"\s*(?:\$ |[A-Z_0-9]+=\S+ )*(?:\./bin/|\./)?g8s ([a-z][a-z0-9-]*)(.*)")
SCRIPT = re.compile(r"(?:^|[\s`(])(?:\./)?((?:tools|scripts)/[\w./-]+\.(?:sh|py|js|ps1))\b")


def calls(text):
    """Yield (line number, command, subcommand words, flags) for each g8s call in code."""
    fence = False
    for number, line in enumerate(text.replace("\\\n", "  ").split("\n"), 1):
        if line.lstrip().startswith("```"):
            fence = not fence
            continue
        if "doc-check: ignore" in line:
            continue
        spans = [line] if fence else re.findall(r"`([^`]+)`", line)
        for span in spans:
            for part in re.split(r"\s(?:\||&&|;|#|→)\s?", span):
                match = CALL.match(part)
                if not match:
                    continue
                words = []
                for word in match[2].split():
                    if not re.fullmatch(r"[a-z][a-z-]+", word) or len(words) == 2:
                        break
                    words.append(word)
                flags = re.findall(r"(?<!\S)\[?--([a-z][a-z0-9-]+)", match[2])
                yield number, match[1], tuple(words), flags


def help_text(binary, args, env):
    try:
        done = subprocess.run([binary, *args, "--help"], capture_output=True, text=True, encoding="utf-8",
                              errors="replace", timeout=20, env=env, stdin=subprocess.DEVNULL)
    except subprocess.TimeoutExpired:
        return ""
    return done.stdout + done.stderr


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--bin", required=True)
    parser.add_argument("--repo", default=".")
    opts = parser.parse_args()
    binary = os.path.abspath(opts.bin)
    os.chdir(opts.repo)
    listed = subprocess.run(["git", "ls-files", "-co", "--exclude-standard"], capture_output=True, text=True,
                            encoding="utf-8", check=True).stdout.split("\n")
    tracked = set(listed)
    bad, uses = [], []
    for name in listed:
        if not name.endswith((".md", ".html")) or HISTORY.search(name) or not os.path.exists(name):
            continue
        with open(name, encoding="utf-8", errors="replace") as handle:
            text = handle.read()
        uses += [(name, *call) for call in calls(text)]
        for number, line in enumerate(text.split("\n"), 1):
            if "doc-check: ignore" in line or "~/" in line or "reference/python" in line:
                continue
            for path in SCRIPT.findall(line):
                beside = os.path.normpath(os.path.join(os.path.dirname(name), path)).replace("\\", "/")
                if path not in tracked and beside not in tracked:
                    bad.append(f"{name}:{number}: no such script: {path}")
    if not uses:
        print("no g8s calls found: wrong --repo?", file=sys.stderr)
        return 2

    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as state:
        env = dict(os.environ, G8S_STATE_DIR=state)
        known = set(re.findall(r"^  ([a-z][a-z0-9-]*) ", help_text(binary, [], env), re.M)) | {"help"}
        if len(known) < 10:
            print(f"cannot read the command list of {binary}", file=sys.stderr)
            return 2

        def flags_of(form):
            """Flags of the longest prefix of the form that prints a flag list."""
            command, words = form
            for size in range(len(words), -1, -1):
                found = set(re.findall(r"^\s+--?([a-z][a-z0-9-]*)", help_text(binary, [command, *words[:size]], env), re.M))
                if found:
                    return form, found
            return form, set()

        forms = {(command, words) for _, _, command, words, _ in uses if command in known}
        with concurrent.futures.ThreadPoolExecutor(8) as pool:
            flags = dict(pool.map(flags_of, sorted(forms)))
    for name, number, command, words, used in uses:
        if command not in known:
            bad.append(f"{name}:{number}: no such command: g8s {command}")
            continue
        real = flags[(command, words)]
        for flag in used:
            if real and flag not in real and flag not in GLOBAL_FLAGS:
                bad.append(f"{name}:{number}: no such flag: g8s {' '.join((command, *words))} --{flag}")
    for line in sorted(set(bad)):
        print(line)
    print(f"doc commands: {len(uses)} calls in {len(forms)} forms, {len(set(bad))} problem(s)")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
