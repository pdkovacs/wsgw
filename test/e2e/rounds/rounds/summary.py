"""Per run: pushes and drain time from the app's log, sockets, CPU time and memory from the pods.

Usage: summary.py [--averages] [--save] <round directory>...
  --averages  one line per round instead, over its warm runs: without the first one, or for Java, if there are 7 runs or
              more, without the first four
  --save      keep the deliveries from Prometheus in the round's directory, for when it no longer has them

"node gw", "node app" and "node cl" are how busy the CPU of the gateway's, the app's (the busiest, if there are several) and the
driver's node is on average between the first and the last push. On minikube, they are all the same machine.
"missed" compares the pushes with the deliveries that the test driver counted, as Prometheus has them (PROMETHEUS_URL, or
the service in minikube's monitoring namespace). "?" if Prometheus doesn't answer or no longer has them.
Reads the recordings of older rounds, too: one app instance, without CPU time and memory.
"""
import datetime
import functools
import glob
import json
import os
import re
import subprocess
import sys
import urllib.parse
import urllib.request

# CPU time is counted from the start of a run until this long after its end or last push: connecting, pushing and closing.
CPU_TAIL = 5
# Gaps between two pushes that count as standing still, as in section 13 of e2e-p99-vs-go-measurements.md
GAP = 0.010


def lines(path):
    with open(path, errors='replace') as f:
        return f.read().splitlines()


def epoch(s):
    s = re.sub(r'(\.\d{6})\d+', r'\1', s).replace('Z', '+00:00')
    return datetime.datetime.fromisoformat(s).timestamp()


def read_pushes(d):
    pushes, errors = [], []
    for path in glob.glob(d + '/pushes*.txt'):
        last = 0
        for l in lines(path):
            if l.startswith('P '):
                last = epoch(l[2:].strip())
                pushes.append(last)
            elif l.startswith('E '):
                m = re.search(r'"(?:time|@timestamp)":"([^"]+)"', l)
                errors.append((epoch(m[1]) if m else last, l[2:]))
    return sorted(pushes), errors


def read_samples(d, pod):
    """One list of samples per pod."""
    return [[tuple(map(float, l.split())) for l in lines(p) if len(l.split()) in (6, 10)]
            for p in sorted(glob.glob(f'{d}/sockets-{pod}*.txt'))]


@functools.cache
def prometheus_url():
    return os.environ.get('PROMETHEUS_URL') or 'http://' + subprocess.run(
        ['kubectl', '--context', 'minikube', '--request-timeout=5s', '-n', 'monitoring', 'get', 'service', 'prometheus-service',
         '-o', 'jsonpath={.spec.clusterIP}'], capture_output=True, text=True, check=True).stdout


def saved_deliveries(d):
    try:
        with open(d + '/deliveries.json') as f:
            return json.load(f)
    except FileNotFoundError:
        return {}


prometheus_answers = True


def deliveries(run_id, start):
    """How many deliveries the test driver counted in the run, or None if unknown."""
    global prometheus_answers
    if not prometheus_answers:
        return None
    query = ' or '.join(f'max(max_over_time(ws_e2e_test_delivery_duration_{unit}_count{{runId="{run_id}"}}[10m]))' for unit in ('ms', 'us'))
    try:
        # Metrics come every few seconds: look a while after the run, but not into the future
        at = min(start + 60, datetime.datetime.now().timestamp())
        url = prometheus_url() + '/api/v1/query?' + urllib.parse.urlencode({'query': query, 'time': at})
        with urllib.request.urlopen(url, timeout=5) as answer:
            result = json.load(answer)['data']['result']
        return int(float(result[0]['value'][1])) if result else None
    except (OSError, subprocess.CalledProcessError) as e:
        prometheus_answers = False  # don't wait for the timeout again for every other run
        print(f'No deliveries from Prometheus: {e}', file=sys.stderr)
        return None
    except (ValueError, KeyError):
        return None


