#!/usr/bin/env python3
"""Format one test run into the layered run folder (called by scripts/test.sh).

This is the only reporting path: the shell runs the suite and hands the raw
engine log plus the record stream here. Nothing is re-run to look at results.

Levels written into --run-dir:

  summary.txt   L1  counts, elapsed, first failures inline, run path
  failures.txt  L2  every failure/error with test identity and source line
  detail/<suite>/<test>.log  L3  each test's output (from the raw log)
  raw.log       L3  already written by the runner
  meta.txt          run id, commit, branch, dirty state, sizing
  tests.txt         per-test status
  history.tsv       append-only ledger (one row per run)

Record grammar (emitted by cmd/bridge/testreport_test.go):

  RUN <pkg> | TESTMAIN <start|done> | BEGIN <file>:<line> <id>
  TEST <PASS|FAIL|SKIP> <id> <ms> | ASSERT <file>:<line>: <msg>
  NOTE <id> <msg> | CRASH <file>:<line> <pkg> <detail> | SUMMARY <b> <t> <c>
  DIED <kind> <detail>   (crash probes)

Crash attribution rules, in order of precedence:

  * A BEGIN without a TEST record is an ERROR: the engine died inside that
    test. It is never reported as a pass.
  * An engine error frame (`panic:`, `--- FAIL:` with no TEST) is attributed
    to a bracket only when the frame's file matches the bracket's file;
    otherwise a parse error in the next file is misattributed to the last
    test.
  * A whole-file load failure (no bracket could open) becomes a standalone
    TEST CRASH record, not part of the preceding test.
  * The runner's SUMMARY total is compared with the record count here. A
    mismatch prints COUNT MISMATCH and marks every count unreliable.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import time

RECORD = re.compile(r"^(RUN|TESTMAIN|BEGIN|TEST|ASSERT|NOTE|CRASH|SUMMARY|DIED) (.*)$")
BEGIN_ID = re.compile(r"^(\S+:\d+) (.+)$")  # body after "BEGIN "
TEST_LINE = re.compile(r"^(PASS|FAIL|SKIP) (\S+) (\d+)$")  # body after "TEST "
FAIL_LINE = re.compile(r"^\s*--- (FAIL|SKIP|PASS): (\S+) \((\S+)\)")
RUN_LINE = re.compile(r"^=== (RUN|PAUSE|CONT|NAME)\s+(.*)$")
LOAD_FAIL = re.compile(r"^# (\S+)(?: \[(\S+)\.test\])?$")  # `# pkg [pkg.test]`
PKG_FAIL = re.compile(r"^(?:FAIL|ok)\s+(\S+)\s+([\d.]+s)?")


class Entry:
    """One reported test (top-level or subtest)."""

    def __init__(self, name: str, site: str = "") -> None:
        self.name = name
        self.site = site
        self.status = ""  # PASS | FAIL | SKIP | ERROR | CRASH
        self.ms = 0
        self.asserts: list[str] = []
        self.output: list[str] = []
        self.engine_fail = False
        self.note = ""


def safe_name(s: str) -> str:
    return re.sub(r"[^A-Za-z0-9._-]+", "_", s)


def frame_file(text: str) -> str:
    m = re.match(r"^([^:]+):\d+", text or "")
    return m.group(1) if m else ""


def read_records(path: str) -> tuple[list[tuple[str, str]], list[str]]:
    """Parse the record stream. Returns (records, malformed lines)."""
    records: list[tuple[str, str]] = []
    bad: list[str] = []
    try:
        with open(path, encoding="utf-8", errors="replace") as fh:
            for line in fh:
                line = line.rstrip("\n")
                if not line:
                    continue
                m = RECORD.match(line)
                if m:
                    records.append((m.group(1), m.group(2)))
                else:
                    bad.append(line)  # engine chatter on the record fd
    except FileNotFoundError:
        pass
    return records, bad


def read_raw(path: str) -> list[str]:
    try:
        with open(path, encoding="utf-8", errors="replace") as fh:
            return fh.read().splitlines()
    except FileNotFoundError:
        return []


def attribute(raw: list[str]) -> tuple[dict[str, Entry], list[str], list[str]]:
    """Walk the raw engine log, attributing output to the bracket open at the
    time. Returns (entries, errors, crashes)."""
    entries: dict[str, Entry] = {}
    errors: list[str] = []
    crashes: list[str] = []
    current: str | None = None
    for line in raw:
        m = RUN_LINE.match(line)
        if m and m.group(1) == "RUN":
            # Engine echoes the top-level test; subtests appear as "parent/sub".
            name = m.group(2)
            current = name
            entries.setdefault(name, Entry(name))
            continue
        if m and m.group(1) in {"PAUSE", "CONT"}:
            continue
        if m and m.group(1) == "NAME":
            continue
        fm = FAIL_LINE.match(line)
        if fm:
            verdict, name, _dur = fm.groups()
            ent = entries.setdefault(name, Entry(name))
            ent.engine_fail = verdict == "FAIL"
            # The engine's per-test line is authoritative for subtests (which
            # have no bracket); for top-level tests the record stream wins.
            if "/" in name or not ent.status:
                ent.status = verdict if verdict != "PASS" else ent.status or "PASS"
            continue
        lm = LOAD_FAIL.match(line)
        if lm and not line.startswith("# run"):
            crashes.append(line.lstrip("# ").strip())
            continue
        if line.startswith("panic:") or line.startswith("fatal error:"):
            errors.append(line.split(":")[-1].strip())
        if current is not None:
            entries.setdefault(current, Entry(current)).output.append(line)
    return entries, errors, crashes


def panic_frame(output: list[str]) -> str:
    """Return the first `cmd/bridge/*_test.go:NN` frame in a stack trace."""
    for line in output:
        m = re.search(r"(cmd/bridge/[A-Za-z0-9_.\-]+_test\.go:\d+)", line)
        if m:
            return m.group(1)
        m = re.search(r"^\s*([A-Za-z0-9_.\-]+_test\.go:\d+)", line)
        if m:
            return "cmd/bridge/" + m.group(1)
    return ""


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--run-dir", required=True)
    ap.add_argument("--records", required=True)
    ap.add_argument("--raw", required=True)
    ap.add_argument("--rc", type=int, required=True)
    ap.add_argument("--elapsed-ms", type=int, required=True)
    ap.add_argument("--tier", default="test")
    ap.add_argument("--sha", default="unknown")
    ap.add_argument("--branch", default="unknown")
    ap.add_argument("--tree", default="unknown")
    ap.add_argument("--filter", default="")
    ap.add_argument("--cpus", default="?")
    ap.add_argument("--parallel", default="?")
    ap.add_argument("--mem", default="?")
    ap.add_argument("--ram-scratch", default="0")
    ap.add_argument("--stamp", default="")
    ap.add_argument("--image-build-ms", type=int, default=0)
    args = ap.parse_args()

    run_dir = os.path.abspath(args.run_dir)
    run_name = os.path.basename(run_dir)
    out_dir = os.path.dirname(run_dir)
    raw = read_raw(args.raw)
    records, stray = read_records(args.records)

    # --- Rebuild the report from records + raw log ------------------------
    entries: dict[str, Entry] = {}
    order: list[str] = []
    open_bracket: Entry | None = None
    summary_seen: dict[str, int] = {}
    testmain = ""
    began = 0
    started: set[str] = set()
    records_told = 0
    crashes: list[str] = []
    errors: list[str] = []
    died = ""
    pkg = ""

    def entry(name: str, site: str = "") -> Entry:
        ent = entries.get(name)
        if ent is None:
            ent = entries[name] = Entry(name, site)
            order.append(name)
        elif site and not ent.site:
            ent.site = site
        return ent

    for kind, body in records:
        if kind == "RUN":
            pkg = body.strip()
        elif kind == "TESTMAIN":
            testmain = body.strip()
        elif kind == "BEGIN":
            m = BEGIN_ID.match(body)
            site, name = (m.group(1), m.group(2)) if m else ("", body.strip())
            ent = entry(name, site)
            if ent.status:
                # Re-run under a filter or a duplicated bracket: keep the last.
                ent.status, ent.ms = "", 0
            open_bracket = ent
            started.add(name)
            began += 1
        elif kind == "TEST":
            m = TEST_LINE.match(body)
            if not m:
                stray.append(f"malformed TEST record: {body!r}")
                continue
            verdict, name, ms = m.group(1), m.group(2), int(m.group(3))
            ent = entry(name)
            ent.status = verdict
            ent.ms = ms
            if open_bracket is ent:
                open_bracket = None
            records_told += 1
        elif kind == "ASSERT":
            m = re.match(r"^(\S+):(\d+): (.*)$", body)
            assert_site, msg = ((m.group(1) + ":" + m.group(2), m.group(3)) if m else ("", body))
            target = open_bracket.name if open_bracket else ""
            if not target:
                # Failures in deferred cleanup after TEST: attribute by site.
                for name in reversed(order):
                    if entries[name].site == assert_site:
                        target = name
                        break
            if not target:
                target = order[-1] if order else "unknown"
            ent = entry(target)
            ent.asserts.append(f"{assert_site or ent.site}: {msg}")
            if not ent.status:
                ent.status = "FAIL"
        elif kind == "NOTE":
            name, _, note = body.partition(" ")
            entry(name).note = note
        elif kind == "CRASH":
            parts = body.split(" ", 2)
            site = parts[0] if parts else ""
            crashes.append(body)
            ent = entry(f"LOAD FAILURE {parts[1] if len(parts) > 1 else pkg}", site)
            ent.status = "CRASH"
            ent.asserts.append(f"{site}: {parts[2] if len(parts) > 2 else ''}")
        elif kind == "SUMMARY":
            f = body.split()
            if len(f) == 3:
                summary_seen = {"begin": int(f[0]), "test": int(f[1]), "crash": int(f[2])}
        elif kind == "DIED":
            died = body

    # Engine log: subtest results and per-test output.
    engine, raw_errors, load_failures = attribute(raw)
    for name, ent in engine.items():
        if name not in entries:
            # The engine knows tests the record stream never saw (a process that
            # died before TestMain, or a subtest): keep the engine's identity.
            entries[name] = ent
            order.append(name)
        else:
            entries[name].output = ent.output or entries[name].output
            if ent.engine_fail and entries[name].status in ("", "PASS"):
                entries[name].status = "FAIL"
            if ent.status == "SKIP" and not entries[name].status:
                entries[name].status = "SKIP"
    errors.extend(raw_errors)
    for failure in load_failures:
        crashes.append(failure)

    # A panic leaves no ASSERT record; use the engine's own frame so L2 still
    # carries a source line.
    for name in order:
        ent = entries[name]
        if not ent.asserts and ent.status in ("FAIL", "ERROR"):
            if frame := panic_frame(ent.output):
                ent.asserts.append(f"{frame}: test aborted before recording an assertion")

    # --- Crash attribution (BEGIN without TEST) ---------------------------
    # Only *bracketed* tests (top level) need a TEST record: a subtest has no
    # BEGIN of its own, and the engine's own line carries its verdict.
    for name in order:
        ent = entries[name]
        if ent.status:
            continue
        if name not in started:
            # A subtest has no bracket of its own. Its verdict comes from the
            # engine's indented `--- PASS|FAIL:` line (recorded above); if the
            # engine never printed one, inherit the parent's status rather
            # than inventing an ERROR.
            parent = name.split("/")[0]
            if parent in entries and entries[parent].status:
                ent.status = entries[parent].status
            else:
                ent.status = "SKIP"
            continue
        ent.status = "ERROR"
        ent.asserts.append(f"{ent.site}: no TEST record — the test did not finish")

    # --- Count-mismatch guard (parser drift) -----------------------------
    mismatch = ""
    counted = {"begin": began, "test": records_told, "crash": len(crashes)}
    if summary_seen and summary_seen != counted:
        mismatch = (
            f"runner reported {summary_seen['begin']} BEGIN/{summary_seen['test']} TEST/"
            f"{summary_seen['crash']} CRASH, shell counted "
            f"{counted['begin']}/{counted['test']}/{counted['crash']}"
        )
    if stray:
        mismatch = (mismatch + "; " if mismatch else "") + f"{len(stray)} malformed record line(s)"
    # A process that died mid-run legitimately never reaches its SUMMARY; that
    # is reported as an ERROR by the bracket rule, not as parser drift. Only a
    # summary that is *present but different* means the parser drifted.
    if testmain == "done" and not summary_seen:
        # Finished the process but emitted no total: the record stream is
        # untrustworthy, so say so rather than reporting a clean pass.
        mismatch = (mismatch + "; " if mismatch else "") + "TESTMAIN finished without a SUMMARY record"

    # --- Statuses ---------------------------------------------------------
    counts = {"pass": 0, "fail": 0, "skip": 0, "error": 0, "crash": 0}

    def tally() -> None:
        for k in counts:
            counts[k] = 0
        for name in order:
            st = entries[name].status.lower()
            if st in counts:
                counts[st] += 1
            else:
                counts["error"] += 1

    tally()
    failed_names = [n for n in order if entries[n].status in ("FAIL", "ERROR", "CRASH")]
    verdict = "PASS"
    if args.rc == 124:
        verdict = "TIMEOUT"
    elif failed_names or args.rc != 0:
        verdict = "FAIL"
    if mismatch:
        # Counts cannot be trusted; never report PASS on a drifted parse.
        if verdict == "PASS":
            verdict = "FAIL"
        counts["unreliable"] = 1

    total = counts["pass"] + counts["fail"] + counts["error"] + counts["crash"] + counts["skip"]

    # --- L1 summary.txt ---------------------------------------------------
    elapsed_s = args.elapsed_ms / 1000.0
    lines: list[str] = []
    head = f"{verdict}  {args.tier}  {total} tests: {counts['pass']} passed"
    if counts["fail"]:
        head += f", {counts['fail']} failed"
    if counts["error"]:
        head += f", {counts['error']} error"
    if counts["crash"]:
        head += f", {counts['crash']} crash"
    if counts["skip"]:
        head += f", {counts['skip']} skipped"
    head += f"  {elapsed_s:.2f}s  sha={args.sha} {args.tree}"
    lines.append(head)
    if mismatch:
        lines.append(f"COUNT MISMATCH — counts unreliable: {mismatch}")
    first = failed_names[:3]
    for name in first:
        ent = entries[name]
        detail = ent.asserts[0] if ent.asserts else (ent.output[0] if ent.output else ent.status)
        lines.append(f"  {ent.status} {name}")
        lines.append(f"    {detail}")
    if len(failed_names) > len(first):
        lines.append(f"  … {len(failed_names) - len(first)} more in failures.txt")
    lines.append(f"run: {run_dir}")
    if failed_names:
        lines.append(f"next: scripts/test.sh --full {failed_names[0]}   # or read failures.txt")
    summary = "\n".join(lines) + "\n"

    # --- L2 failures.txt --------------------------------------------------
    flines: list[str] = []
    for name in failed_names:
        ent = entries[name]
        flines.append(f"{ent.status} {name}  ({ent.site or 'no location'})")
        for a in ent.asserts or ["no assertion detail"]:
            flines.append(f"  {a}")
        if errors and ent is entries[failed_names[0]]:
            for e in errors[:3]:
                flines.append(f"  engine: {e}")
        tail = ent.output[-20:]
        for line in tail:
            flines.append(f"  | {line}")
        flines.append("")
    if mismatch:
        flines.append(f"COUNT MISMATCH: {mismatch}")
        flines.append("")
    for line in stray[:20]:
        flines.append(f"stray-record: {line}")
    if died:
        flines.append(f"process announced: {died}")
    if args.rc == 124:
        flines.append("TIMEOUT: the run exceeded its budget; raw.log ends where it stopped")

    # --- L3 detail/<suite>/<test>.log ------------------------------------
    suite = pkg or "suite"
    detail_dir = os.path.join(run_dir, "detail", suite)
    os.makedirs(detail_dir, exist_ok=True)
    for name in order:
        ent = entries[name]
        if not ent.output and not ent.asserts and not ent.note:
            continue
        body: list[str] = [f"# {name}", f"# status: {ent.status}  site: {ent.site or '-'}  ms: {ent.ms}"]
        body.extend(f"# assert: {a}" for a in ent.asserts)
        if ent.note:
            body.append(f"# note: {ent.note}")
        body.append("")
        body.extend(ent.output)
        with open(os.path.join(detail_dir, safe_name(name) + ".log"), "w", encoding="utf-8") as fh:
            fh.write("\n".join(body).rstrip() + "\n")

    # --- tests.txt, meta.txt, history.tsv --------------------------------
    with open(os.path.join(run_dir, "tests.txt"), "w", encoding="utf-8") as fh:
        fh.write("STATUS\tMS\tTEST\tSITE\n")
        for name in order:
            ent = entries[name]
            fh.write(f"{ent.status}\t{ent.ms}\t{name}\t{ent.site}\n")

    meta = {
        "run": run_name,
        "started": args.stamp,
        "finished": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "sha": args.sha,
        "branch": args.branch,
        "tree": args.tree,
        "tier": args.tier,
        "filter": args.filter,
        "engine_exit": args.rc,
        "verdict": verdict,
        "elapsed_ms": args.elapsed_ms,
        "suite_ms": max(ent.ms for ent in entries.values()) if entries else 0,
        "image_build_ms": args.image_build_ms,
        "cpus": args.cpus,
        "parallel": args.parallel,
        "mem_cap": args.mem,
        "ram_scratch": args.ram_scratch,
        "counts": counts,
        "records": counted,
        "count_mismatch": mismatch,
    }
    with open(os.path.join(run_dir, "meta.txt"), "w", encoding="utf-8") as fh:
        for k, v in meta.items():
            fh.write(f"{k}: {v}\n")

    ledger = os.path.join(out_dir, "history.tsv")
    new = not os.path.exists(ledger)
    with open(ledger, "a", encoding="utf-8") as fh:
        if new:
            fh.write("run\tsha\tbranch\ttree\ttier\tverdict\ttotal\tpass\tfail\terror\tcrash\tskip"
                     "\tms\tfilter\n")
        fh.write("\t".join(str(x) for x in [
            run_name, args.sha, args.branch, args.tree, args.tier, verdict, total,
            counts["pass"], counts["fail"], counts["error"], counts["crash"], counts["skip"],
            args.elapsed_ms, args.filter.replace("\t", " "),
        ]) + "\n")

    # --- publish ----------------------------------------------------------
    with open(os.path.join(run_dir, "failures.txt"), "w", encoding="utf-8") as fh:
        text = "\n".join(flines).rstrip()
        fh.write((text + "\n") if text else "no failures\n")
    with open(os.path.join(run_dir, "summary.txt"), "w", encoding="utf-8") as fh:
        fh.write(summary)

    link = os.path.join(out_dir, "latest")
    tmp_link = link + ".new"
    try:
        if os.path.lexists(tmp_link):
            os.remove(tmp_link)
        os.symlink(run_name, tmp_link)
        os.replace(tmp_link, link)
    except OSError:
        pass

    sys.stdout.write(summary)
    sys.stdout.flush()
    return 0 if verdict == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
