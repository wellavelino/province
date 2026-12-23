#!/usr/bin/env python3
"""Measures how long `province group fork` takes, and who takes the time.

It copies running envs several times with each number of copies, removes the
copies, and prints a table with the median of the runs. For each step it also
says how long virtax was at work and how long Province was: Province does
everything on the machines by running virtax's command `vx`, so this puts a
small script in front of `vx` that notes when each call starts and ends. While
at least one call runs, the time is virtax's (the start of the vx program
included). The rest is Province's own, its short pauses between two looks at a
machine that is still starting included.

The envs stand still for a moment in every run, so use envs of your own for
this. The first run of each number is a warm-up and is not counted.

  ./bench.py --env app --env db --copies 1,2,4 --runs 5 --out bench.json
"""

import argparse
import json
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time

SHIM = """#!/bin/bash
start=$EPOCHREALTIME
{vx} "$@"
code=$?
end=$EPOCHREALTIME
printf '%s\\t%s\\t%s\\n' "${{start/,/.}}" "${{end/,/.}}" "$1 $2" >>{log}
exit $code
"""

# The steps of a fork, in order, as in its timings_ms.
STEPS = {
    "preflight": "check that the envs can be copied",
    "networks": "make a network for each copy",
    "pause": "pause all, capture all, let them run again",
    "save": "wait until the captures can be used",
    "start": "start the copies and wait until they answer",
    "cleanup": "remove the captures and keep the open connections",
}


def province(args, env):
    """Runs province, and returns its JSON and when it started and ended."""
    start = time.time()
    p = subprocess.run([args[0], "--json", *args[1:]], env=env, stdout=subprocess.PIPE, text=True)
    end = time.time()
    if p.returncode != 0:
        sys.exit(f"{' '.join(args)} failed:\n{p.stdout}")
    return json.loads(p.stdout), start, end


def busy(calls, start, end):
    """The seconds between start and end in which at least one call ran."""
    total, at = 0.0, start
    for s, e, _ in sorted(calls):
        s, e = max(s, at), min(e, end)
        if e > s:
            total, at = total + e - s, e
    return total


def read_calls(log):
    calls = []
    with open(log) as f:
        for line in f:
            s, e, what = line.rstrip("\n").split("\t")
            calls.append((float(s), float(e), what))
    open(log, "w").close()
    return calls


def one_run(o, env, log, n):
    names = [f"{o.name}-{i + 1}" for i in range(n)]
    open(log, "w").close()
    envs = [a for e in o.env for a in ("--env", e)]
    fork, start, end = province([o.province, "group", "fork", *names, *envs], env)
    try:
        calls = read_calls(log)
    finally:
        _, dstart, dend = province([o.province, "group", "destroy", *names, "--yes"], env)

    ms = fork["timings_ms"]
    ms["cleanup"] = ms["total"] - sum(ms.get(s, 0) for s in STEPS if s != "cleanup")
    run = {"ready_ms": (end - start) * 1000, "destroy_ms": (dend - dstart) * 1000,
           "paused_ms": max(fork["paused_ms"].values()), "steps": {}, "calls": {}}
    # Province's clock for the steps begins a little after the process does.
    at = end - ms["total"] / 1000
    for s in STEPS:
        until = at + ms[s] / 1000
        vx = busy(calls, at, until) * 1000
        run["steps"][s] = {"ms": ms[s], "virtax_ms": vx, "province_ms": max(0, ms[s] - vx)}
        at = until
    for s, e, what in calls:
        run["calls"].setdefault(what, []).append((e - s) * 1000)
    return run


def median(values):
    return round(statistics.median(values))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--env", action="append", required=True, help="env to copy (repeatable)")
    p.add_argument("--copies", default="1,2,4", help="numbers of copies to try")
    p.add_argument("--runs", type=int, default=5, help="runs that count, for each number")
    p.add_argument("--name", default="bench", help="the copies are called <name>-1 and so on")
    p.add_argument("--province", default="province")
    p.add_argument("--out", help="write all measurements to this file, as JSON")
    o = p.parse_args()
    vx = shutil.which("vx") or sys.exit("vx is not on PATH")
    counts = [int(c) for c in o.copies.split(",")]

    results = {}
    with tempfile.TemporaryDirectory() as work:
        log, shim = os.path.join(work, "calls"), os.path.join(work, "vx")
        with open(shim, "w") as f:
            f.write(SHIM.format(vx=vx, log=log))
        os.chmod(shim, 0o755)
        env = {**os.environ, "PATH": work + ":" + os.environ["PATH"]}
        for n in counts:
            one_run(o, env, log, n)
            results[n] = [one_run(o, env, log, n) for _ in range(o.runs)]
            print(f"{n} copies: done", file=sys.stderr)
    if o.out:
        with open(o.out, "w") as f:
            json.dump(results, f, indent=1)

    print(f"Copies of {' and '.join(o.env)}, median of {o.runs} runs, in ms\n")
    print("| | " + " | ".join(f"{n} {'copy' if n == 1 else 'copies'}" for n in counts) + " |")
    print("|---" * (len(counts) + 1) + "|")

    def row(what, value):
        print(f"| {what} | " + " | ".join(str(value(results[n])) for n in counts) + " |")

    row("**until all copies answer**", lambda rs: median(r["ready_ms"] for r in rs))
    row("**the originals stand still**", lambda rs: median(r["paused_ms"] for r in rs))
    for s, about in STEPS.items():
        row(f"{about}: virtax + Province", lambda rs: "{} + {}".format(
            median(r["steps"][s]["virtax_ms"] for r in rs), median(r["steps"][s]["province_ms"] for r in rs)))
    row("remove the copies", lambda rs: median(r["destroy_ms"] for r in rs))

    print(f"\nEach vx call, with {counts[-1]} copies: how many in a fork, and the median time\n\n| call | number | ms |\n|---|---|---|")
    last = results[counts[-1]]
    times = {}
    for r in last:
        for what, ms in r["calls"].items():
            times.setdefault(what, []).extend(ms)
    for what, ms in sorted(times.items(), key=lambda kv: -sum(kv[1])):
        print(f"| vx {what} | {len(ms) / len(last):g} | {median(ms)} |")


if __name__ == "__main__":
    main()
