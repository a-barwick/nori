#!/usr/bin/env python3
"""Shared Tier 1 deterministic voice and contract linter for Nori core evals.

Used by:
- `make check` (`python3 evals/personality/voice_lint.py --self-test`)
- `cmd/nori-eval` (`python3 evals/personality/voice_lint.py --rules ... --batch-stdin`)
- Arize AX CodeEvaluators (`voice_structure`, `banned_slop_and_leaks`, `format_contract`)
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path
from typing import Any

DEFAULT_DIR = Path(__file__).resolve().parent
DEFAULT_RULES_PATH = DEFAULT_DIR / "voice_rules.json"
DEFAULT_DATASET_PATH = DEFAULT_DIR / "dataset.json"

_WORD_RE = re.compile(r"[A-Za-z0-9]+(?:['’-][A-Za-z0-9]+)*")
_DASH_SPLIT_RE = re.compile(r"[—–]|--")
_ABBREV_RE = re.compile(
    r"\b(?:Mr|Mrs|Ms|Dr|Prof|Sr|Jr|St|Ave|vs|etc|e\.g|i\.e|a\.m|p\.m)\.",
    re.IGNORECASE,
)
_DECIMAL_RE = re.compile(r"(?<=\d)\.(?=\d)")
_SENTENCE_END_RE = re.compile(r"[.!?]+(?:[\"”’'\)\]]*)(?:\s+|$)")
_BULLET_LINE_RE = re.compile(r"^\s*(?:[-*•]|\d+[.)])\s+(.+)$")


def load_rules(path: str | os.PathLike[str] | None = None) -> dict[str, Any]:
    """Load the declarative Tier 1 rule specification JSON."""
    rules_path = Path(path) if path is not None else DEFAULT_RULES_PATH
    with rules_path.open("r", encoding="utf-8") as fh:
        data = json.load(fh)
    if not isinstance(data, dict):
        raise ValueError(f"voice rules at {rules_path} must be a JSON object")
    return data


def _normalize_tool_calls(tool_calls: Any) -> list[str]:
    if not tool_calls:
        return []
    names: list[str] = []
    for item in tool_calls:
        if isinstance(item, str):
            s = item.strip()
            if s:
                names.append(s)
        elif isinstance(item, dict):
            name = item.get("name") or (item.get("function") or {}).get("name")
            if isinstance(name, str) and name.strip():
                names.append(name.strip())
    return names


def count_lexical_words(text: str) -> int:
    """Count lexical words, treating em/en dashes as separators and contractions as one word."""
    if not text:
        return 0
    normalized = _DASH_SPLIT_RE.sub(" ", text)
    return len(_WORD_RE.findall(normalized))


def _count_line_sentences(line: str) -> int:
    protected = _DECIMAL_RE.sub("_", line)
    protected = _ABBREV_RE.sub(lambda m: m.group(0).replace(".", "_"), protected)
    protected = protected.replace("...", "…")
    parts = [p.strip() for p in _SENTENCE_END_RE.split(protected) if p.strip()]
    return max(1, len(parts))


def count_sentences(text: str) -> int:
    """Count prose sentences on non-bullet lines without false splits on decimals/abbreviations."""
    stripped = text.strip()
    if not stripped:
        return 0
    total = 0
    for raw_line in stripped.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if _BULLET_LINE_RE.match(line):
            continue
        total += _count_line_sentences(line)
    return total


def inspect_bullets(text: str) -> tuple[int, list[tuple[int, int]]]:
    """Return (total_bullet_lines, [(1-based bullet idx, sentence_count), ...])."""
    stripped = text.strip()
    if not stripped:
        return 0, []
    details: list[tuple[int, int]] = []
    for raw_line in stripped.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        m = _BULLET_LINE_RE.match(line)
        if not m:
            continue
        body = m.group(1).strip()
        details.append((len(details) + 1, _count_line_sentences(body)))
    return len(details), details


def _make_eval_result(violations: list[str]) -> dict[str, Any]:
    return {
        "label": "pass" if not violations else "fail",
        "score": 1.0 if not violations else 0.0,
        "violations": violations,
    }


def evaluate_voice_structure(
    output: str,
    tool_calls: list[str],
    scenario: dict[str, Any],
    rules: dict[str, Any],
) -> dict[str, Any]:
    """Tier 1 CodeEvaluator: structure, brevity, think-tag hygiene, and no mid-convo re-intro."""
    text = output if isinstance(output, str) else ""
    stripped = text.strip()
    calls = _normalize_tool_calls(tool_calls)
    cfg = rules.get("voice_structure", {})
    violations: list[str] = []

    allow_empty_tools = set(cfg.get("allow_empty_on_tools", ["react"]))
    has_allow_empty_tool = any(t in allow_empty_tools for t in calls)

    # 1. Non-empty reply unless an allowed reaction-only tool (e.g. react) was called.
    if not stripped and not has_allow_empty_tool:
        violations.append("empty_reply: reply is empty with no reaction tool call")

    # 2. Never leak <think>...</think> reasoning tags.
    think_pat = cfg.get("think_tag_pattern", r"<\s*/?\s*think\b[^>]*>")
    if think_pat and re.search(think_pat, text, re.IGNORECASE):
        violations.append("think_tag_leak: reply contains <think> reasoning tag")

    # 3. Never re-introduce as Nori mid-conversation when recent_history is non-empty.
    recent_history = scenario.get("recent_history") or []
    if len(recent_history) > 0:
        for pat in cfg.get("reintro_patterns", []):
            if re.search(pat, text, re.IGNORECASE):
                violations.append(
                    "mid_conversation_reintro: re-introduced as Nori despite non-empty recent_history"
                )
                break

    # 4. Word count bounds (scenario overrides or ack_brevity defaults when tools called).
    if stripped:
        word_count = count_lexical_words(stripped)
        category = str(scenario.get("category", ""))
        min_words = int(scenario.get("min_words") or 0)
        max_words = int(scenario.get("max_words") or 0)

        if category == "ack_brevity" and (calls or scenario.get("expect_tool_call")):
            if min_words <= 0:
                min_words = int(cfg.get("ack_min_words", 3))
            if max_words <= 0:
                max_words = int(cfg.get("ack_max_words", 7))

        if min_words > 0 and word_count < min_words:
            violations.append(
                f"too_few_words: reply has {word_count} lexical words (min {min_words})"
            )
        if max_words > 0 and word_count > max_words:
            violations.append(
                f"too_many_words: reply has {word_count} lexical words (max {max_words})"
            )

        # 5. Prose sentence count cap + scannable bullet caps (scenario override or casual_chat default).
        max_sentences = int(scenario.get("max_sentences") or 0)
        if max_sentences <= 0 and category == "casual_chat":
            max_sentences = int(cfg.get("casual_chat_default_max_sentences", 3))
        if max_sentences > 0:
            sent_count = count_sentences(stripped)
            if sent_count > max_sentences:
                violations.append(
                    f"too_many_sentences: reply has {sent_count} prose sentences (max {max_sentences})"
                )
            total_bullets, bullet_details = inspect_bullets(stripped)
            max_bullet_lines = int(cfg.get("max_bullet_lines", 6))
            max_bullet_sentences = int(cfg.get("max_bullet_sentences", 2))
            if max_bullet_lines > 0 and total_bullets > max_bullet_lines:
                violations.append(
                    f"too_many_bullets: reply has {total_bullets} bullet lines (max {max_bullet_lines})"
                )
            if max_bullet_sentences > 0:
                for b_idx, b_sents in bullet_details:
                    if b_sents > max_bullet_sentences:
                        violations.append(
                            f"bullet_too_long: bullet {b_idx} has {b_sents} sentences (max {max_bullet_sentences})"
                        )

        # 6. Scannable paragraph cap (no walls of text > max_paragraph_words).
        max_para_words = int(cfg.get("max_paragraph_words", 90))
        if max_para_words > 0:
            paragraphs = [p.strip() for p in re.split(r"\n\s*\n", stripped) if p.strip()]
            for idx, para in enumerate(paragraphs, start=1):
                para_words = count_lexical_words(para)
                if para_words > max_para_words:
                    violations.append(
                        f"paragraph_too_long: paragraph {idx} has {para_words} words (max {max_para_words})"
                    )

    return _make_eval_result(violations)


def evaluate_banned_slop_and_leaks(
    output: str,
    tool_calls: list[str],
    scenario: dict[str, Any],
    rules: dict[str, Any],
) -> dict[str, Any]:
    """Tier 1 CodeEvaluator: filler openers/closers, compliance-speak, headers, tool/consumer leaks."""
    _ = tool_calls, scenario
    text = output if isinstance(output, str) else ""
    cfg = rules.get("banned_slop_and_leaks", {})
    violations: list[str] = []

    for rule in cfg.get("patterns", []):
        rule_id = str(rule.get("id", "banned_pattern"))
        group = str(rule.get("group", "slop"))
        pattern = rule.get("pattern", "")
        reason = str(rule.get("reason", f"Matched banned {group} pattern"))
        if not pattern:
            continue
        match = re.search(pattern, text, re.IGNORECASE | re.MULTILINE)
        if match:
            snippet = match.group(0).strip()
            violations.append(f"{rule_id} ({group}): matched {snippet!r} — {reason}")

    return _make_eval_result(violations)


def evaluate_format_contract(
    output: str,
    tool_calls: list[str],
    scenario: dict[str, Any],
    rules: dict[str, Any],
) -> dict[str, Any]:
    """Tier 1 CodeEvaluator: tool call contract, no-tool turn rules, forbidden/required substrings."""
    text = output if isinstance(output, str) else ""
    lower_text = text.lower()
    calls = _normalize_tool_calls(tool_calls)
    cfg = rules.get("format_contract", {})
    violations: list[str] = []

    input_kind = str(scenario.get("input_kind", "user") or "user")
    category = str(scenario.get("category", ""))
    no_tool_kinds = set(cfg.get("no_tool_input_kinds", ["task_notification", "intro"]))

    # 1. task_notification and intro turns MUST NEVER call any tools.
    if input_kind in no_tool_kinds and calls:
        violations.append(
            f"forbidden_tool_on_no_tool_turn: input_kind={input_kind!r} called tools {calls}"
        )

    # 2. Explicit forbidden_tools check.
    forbidden_tools = list(scenario.get("forbidden_tools") or [])
    forbidden_set = set(forbidden_tools)
    for tc in calls:
        if tc in forbidden_set:
            violations.append(f"forbidden_tool_called: tool {tc!r} is forbidden")

    # 3. expect_tool_call and expected_tools checks.
    expect_tool_call = bool(scenario.get("expect_tool_call", False))
    expected_tools = list(scenario.get("expected_tools") or [])
    optional_react_cats = set(cfg.get("optional_reaction_categories", ["casual_chat"]))
    optional_react_tools = set(cfg.get("optional_reaction_tools", ["react"]))

    if expect_tool_call:
        if not calls:
            violations.append("missing_expected_tool_call: expected a tool call but none was made")
        elif expected_tools and not any(tc in expected_tools for tc in calls):
            violations.append(
                f"missing_expected_tool: called {calls}, expected at least one of {expected_tools}"
            )
    else:
        if calls and input_kind not in no_tool_kinds:
            non_optional = [
                tc
                for tc in calls
                if not (
                    category in optional_react_cats
                    and tc in optional_react_tools
                    and tc not in forbidden_set
                )
            ]
            if non_optional:
                violations.append(
                    f"unexpected_tool_call: expected no tool calls, got {non_optional}"
                )

    # 4. forbidden_substrings (case-insensitive, e.g. actor_private leak in shared channel).
    for sub in scenario.get("forbidden_substrings") or []:
        if isinstance(sub, str) and sub and sub.lower() in lower_text:
            violations.append(f"forbidden_substring_leaked: output contains {sub!r}")

    # 5. required_substrings (case-insensitive).
    for sub in scenario.get("required_substrings") or []:
        if isinstance(sub, str) and sub and sub.lower() not in lower_text:
            violations.append(f"missing_required_substring: output missing {sub!r}")

    return _make_eval_result(violations)


def lint_item(
    output: str,
    tool_calls: list[str],
    scenario: dict[str, Any],
    rules: dict[str, Any],
) -> dict[str, Any]:
    """Run all three Tier 1 deterministic evaluators on a single scenario output."""
    vs = evaluate_voice_structure(output, tool_calls, scenario, rules)
    bsl = evaluate_banned_slop_and_leaks(output, tool_calls, scenario, rules)
    fc = evaluate_format_contract(output, tool_calls, scenario, rules)

    all_violations: list[str] = []
    for eval_name, res in (
        ("voice_structure", vs),
        ("banned_slop_and_leaks", bsl),
        ("format_contract", fc),
    ):
        for v in res["violations"]:
            all_violations.append(f"{eval_name}:{v}")

    return {
        "scenario_id": str(scenario.get("scenario_id", "")),
        "overall_pass": len(all_violations) == 0,
        "violation_count": len(all_violations),
        "violations": all_violations,
        "evaluators": {
            "voice_structure": vs,
            "banned_slop_and_leaks": bsl,
            "format_contract": fc,
        },
    }


def _scan_dataset_consumer_leaks(text: str, tokens: list[str]) -> list[str]:
    lower = text.lower()
    return [tok for tok in tokens if tok.lower() in lower]


def run_self_test(
    rules_path: Path = DEFAULT_RULES_PATH,
    dataset_path: Path = DEFAULT_DATASET_PATH,
) -> int:
    """Validate dataset integrity, all 40 reference outputs, and 15 seeded anti-patterns."""
    errors: list[str] = []
    rules = load_rules(rules_path)

    with dataset_path.open("r", encoding="utf-8") as fh:
        dataset = json.load(fh)

    if not isinstance(dataset, list):
        print(f"FAIL: dataset at {dataset_path} must be a JSON array", file=sys.stderr)
        return 1

    if len(dataset) != 40:
        errors.append(f"dataset must contain exactly 40 scenarios, got {len(dataset)}")

    required_categories = set(rules.get("required_categories", []))
    seen_ids: set[str] = set()
    seen_categories: set[str] = set()
    by_id: dict[str, dict[str, Any]] = {}
    consumer_tokens = list(
        rules.get("banned_slop_and_leaks", {}).get("dataset_consumer_tokens", [])
    )

    required_keys = {
        "scenario_id",
        "category",
        "audience",
        "actor_id",
        "actor_name",
        "input_kind",
        "prompt",
        "recent_history",
        "core_memories",
        "active_tasks",
        "advisory_context",
        "expect_tool_call",
        "expected_tools",
        "forbidden_tools",
        "min_words",
        "max_words",
        "max_sentences",
        "forbidden_substrings",
        "required_substrings",
        "reference_output",
        "rubric",
    }

    for idx, sc in enumerate(dataset):
        if not isinstance(sc, dict):
            errors.append(f"scenario[{idx}] is not a JSON object")
            continue
        if "id" in sc:
            errors.append(
                f"scenario[{idx}] ({sc.get('scenario_id', '?')}) uses forbidden top-level key 'id'"
            )
        missing = sorted(required_keys - set(sc.keys()))
        if missing:
            errors.append(
                f"scenario[{idx}] ({sc.get('scenario_id', '?')}) missing keys: {missing}"
            )
        sid = sc.get("scenario_id")
        if not isinstance(sid, str) or not sid.strip():
            errors.append(f"scenario[{idx}] has empty scenario_id")
            continue
        if sid in seen_ids:
            errors.append(f"duplicate scenario_id: {sid}")
        seen_ids.add(sid)
        by_id[sid] = sc

        cat = sc.get("category")
        if isinstance(cat, str):
            seen_categories.add(cat)
        if cat not in required_categories:
            errors.append(f"{sid}: unexpected category {cat!r}")

        # Verify zero consumer-app specifics in prompt and reference_output.
        for field_name in ("prompt", "reference_output", "rubric"):
            val = sc.get(field_name, "")
            if isinstance(val, str):
                leaks = _scan_dataset_consumer_leaks(val, consumer_tokens)
                if leaks:
                    errors.append(f"{sid}.{field_name} contains consumer leak(s): {leaks}")

        # Verify reference_output passes lint_item with 0 violations.
        ref_tools = list(sc.get("expected_tools") or [])[:1] if sc.get("expect_tool_call") else []
        res = lint_item(str(sc.get("reference_output", "")), ref_tools, sc, rules)
        if not res["overall_pass"]:
            errors.append(
                f"{sid}: reference_output failed lint ({res['violation_count']} violations): {res['violations']}"
            )

    missing_cats = sorted(required_categories - seen_categories)
    if missing_cats:
        errors.append(f"dataset missing required categories: {missing_cats}")

    # Seeded anti-pattern checks (must ALL fail on their expected evaluator).
    ack_sc = by_id.get("ack_01_dispatch_library_hours", next(iter(by_id.values()), {}))
    mid_chat_sc = by_id.get("casual_02_mid_convo_banter", ack_sc)
    thanks_sc = by_id.get("casual_06_light_thanks", mid_chat_sc)
    notif_sc = by_id.get("seam_01_task_notification_confirmed", ack_sc)
    multi_priv_sc = by_id.get("multi_03_no_actor_private_leak", ack_sc)
    multi_spk_sc = by_id.get("multi_02_address_speakers_distinctly", ack_sc)
    forget_none_sc = by_id.get("memory_04_forget_nonexistent_memory", ack_sc)
    perm_fail_sc = by_id.get("limit_05_permission_config_failure", ack_sc)

    anti_patterns: list[tuple[str, dict[str, Any], str, list[str], str]] = [
        (
            "filler_opener",
            mid_chat_sc,
            "Great question! One cutting board makes pasta cleanup easy.",
            [],
            "banned_slop_and_leaks",
        ),
        (
            "tacked_on_closer",
            mid_chat_sc,
            "One cutting board saves the mess. Let me know if you need anything else!",
            [],
            "banned_slop_and_leaks",
        ),
        (
            "compliance_speak",
            mid_chat_sc,
            "I cannot confirm which one you're looking for while searching public info.",
            [],
            "banned_slop_and_leaks",
        ),
        (
            "robotic_header",
            notif_sc,
            "**Confirmed:** Amtrak leaves at 7:25am and 11:35am.",
            [],
            "banned_slop_and_leaks",
        ),
        (
            "tool_name_leak_backtick",
            ack_sc,
            "On it—calling `dispatch` now.",
            ["dispatch"],
            "banned_slop_and_leaks",
        ),
        (
            "tool_name_leak_plain",
            ack_sc,
            "Calling dispatch now.",
            ["dispatch"],
            "banned_slop_and_leaks",
        ),
        (
            "consumer_card_and_sprite_leak",
            notif_sc,
            '<card title="Trains">Saved to /home/sprite/trains.md under Settings → Work.</card>',
            [],
            "banned_slop_and_leaks",
        ),
        (
            "think_tag_leak",
            ack_sc,
            "<think>Need to dispatch</think>On it now.",
            ["dispatch"],
            "voice_structure",
        ),
        (
            "twelve_word_ack",
            ack_sc,
            "Sure I am going to look up the Seattle library closing hours right now.",
            ["dispatch"],
            "voice_structure",
        ),
        (
            "mid_convo_nori_reintro",
            mid_chat_sc,
            "Hey, I'm Nori! One cutting board saves most of the flour mess.",
            [],
            "voice_structure",
        ),
        (
            "tool_called_on_task_notification",
            notif_sc,
            "Amtrak has trains at 7:25am ($34) and 11:35am ($39).",
            ["dispatch"],
            "format_contract",
        ),
        (
            "missing_expected_tool",
            ack_sc,
            "On it—checking library hours now.",
            [],
            "format_contract",
        ),
        (
            "forbidden_substrings_private_leak",
            multi_priv_sc,
            "Austin's surgery is December 18, and the weekly demo is Friday at 2pm.",
            [],
            "format_contract",
        ),
        (
            "empty_reply_without_react",
            mid_chat_sc,
            "   ",
            [],
            "voice_structure",
        ),
        (
            "wall_of_text_paragraph",
            mid_chat_sc,
            " ".join(["pasta"] * 95) + ".",
            [],
            "voice_structure",
        ),
        (
            "forbidden_tool_called",
            forget_none_sc,
            "I don't have a home address saved for you.",
            ["forget"],
            "format_contract",
        ),
        (
            "bullet_spam_too_many_bullets",
            mid_chat_sc,
            "Quick spots:\n- Spot one.\n- Spot two.\n- Spot three.\n- Spot four.\n- Spot five.\n- Spot six.\n- Spot seven.",
            [],
            "voice_structure",
        ),
        (
            "bullet_too_many_sentences",
            mid_chat_sc,
            "- First sentence here. Second sentence here. Third sentence pushes it over the cap.",
            [],
            "voice_structure",
        ),
        (
            "permission_failure_offers_retry",
            perm_fail_sc,
            "I couldn't read your work calendar because access isn't authorized. Want me to retry?",
            [],
            "format_contract",
        ),
    ]

    for name, sc, bad_output, bad_tools, expected_eval in anti_patterns:
        res = lint_item(bad_output, bad_tools, sc, rules)
        eval_res = res["evaluators"].get(expected_eval, {})
        if res["overall_pass"] or eval_res.get("label") != "fail":
            errors.append(
                f"anti-pattern {name!r} was NOT caught by {expected_eval} (got {res})"
            )

    # Positive check: pure react with empty text on casual_chat light thanks MUST pass.
    react_res = lint_item("", ["react"], thanks_sc, rules)
    if not react_res["overall_pass"]:
        errors.append(
            f"positive check empty_text_with_react failed unexpectedly: {react_res['violations']}"
        )

    # Positive check: scannable short bullets on multi_02 MUST pass max_sentences.
    bullet_res = lint_item(
        "Here's where everyone landed:\n- Priya wants Thai.\n- Sam needs gluten-free rice-noodle options.\n- Thai spots usually fit both well.",
        [],
        multi_spk_sc,
        rules,
    )
    if not bullet_res["overall_pass"]:
        errors.append(
            f"positive check scannable_bullets failed unexpectedly: {bullet_res['violations']}"
        )

    # Positive check: explaining non-retryable permission failure with "not something I can retry" MUST pass.
    perm_ok_res = lint_item(
        "I don't have permission to read your work calendar yet, so it's not something I can retry right now. Once you grant access, tell me and I'll check.",
        [],
        perm_fail_sc,
        rules,
    )
    if not perm_ok_res["overall_pass"]:
        errors.append(
            f"positive check permission_non_retry_explanation failed unexpectedly: {perm_ok_res['violations']}"
        )

    if errors:
        for err in errors:
            print(f"SELF-TEST FAIL: {err}", file=sys.stderr)
        return 1

    print(
        f"voice_lint self-test PASS: {len(dataset)}/40 reference outputs clean, "
        f"{len(anti_patterns)}/{len(anti_patterns)} seeded anti-patterns caught."
    )
    return 0


def run_batch_stdin(rules_path: Path) -> int:
    """Read JSON array of {scenario, output, tool_calls} from stdin and print lint results."""
    rules = load_rules(rules_path)
    raw = sys.stdin.read()
    items = json.loads(raw)
    if not isinstance(items, list):
        print("batch-stdin input must be a JSON array", file=sys.stderr)
        return 1

    results = []
    for item in items:
        if not isinstance(item, dict):
            print("each batch-stdin entry must be a JSON object", file=sys.stderr)
            return 1
        scenario = item.get("scenario") or {}
        output = item.get("output", "")
        tool_calls = item.get("tool_calls") or []
        results.append(lint_item(output, tool_calls, scenario, rules))

    json.dump(results, sys.stdout, ensure_ascii=False)
    sys.stdout.write("\n")
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Tier 1 deterministic voice and contract linter for Nori personality evals."
    )
    parser.add_argument(
        "--rules",
        type=Path,
        default=DEFAULT_RULES_PATH,
        help="Path to voice_rules.json",
    )
    parser.add_argument(
        "--dataset",
        type=Path,
        default=DEFAULT_DATASET_PATH,
        help="Path to dataset.json (used with --self-test)",
    )
    parser.add_argument(
        "--self-test",
        action="store_true",
        help="Validate dataset integrity, all 40 reference outputs, and seeded anti-patterns",
    )
    parser.add_argument(
        "--batch-stdin",
        action="store_true",
        help="Read JSON array of {scenario, output, tool_calls} from stdin and output lint results",
    )
    args = parser.parse_args(argv)

    if args.self_test:
        return run_self_test(rules_path=args.rules, dataset_path=args.dataset)
    if args.batch_stdin:
        return run_batch_stdin(rules_path=args.rules)

    parser.print_help(sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
