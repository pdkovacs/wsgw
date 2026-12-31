#!/usr/bin/env python3
"""Checks what a failure did to the clients and the app: see failure.sh, which records it.

failure.py <directory of the recording>. Exits with 1 if a check has failed.
"""
import collections
import json
import pathlib
import re
import sys
from datetime import datetime, timezone

# The sweeper reaps a dead instance after its heartbeat has expired (15 s), at the next sweep (every 10 s)
REAP_LIMIT = 27
# How long after Valkey's return the instances register their connections again: they check every 10 s, and need a moment to
# reconnect to Valkey
REGISTER_LIMIT = 14
RECONNECT_LIMIT = 10
# A delivery under way when a client's connection ends is lost. What the app has started to send this long before that isn't
IN_FLIGHT = 1.0


def parse_time(text):
    return datetime.fromisoformat(text).timestamp()


class Recording:
    def __init__(self, directory):
        self.dir = pathlib.Path(directory)
        self.scenario = re.search(r"scenario=(\S+)", self.text("meta.txt")).group(1)
        self.start = parse_time(self.text("failure-start.txt"))
        self.end = parse_time(self.text("failure-end.txt"))
        report = json.loads(self.text("report.json"))
        self.connections = report["connections"]
        self.messages = report["messages"]
        for connection in self.connections:
            connection["opened"] = parse_time(connection["openedAt"])
            connection["ended"] = parse_time(connection["endedAt"]) if connection["endedAt"] else None
        if not all(connection["connectionId"] for connection in self.connections):
            sys.exit("the driver doesn't know the connection ids: does wsgw run with WSGW_ACK_NEW_CONN_WITH_CONN_ID=true?")
        for message in self.messages:
            message["sent"] = parse_time(message["sentAt"])
            message["delivered"] = parse_time(message["deliveredAt"]) if message["deliveredAt"] else None
        self.owner_of = {conn: owner for owner, conn in (line.split() for line in self.text("owners.txt").splitlines())}
        victims = set(self.text("victims.txt").split())
        self.victims = {owner for owner in self.owner_of.values() if owner.split(":")[0] in victims}
        self.valkey = [json.loads(line) for line in self.text("valkey.txt").splitlines() if line.startswith('{"') and line.endswith("}")]
        self.app_log = list(self.log_lines("log-wsgw-e2e-app-*.txt", without="proxy"))

    def text(self, name):
        return (self.dir / name).read_text().strip()

    def log_lines(self, pattern, without):
        seen = set()
        for file in self.dir.glob(pattern):
            if without in file.name:
                continue
            for line in file.read_text(errors="replace").splitlines():
                if line in seen or not line.startswith("{"):
                    continue
                seen.add(line)
                try:
                    entry = json.loads(line)
                    entry["at"] = parse_time(entry["time"])
                except (ValueError, KeyError):
                    continue
                yield entry

    def after(self, time):
        return f"{time - self.start:.1f} s"


class Checks:
    def __init__(self):
        self.failed = False

    def check(self, ok, text):
        self.failed |= not ok
        print(f"  {'ok    ' if ok else 'FAILED'} {text}")


def at_most(values):
    return max(values, default=0)


