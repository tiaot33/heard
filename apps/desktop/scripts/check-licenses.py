#!/usr/bin/env python3
"""Audit transitive dependency licenses and forbidden crates for apps/desktop.

Enforces AGENTS.md redlines:
- 100% permissive licenses (MIT / Apache-2.0 / BSD / ISC / Zlib / Unlicense / Unicode-3.0 / CC0-1.0)
- Zero GPL / LGPL / AGPL / MPL-2.0 obligations (disjunctive OR with an allowed license is OK)
- Zero QuickJS / WebView / wgpu crates pulled into apps/desktop
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

ALLOWED_LICENSES = {
    "MIT",
    "MIT-0",
    "Apache-2.0",
    "Apache-2.0 WITH LLVM-exception",
    "BSD-2-Clause",
    "BSD-3-Clause",
    "0BSD",
    "ISC",
    "Zlib",
    "Unlicense",
    "Unicode-3.0",
    "Unicode-DFS-2016",
    "CC0-1.0",
    "BSL-1.0",
}

FORBIDDEN_CRATE_PATTERNS = (
    re.compile(r"(^|[-_])quickjs([-_]|$)", re.IGNORECASE),
    re.compile(r"^nsh-js$", re.IGNORECASE),
    re.compile(r"^wgpu($|-)", re.IGNORECASE),
    re.compile(r"^naga$", re.IGNORECASE),
    re.compile(r"webview", re.IGNORECASE),
    re.compile(r"webkit", re.IGNORECASE),
)

TOKEN_RE = re.compile(r"\(|\)|\bAND\b|\bOR\b|/|[^\s()/]+")


def tokenize(expr: str) -> list[str]:
    raw = TOKEN_RE.findall(expr)
    tokens: list[str] = []
    i = 0
    while i < len(raw):
        tok = raw[i]
        if tok == "/":
            tokens.append("OR")
            i += 1
        elif (
            i + 2 < len(raw)
            and raw[i + 1] == "WITH"
            and raw[i] not in ("(", ")", "AND", "OR")
            and raw[i + 2] not in ("(", ")", "AND", "OR")
        ):
            tokens.append(f"{raw[i]} WITH {raw[i + 2]}")
            i += 3
        else:
            tokens.append(tok)
            i += 1
    return tokens


def is_expression_allowed(expr: str) -> bool:
    tokens = tokenize(expr.strip())
    if not tokens:
        return False
    pos = 0

    def parse_or() -> bool:
        nonlocal pos
        val = parse_and()
        while pos < len(tokens) and tokens[pos] == "OR":
            pos += 1
            rhs = parse_and()
            val = val or rhs
        return val

    def parse_and() -> bool:
        nonlocal pos
        val = parse_atom()
        while pos < len(tokens) and tokens[pos] == "AND":
            pos += 1
            rhs = parse_atom()
            val = val and rhs
        return val

    def parse_atom() -> bool:
        nonlocal pos
        if pos >= len(tokens):
            raise ValueError(f"Unexpected end of expression: {expr!r}")
        tok = tokens[pos]
        if tok == "(":
            pos += 1
            val = parse_or()
            if pos >= len(tokens) or tokens[pos] != ")":
                raise ValueError(f"Missing ')' in expression: {expr!r}")
            pos += 1
            return val
        if tok in (")", "AND", "OR"):
            raise ValueError(f"Unexpected token {tok!r} in expression: {expr!r}")
        pos += 1
        return tok in ALLOWED_LICENSES

    result = parse_or()
    if pos != len(tokens):
        raise ValueError(f"Trailing tokens in expression: {expr!r}")
    return result


def audit_target(manifest: Path, target: str) -> list[str]:
    out = subprocess.check_output(
        [
            "cargo",
            "metadata",
            "--format-version",
            "1",
            "--locked",
            "--manifest-path",
            str(manifest),
            "--filter-platform",
            target,
        ],
        text=True,
    )
    meta = json.loads(out)
    errors: list[str] = []
    packages = meta["packages"]

    for pkg in packages:
        name = pkg["name"]
        version = pkg["version"]
        lic = pkg.get("license")
        if not lic:
            errors.append(f"[{target}] {name} {version}: missing SPDX license field")
        else:
            try:
                ok = is_expression_allowed(lic)
            except ValueError as exc:
                errors.append(f"[{target}] {name} {version}: {exc}")
                ok = False
            if not ok:
                errors.append(f"[{target}] {name} {version}: disallowed license {lic!r}")

        for pat in FORBIDDEN_CRATE_PATTERNS:
            if pat.search(name):
                errors.append(f"[{target}] {name} {version}: matches forbidden crate pattern {pat.pattern!r}")

    print(f"[license-audit] {target}: checked {len(packages)} crates ({len(errors)} violations)")
    return errors


def main() -> int:
    parser = argparse.ArgumentParser(description="Audit apps/desktop dependency licenses.")
    parser.add_argument(
        "--manifest-path",
        default=str(Path(__file__).resolve().parent.parent / "Cargo.toml"),
        help="Path to apps/desktop/Cargo.toml",
    )
    parser.add_argument(
        "--target",
        action="append",
        dest="targets",
        help="Target triple to audit (repeatable; default: aarch64-apple-darwin + x86_64-pc-windows-msvc)",
    )
    args = parser.parse_args()

    targets = args.targets or ["aarch64-apple-darwin", "x86_64-pc-windows-msvc"]
    manifest = Path(args.manifest_path)
    all_errors: list[str] = []
    for target in targets:
        all_errors.extend(audit_target(manifest, target))

    if all_errors:
        print("\nLicense / dependency redline violations found:", file=sys.stderr)
        for err in all_errors:
            print(f"  - {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
