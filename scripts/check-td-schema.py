#!/usr/bin/env python3
"""check-td-schema.py — pin the rich-message emitter to the vendored
TDLib 1.8.69 schema (contracts/td_api.tl).

Why this exists: the rich emitter (services/core-cpp/src/
rich_message.hpp) hand-builds TDLib JSON. TDLib's schema drifts
between versions — e.g. upstream master later changed
inputPageBlockExpandableBlockQuote from `text:RichText` to
`blocks:vector<InputPageBlock>` — and a drifted field fails silently
at send time, not at build time. This script makes drift loud:

  1. Asserts the exact field lists of every constructor the rich
     send path depends on, against contracts/td_api.tl (vendored
     verbatim from tdlib/td commit 0e88653d..., "Update version to
     1.8.69"; scripts/fetch-deps.sh refuses to build a TDLib whose
     schema differs from this file).
  2. Scans the emitter sources for every "@type" literal (and every
     rtWrap("richText...") helper name) and fails if any constructor
     does not exist in the schema.
  3. Checks specific emitter shapes that a constructor-existence
     scan cannot see (expandable quote emits `text`, not `blocks`;
     inlineButton carries text/style/type).
  4. Reports known emitter gaps as DRIFT warnings (exit 0): schema
     fields the production keyboard emitter does not send yet.
     These are the rich-tabak work list, not schema errors.

Exit 0 = schema and emitter agree (warnings allowed).
Exit 1 = drift that would break sends; fix the emitter or, if the
TDLib pin moved deliberately, re-vendor contracts/td_api.tl and
update the expectations below in the same commit.

Usage: scripts/check-td-schema.py [--schema contracts/td_api.tl]
Stdlib only; no network.
"""

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# constructor -> exact ordered field names in TDLib 1.8.69.
# Verified against contracts/td_api.tl (tdlib/td 0e88653d) 2026-12-09.
EXPECTED = {
    # Rich send path
    "inputMessageRichMessage": ["message", "clear_draft"],
    "inputRichMessage": ["source", "is_rtl", "detect_automatic_blocks"],
    "richMessageSourceBlocks": ["blocks"],
    "richMessageSourceMarkdown": ["text", "media"],
    "richMessageSourceHtml": ["text", "media"],
    "inputRichMessageMedia": ["id", "media"],
    # Buttons: style exists on all three button kinds in 1.8.69;
    # icon_custom_emoji_id exists on keyboard/inline-keyboard buttons
    # but NOT on inlineButton (rich-message button rows).
    "buttonStyleDefault": [],
    "buttonStylePrimary": [],
    "buttonStyleDanger": [],
    "buttonStyleSuccess": [],
    "buttonStyleLink": [],
    "inlineButton": ["text", "style", "type"],
    "inlineKeyboardButton": ["text", "icon_custom_emoji_id", "style", "type"],
    "keyboardButton": ["text", "icon_custom_emoji_id", "style", "type"],
    "replyMarkupInlineKeyboard": ["rows", "force_reply"],
    # Blocks where field names have drifted upstream since 1.8.69.
    # Expandable quote is text:RichText in 1.8.69 (blocks:... in later
    # upstream); block quote is already blocks:... here. Do not
    # "fix" the emitter to blocks without moving the TDLib pin.
    "inputPageBlockExpandableBlockQuote": ["text", "credit"],
    "inputPageBlockBlockQuote": ["blocks", "credit"],
    "inputPageBlockPullQuote": ["text", "credit"],
    "inputPageBlockButtonRow": ["buttons", "align"],
    "inputPageBlockDetails": ["header", "blocks", "is_open"],
    "inputPageBlockTable": ["caption", "cells", "is_bordered", "is_striped", "is_compact"],
    "inputPageBlockList": ["items"],
    "inputPageBlockListItem": ["blocks", "has_checkbox", "is_checked", "value", "type"],
}

EMITTER_FILES = [
    "services/core-cpp/src/rich_message.hpp",
    "services/core-cpp/src/rich_message.cpp",
]

failures = []
warnings = []


def parse_schema(path):
    """name -> [field names] for every constructor/function in td_api.tl."""
    ctors = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("//") or line.startswith("---"):
            continue
        m = re.match(r"^([A-Za-z][A-Za-z0-9]*)\s*(.*?)\s*=\s*([A-Za-z][A-Za-z0-9]*);$", line)
        if not m:
            # Function definitions end with the result type after '=' too,
            # but may carry a trailing comment; anything else is not a ctor.
            continue
        name, params = m.group(1), m.group(2)
        fields = []
        for tok in params.split():
            if ":" in tok:
                fields.append(tok.split(":", 1)[0])
        ctors[name] = fields
    return ctors