def check_clients(rec, checks):
    """The connections: only those of the failed instances end, and all of these clients come back."""
    by_user = collections.defaultdict(list)
    for connection in rec.connections:
        by_user[connection["user"]].append(connection)
    ended = [c for c in rec.connections if c["ended"]]
    hit = [c for c in ended if rec.owner_of.get(c["connectionId"]) in rec.victims]
    others = [c for c in ended if c["connectionId"] in rec.owner_of and c not in hit]
    expected = sum(1 for owner in rec.owner_of.values() if owner in rec.victims)

    if rec.victims:
        checks.check(len(hit) == expected, f"{len(hit)} of the {expected} connections of the failed instances ended")
    checks.check(not others, f"{len(others)} connections of the other instances ended")

    away = []  # (user, from, to) without a connection
    never_back = 0
    for user, connections in by_user.items():
        connections.sort(key=lambda c: c["opened"])
        for connection, following in zip(connections, connections[1:]):
            away.append((user, connection["ended"], following["opened"]))
        never_back += connections[-1]["ended"] is not None
    if ended:
        checks.check(never_back == 0, f"{never_back} clients didn't come back")
        longest = at_most(back - lost for _, lost, back in away)
        # In a rollout, the instances stop one after the other
        checks.check(longest <= RECONNECT_LIMIT, f"clients were away for {longest:.1f} s at most (limit {RECONNECT_LIMIT} s), "
                     f"the last one was back after {rec.after(at_most(back for _, _, back in away))}")
        times = collections.Counter(len(connections) - 1 for connections in by_user.values())
        print("         clients by how often they had to reconnect: " + ", ".join(f"{n}x: {times[n]}" for n in sorted(times)))
        print("         reasons: " + "; ".join(f"{n} {reason}" for reason, n in collections.Counter(
            re.sub(r"\d+\.\d+\.\d+\.\d+:\d+", "...", c["endReason"]) for c in ended).most_common(4)))
    return away


def check_messages(rec, checks, away):
    """The messages: only those are lost that were sent while their client had no connection, or was just losing it."""
    away_of = collections.defaultdict(list)
    for user, lost, back in away:
        away_of[user].append((lost, back))
    missing = [m for m in rec.messages if not m["delivered"]]
    unexplained = [m for m in missing if not any(lost - IN_FLIGHT <= m["sent"] <= back for lost, back in away_of[m["user"]])]
    print(f"         {len(rec.messages)} messages sent, {len(missing)} didn't arrive, "
          f"{len(missing) - len(unexplained)} of these because their client was away")

    before = [m for m in missing if m["sent"] < rec.start - IN_FLIGHT]
    checks.check(not before, f"{len(before)} messages from before the failure didn't arrive")
    unexplained = [m for m in unexplained if m not in before]
    if unexplained:
        sent = [m["sent"] for m in unexplained]
        users = {m["user"] for m in unexplained}
        when = f", sent {rec.after(min(sent))} to {rec.after(max(sent))} after the failure, to {len(users)} clients"
    else:
        when = ""
    checks.check(not unexplained, f"{len(unexplained)} messages to connected clients didn't arrive{when}")
    repeated = sum(1 for m in rec.messages if m["deliveries"] > 1)
    checks.check(repeated == 0, f"{repeated} messages arrived more than once")

    last_users = {m["user"] for m in rec.messages if m["sent"] > max(x["sent"] for x in rec.messages) - 5}
    reached = {m["user"] for m in rec.messages if m["delivered"] and m["sent"] > max(x["sent"] for x in rec.messages) - 5}
    cut_off = last_users - reached
    checks.check(not cut_off, f"{len(cut_off)} clients got nothing in the last 5 s of the run")

    def slowest(messages):
        return at_most(m["delivered"] - m["sent"] for m in messages if m["delivered"])
    print(f"         slowest delivery: {slowest([m for m in rec.messages if m['sent'] < rec.start - 5]) * 1000:.0f} ms before the failure, "
          f"{slowest([m for m in rec.messages if m['sent'] >= rec.start - 5]) * 1000:.0f} ms afterwards")


def failed_pushes(rec):
    """The pushes that the app didn't succeed with: (time, status, connection id)"""
    for entry in rec.app_log:
        if entry.get("message") == "push failed" or str(entry.get("message", "")).startswith("connection gone"):
            yield entry["at"], str(entry["status"]), entry["connId"]


def print_pushes(rec):
    by_status = collections.defaultdict(list)
    for time, status, connection in failed_pushes(rec):
        by_status[status, "a lost" if rec.owner_of.get(connection) in rec.victims else "another"].append(time)
    for (status, whose), times in sorted(by_status.items()):
        print(f"         {len(times)} pushes to {whose} connection got {status}, {rec.after(min(times))} to {rec.after(max(times))} after the failure")
    if not by_status:
        print("         no push failed")