def node_cpu(samples, first, last):
    """CPU time (s) of the whole machine from the first push to the last, minus what it uses when idle.

    Interpolated between samples a second apart, so only roughly right for a short drain. Idle is 45 to 70 s after the
    last push: the pause between runs has to be longer than that.
    """
    def at(t):
        for a, b in zip(samples, samples[1:]):
            if a[0] <= t < b[0]:
                return (a[8] + (b[8] - a[8]) * (t - a[0]) / (b[0] - a[0])) / 100  # 100 ticks per second
        return None
    points = [at(t) for t in (first, last, last + 45, last + 70)]
    if None in points:
        return None
    return points[1] - points[0] - (points[3] - points[2]) / 25 * (last - first)


def node_busy_between(samples, first, last):
    """The share of its CPU that a node uses between two times, or None without samples around them."""
    def at(t, column):
        for a, b in zip(samples, samples[1:]):
            if len(a) > 9 and a[0] <= t < b[0]:
                return a[column] + (b[column] - a[column]) * (t - a[0]) / (b[0] - a[0])
        return None
    points = [at(t, column) for t in (first, last) for column in (8, 9)]
    if None in points or points[3] <= points[1]:
        return None
    return (points[2] - points[0]) / (points[3] - points[1])


def summarize(d, averages=False, save=False):
    runs = [l.split(maxsplit=2) for l in lines(d + '/runs.txt')]
    starts = [float(r[0]) for r in runs] + [float('inf')]
    pushes, errors = read_pushes(d)
    samples = {pod: read_samples(d, pod) for pod in ('app', 'gateway', 'client')}
    saved = saved_deliveries(d)

    if not averages:
        print(lines(d + '/meta.txt')[0])
    head = ('run', 'started', 'took s', 'pushes', 'drain s', 'pushes/s', 'still', 'errors', 'TW app', 'TW gw', 'opened',
            'failed', 'overfl', 'retries', 'CPU app', 'CPU gw', 'CPU cl', 'µs/push', 'MB app', 'MB gw', 'node', 'node µs/push', 'missed',
            'node gw', 'node app', 'node cl', 'answer')
    fmt = '{:>3} {:>8} {:>6} {:>6} {:>7} {:>8} {:>5} {:>6} {:>6} {:>6} {:>6} {:>6} {:>6} {:>7} {:>7} {:>6} {:>6} {:>7} {:>6} {:>5} {:>4} {:>12} {:>6} {:>7} {:>8} {:>7}  {}'
    if not averages:
        print(fmt.format(*head))
    rows = []
    for i, r in enumerate(runs):
        start, end, next_start = starts[i], float(r[1]), starts[i + 1]
        t = [x for x in pushes if start <= x < next_start]
        drain = t[-1] - t[0] if len(t) > 1 else 0
        # The Java driver answers before the run is over, so the last push can come after the answer
        active_until = max([end] + t[-1:]) + CPU_TAIL
        still = sum(b - a for a, b in zip(t, t[1:]) if b - a >= GAP)

        def part(pod, until):
            return [[s for s in one if start - 1.5 <= s[0] < until] for one in samples[pod]]

        def peak(pod):  # of the busiest pod: the ports are per pod
            return int(max((s[1] for one in part(pod, next_start) for s in one), default=0))

        def grew(pod, column, until=next_start):  # all pods together
            return sum(one[-1][column] - one[0][column] for one in part(pod, until) if one and len(one[0]) > column)

        def cpu(pod):
            return grew(pod, 6, active_until) / 1e6

        def memory(pod):  # all pods together
            return round(sum(max((s[7] for s in one if len(s) > 7), default=0) for one in part(pod, active_until)) / 1e6)

        total_cpu = cpu('app') + cpu('gateway')
        node_busy = [(b[8] - a[8]) / (b[9] - a[9]) for one in part('gateway', active_until)
                     for a, b in zip(one, one[1:]) if len(a) > 9 and b[9] > a[9]]
        gateway = samples['gateway'][0]
        node = node_cpu(gateway, t[0], t[-1]) if len(t) > 1 and gateway and len(gateway[0]) > 9 else None
        run_id = re.search(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f-]{22}', r[2] if len(r) > 2 else '')
        delivered = None
        if run_id:
            delivered = saved[run_id[0]] if run_id[0] in saved else deliveries(run_id[0], start)
        if save and delivered is not None:
            saved[run_id[0]] = delivered

        def node_share(pod):
            shares = [node_busy_between(one, t[0], t[-1]) for one in samples[pod]] if len(t) > 1 else []
            shares = [share for share in shares if share is not None]
            return f'{100 * max(shares):.0f}%' if shares else '-'

        rows.append((
            i + 1, datetime.datetime.fromtimestamp(start).strftime('%H:%M:%S'), f'{end - start:.1f}', len(t),
            f'{drain:.2f}', round(len(t) / drain) if drain else '-', f'{100 * still / drain:.0f}%' if drain else '-',
            sum(start <= e[0] < next_start for e in errors), peak('app'), peak('gateway'),
            int(grew('app', 2)), int(grew('app', 3)), int(grew('gateway', 4)), int(grew('app', 5)),
            f'{cpu("app"):.1f}', f'{cpu("gateway"):.1f}', f'{cpu("client"):.1f}',
            round(1e6 * total_cpu / len(t)) if t else '-', memory('app'), memory('gateway'),
            f'{100 * max(node_busy, default=0):.0f}%',
            round(1e6 * node / len(t)) if node is not None else '-',
            '?' if delivered is None else len(t) - delivered,
            node_share('gateway'), node_share('app'), node_share('client'), r[2] if len(r) > 2 else ''))
        if not averages:
            print(fmt.format(*rows[-1]))
    if save:
        with open(d + '/deliveries.json', 'w') as f:
            json.dump(saved, f, indent=1)
    if averages:
        print_averages(d, rows)
        return
    kinds = {}
    for _, l in errors:
        m = re.search(r'(cannot assign requested address|connection refused|connection reset|EOF|timeout|deadline exceeded|"message":"[^"]*")', l)
        k = m[1] if m else l[:120]
        kinds[k] = kinds.get(k, 0) + 1
    for k, n in sorted(kinds.items(), key=lambda x: -x[1])[:10]:
        print(f'{n:>7} errors: {k}')