def main():
    schema_path = ROOT / "contracts" / "td_api.tl"
    args = sys.argv[1:]
    if args[:1] == ["--schema"] and len(args) == 2:
        schema_path = Path(args[1])
    elif args:
        print(f"usage: {sys.argv[0]} [--schema PATH]", file=sys.stderr)
        return 2
    if not schema_path.is_file():
        print(f"ERROR: schema not found: {schema_path}", file=sys.stderr)
        return 1

    ctors = parse_schema(schema_path)
    print(f"schema: {schema_path} ({len(ctors)} constructors/functions)")

    # 1. Exact field lists for the rich send path.
    for name, want in EXPECTED.items():
        got = ctors.get(name)
        if got is None:
            failures.append(f"{name}: MISSING from schema (expected fields {want})")
        elif got != want:
            failures.append(f"{name}: fields drifted: schema={got} expected(1.8.69)={want}")
        else:
            print(f"  ok {name} ({', '.join(want) if want else 'no fields'})")

    # 2. Every @type literal the emitter can produce must exist.
    emitted = {}
    for rel in EMITTER_FILES:
        text = (ROOT / rel).read_text(encoding="utf-8")
        for name in re.findall(r'"@type",\s*Json\("([A-Za-z0-9]+)"\)', text):
            emitted.setdefault(name, rel)
        for name in re.findall(r'rtWrap\("([A-Za-z0-9]+)"', text):
            emitted.setdefault(name, rel)
        # buttonStyleJson returns bare constructor names.
        for name in re.findall(r'return Json\("(buttonStyle[A-Za-z]+)"\)', text):
            emitted.setdefault(name, rel)
    # 2b. Update routing names in main.cpp must exist in the schema.
    # (updateCallbackQuery vs updateNewCallbackQuery once made every
    # inline button dead on the live bot.)
    main_text = (ROOT / "services/core-cpp/src/main.cpp").read_text(encoding="utf-8")
    for name in sorted(set(re.findall(r't == "(update[A-Za-z]+)"', main_text))):
        if name not in ctors:
            failures.append(
                f"main.cpp routes update {name} which is not in the schema "
                "(that update will never arrive)")
        else:
            print(f"  ok update route {name}")
    unknown = sorted(n for n in emitted if n not in ctors)
    for name in unknown:
        failures.append(f"emitter produces @{name} ({emitted[name]}) which is not in the schema")
    print(f"emitter: {len(emitted)} distinct @type constructors, "
          f"{len(emitted) - len(unknown)} present in schema, {len(unknown)} unknown")

    # 3. Emitter shapes a name scan cannot see.
    rich = (ROOT / EMITTER_FILES[0]).read_text(encoding="utf-8")
    m = re.search(r'inputPageBlockExpandableBlockQuote"\)\},\s*\{"(\w+)"', rich)
    if not m:
        failures.append("expandableQuote emitter not found in rich_message.hpp")
    elif m.group(1) != "text":
        failures.append(
            f"expandableQuote emits '{m.group(1)}' but 1.8.69 schema field is 'text' "
            "(blocks: is a later-upstream shape; move the TDLib pin first)")
    else:
        print("  ok expandableQuote emits text (matches 1.8.69, not later blocks shape)")

    m = re.search(r'"@type", Json\("inlineButton"\)\},\s*\{"text".*?\{"style".*?\{"type"',
                  rich, re.S)
    if not m:
        failures.append("inlineButtonJson does not emit text/style/type as 1.8.69 requires")
    else:
        print("  ok inlineButton emits text/style/type (no icon field exists on inlineButton in 1.8.69)")

    # 4. Production keyboard emitter shape. Step 1 (rich tabak)
    # replaced dispatcher.cpp's tdButton with
    # inlineKeyboardButtonJson (rich_message.hpp), which always
    # emits @type + style and icon_custom_emoji_id when set.
    # (Step 9 E2E: this check still hunted for tdButton and warned
    # "drift check skipped" forever — a warning that can never
    # clear hides real drift. It now checks the real emitter and
    # FAILS if style/@type disappear.)
    m = re.search(r"inline Json inlineKeyboardButtonJson\(.*?\n\}\n", rich, re.S)
    if not m:
        failures.append("inlineKeyboardButtonJson not found in rich_message.hpp")
    else:
        body = m.group(0)
        for field in ('"inlineKeyboardButton"', '"style"', '"icon_custom_emoji_id"'):
            if field not in body:
                failures.append(
                    f"inlineKeyboardButtonJson does not emit {field} "
                    "though 1.8.69 schema has it (colored/icon "
                    "reply-markup buttons would silently go plain)")
        if not failures:
            print("  ok inlineKeyboardButtonJson emits @type/style/icon_custom_emoji_id")

    for w in warnings:
        print(f"WARNING: {w}")
    if failures:
        for f in failures:
            print(f"FAIL: {f}", file=sys.stderr)
        print(f"check-td-schema: {len(failures)} failure(s), {len(warnings)} warning(s)",
              file=sys.stderr)
        return 1
    print(f"check-td-schema: OK ({len(warnings)} drift warning(s), 0 failures)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