def check_forgotten(rec, checks, limit):
    """The app is told by 410 that the lost connections are gone, not by a notification."""
    lost = {connection for connection, owner in rec.owner_of.items() if owner in rec.victims}
    gone = {}
    for time, status, connection in failed_pushes(rec):
        if status == "410" and connection in lost:
            gone.setdefault(connection, time)
    checks.check(set(gone) == lost, f"the app got 410 for {len(gone)} of the {len(lost)} lost connections")
    last = at_most(gone.values()) - rec.start if gone else 0
    checks.check(last <= limit, f"the last of them came after {last:.1f} s (limit {limit} s)")


def check_notifications(rec, checks, expected_each):
    notified = collections.Counter(entry.get("connid") for entry in rec.app_log if entry.get("message") == "incoming disconnection request...")
    lost = [connection for connection, owner in rec.owner_of.items() if owner in rec.victims]
    right = sum(1 for connection in lost if notified[connection] == expected_each)
    checks.check(right == len(lost), f"the app was notified {expected_each}x of the end of {right} of the {len(lost)} lost connections")


def check_live_forgotten(rec, checks):
    """An app that gets 410 forgets the connection, and has no way to learn that it is still open."""
    open_ones = {c["connectionId"] for c in rec.connections if not c["ended"]}
    forgotten = {connection for _, status, connection in failed_pushes(rec) if status == "410"} & open_ones
    checks.check(not forgotten, f"the app got 410 for {len(forgotten)} of the {len(open_ones)} open connections, and forgot them")


def check_reaped(rec, checks):
    for victim in rec.victims:
        last_seen = at_most(s["time"] for s in rec.valkey if any(run["id"] == victim for run in s["runs"]))
        went = [s["time"] for s in rec.valkey if s["time"] > last_seen]
        checks.check(bool(went) and last_seen - rec.start <= REAP_LIMIT,
                     f"the sweeper removed the crashed instance's entries after {last_seen - rec.start:.1f} s (limit {REAP_LIMIT} s)")


def check_registered_again(rec, checks):
    # The app's log knows only the pushes: the samples show when Valkey was back, and when it had all connections again
    total = len(rec.owner_of)
    later = [s for s in rec.valkey if s["time"] > rec.start]
    empty = next((s["time"] for s in later if sum(run["connections"] for run in s["runs"]) < total), None)
    if empty is None:
        checks.check(False, "Valkey didn't lose its data: was it really restarted?")
        return
    print(f"         Valkey was back after {rec.after(empty)}")
    full = next((s["time"] for s in later if s["time"] > empty and sum(run["connections"] for run in s["runs"]) == total), None)
    checks.check(full is not None and full - empty <= REGISTER_LIMIT, "the connections were never all registered again" if full is None else
                 f"all {total} connections were registered again {full - empty:.1f} s later (limit {REGISTER_LIMIT} s)")


def main():
    rec = Recording(sys.argv[1])
    checks = Checks()
    print(f"{rec.scenario}: {len(rec.owner_of)} connections, {sum(1 for o in rec.owner_of.values() if o in rec.victims)} of them at the failed instances")
    away = check_clients(rec, checks)
    check_messages(rec, checks, away)
    print_pushes(rec)
    if rec.scenario in ("stop", "rollout"):
        check_notifications(rec, checks, 1)
    if rec.scenario in ("lost", "crash"):
        check_notifications(rec, checks, 0)
        check_forgotten(rec, checks, REAP_LIMIT + 1)
        check_reaped(rec, checks)
    if rec.scenario == "valkey":
        check_live_forgotten(rec, checks)
        check_registered_again(rec, checks)
    print(f"recorded in {rec.dir}")
    sys.exit(checks.failed)


if __name__ == "__main__":
    main()