AVERAGES = '{:<44} {:>4} {:>8} {:>15} {:>8} {:>8} {:>12} {:>6} {:>6} {:>7} {:>6} {:>7} {:>8} {:>7}'


def print_averages(d, rows):
    warm = rows[4 if '-java-' in d and len(rows) >= 7 else 1:] or rows
    number = lambda row, column: float(str(row[column]).rstrip('%').replace('-', '0'))
    mean = lambda column: sum(number(row, column) for row in warm) / len(warm)
    speeds = [number(row, 5) for row in warm]
    missed = [row[22] for row in rows]
    print(AVERAGES.format(
        os.path.basename(d), len(warm), round(mean(5)), f'{min(speeds):.0f}-{max(speeds):.0f}', f'{mean(4):.2f}', round(mean(17)),
        round(mean(21)), round(mean(18)), round(mean(19)), sum(row[7] for row in rows), '?' if '?' in missed else sum(missed),
        *(f'{mean(column):.0f}%' for column in (23, 24, 25))))


if __name__ == '__main__':
    only_averages = '--averages' in sys.argv
    if only_averages:
        print(AVERAGES.format('round', 'runs', 'pushes/s', 'range', 'drain s', 'µs/push', 'node µs/push', 'MB app', 'MB gw',
                              'errors', 'missed', 'node gw', 'node app', 'node cl'))
    for directory in sys.argv[1:]:
        if not directory.startswith('--'):
            summarize(directory.rstrip('/'), only_averages, '--save' in sys.argv)
