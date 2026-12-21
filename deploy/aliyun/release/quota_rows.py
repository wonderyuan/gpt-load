"""Check that startup would accept every access-key cost-limit checkpoint.

Usage: quota_rows.py DB [--check] [KEY_ID ...]
Without --check, print the checkpoints of the given keys (all keys if none).
With --check, print only the states Restore would reject and exit non-zero if there are any.
"""
import sqlite3
import sys

db = sys.argv[1]
check = "--check" in sys.argv[2:]
keys = [int(a) for a in sys.argv[2:] if a.isdigit()]

con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
con.row_factory = sqlite3.Row
where = "where r.access_key_id in (%s)" % ",".join("?" * len(keys)) if keys else ""
rows = [dict(r) for r in con.execute(
    """select r.id rule_id, r.access_key_id key_id, r.kind, r.period_seconds period, r.rule_revision rev,
              r.upstream_allocation is not null upstream,
              s.rule_revision s_rev, s.used_nano_usd used,
              s.window_started_at_ms w_start, s.window_ends_at_ms w_end,
              s.window_generation gen, s.snapshot_version snap
       from access_key_cost_limit_rules r
       left join access_key_cost_limit_states s on s.rule_id = r.id
       """ + where + " order by r.access_key_id, r.id", keys)]
con.close()


def broken(r):
    if r["s_rev"] is None:
        return "state row missing"
    if r["s_rev"] != r["rev"]:
        return "revision mismatch"
    if r["used"] is None or r["used"] < 0 or not r["snap"]:
        return "invalid usage or snapshot version"
    start, end, gen = r["w_start"], r["w_end"], r["gen"]
    if (start is None) != (end is None):
        return "incomplete window"
    if start is not None and (start < 0 or end <= start):
        return "invalid window"
    if r["kind"] == "total":
        return None if start is None and gen == 0 else "total rule with window state"
    if start is None:
        return None if r["used"] == 0 and gen == 0 else "inactive state has usage or generation"
    if gen == 0:
        return "active state has no generation"
    if end - start != r["period"] * 1000:
        return "window duration does not match period"
    return None


bad = [(r["rule_id"], reason) for r in rows if (reason := broken(r))]
if check:
    for rule_id, reason in bad:
        print(f"RESTORE_CHECK rejected rule {rule_id}: {reason}")
    if bad:
        sys.exit(1)
    print(f"RESTORE_CHECK ok ({len(rows)} rules)")
else:
    for r in rows:
        print("  rule {rule_id} key {key_id} {kind} period={period} rev={rev} upstream={upstream} | "
              "used={used} window={w_start}..{w_end} gen={gen} snap={snap}".format(**r))
