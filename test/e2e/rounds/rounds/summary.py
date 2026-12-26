"""Per run: deliveries and drain time from the driver's metrics, sockets, CPU time and memory from the pods.

Usage: summary.py [--averages] [--save] <round directory>...
  --averages  one line per round instead, over its warm runs: without the first one, or for Java, if there are 7 runs or
              more, without the first four
  --save      keep what Prometheus has about the runs in the round's directory, for when it no longer has it

"node gw", "node app" and "node cl" are how busy the CPU of the gateway's, the app's (the busiest, if there are several) and the
driver's node is on average between the first and the last push. On minikube, they are all the same machine.
"pushes" are the messages that arrived at the clients, "drain" is the time from the first to the last one, and "still" the share
of it in gaps of 10 ms or more. "missed" are those that should have arrived, but didn't. The driver counts and times them, and
Prometheus has its metrics (PROMETHEUS_URL, or the service in minikube's monitoring namespace). "?" if it doesn't.
Reads the recordings of older rounds, too. There, the pushes come from the app's log, which has the time when the gateway answered,
and "missed" compares them with the deliveries.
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
# Only for old recordings, the drivers have the same value: gaps between two pushes that count as standing still
GAP = 0.010


def lines(path):
    with open(path, errors='replace') as f:
        return f.read().splitlines()


def epoch(s):
    s = re.sub(r'(\.\d{6})\d+', r'\1', s).replace('Z', '+00:00')
    return datetime.datetime.fromisoformat(s).timestamp()


def read_errors(d):
    errors = []
    for path in glob.glob(d + '/errors-*.txt'):
        for l in lines(path):
            m = re.search(r'"(?:time|@timestamp)":"([^"]+)"', l)
            errors.append((epoch(m[1]) if m else 0, l))
    return errors


def read_pushes(d):
    """From the app's log, in old recordings."""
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


# What the driver's metrics are called here. The names are the same in both versions.
METRICS = {
    'ws_e2e_test_client_msg_recipient_counter_total': 'expected',
    'ws_e2e_test_delivery_duration_ms_count': 'delivered',
    'ws_e2e_test_run_first_delivery_timestamp_seconds': 'first',
    'ws_e2e_test_run_last_delivery_timestamp_seconds': 'last',
    'ws_e2e_test_run_stalled_seconds': 'still',
}


def driver_metrics(run_id, start):
    """What the driver measured in the run, by the names above. Empty if unknown."""
    global prometheus_answers
    if not prometheus_answers:
        return {}
    now = datetime.datetime.now().timestamp()
    query = f'last_over_time({{__name__=~"{"|".join(METRICS)}",runId="{run_id}"}}[{int(now - start) + 60}s])'
    try:
        url = prometheus_url() + '/api/v1/query?' + urllib.parse.urlencode({'query': query})
        with urllib.request.urlopen(url, timeout=5) as answer:
            result = json.load(answer)['data']['result']
        return {METRICS[series['metric']['__name__']]: float(series['value'][1]) for series in result}
    except (OSError, subprocess.CalledProcessError) as e:
        prometheus_answers = False  # don't wait for the timeout again for every other run
        print(f'No metrics from Prometheus: {e}', file=sys.stderr)
        return {}


def pushes_in_run(logged, measured):
    """How many pushes there were, the times of the first and the last one, how long it stood still, and how many got lost."""
    delivered = measured.get('delivered')
    if logged:
        still = sum(b - a for a, b in zip(logged, logged[1:]) if b - a >= GAP)
        return len(logged), logged[0], logged[-1], still, None if delivered is None else len(logged) - int(delivered)
    if not {'expected', 'delivered', 'first', 'last', 'still'} <= measured.keys():
        return 0, None, None, 0, None
    return int(delivered), measured['first'], measured['last'], measured['still'], int(measured['expected'] - delivered)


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
    logged_pushes, errors = read_pushes(d)
    errors += read_errors(d)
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
        run_id = re.search(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f-]{22}', r[2] if len(r) > 2 else '')
        measured = {}
        if run_id:
            measured = saved.get(run_id[0]) or driver_metrics(run_id[0], start)
            if isinstance(measured, int):  # old recordings only have the deliveries
                measured = {'delivered': measured}
        if save and measured:
            saved[run_id[0]] = measured
        logged = [x for x in logged_pushes if start <= x < next_start]
        pushes, first, last, still, missed = pushes_in_run(logged, measured)
        drain = last - first if pushes > 1 else 0
        # The Java driver answers before the run is over, so the last push can come after the answer
        active_until = max(end, last or end) + CPU_TAIL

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
        node = node_cpu(gateway, first, last) if pushes > 1 and gateway and len(gateway[0]) > 9 else None

        def node_share(pod):
            shares = [node_busy_between(one, first, last) for one in samples[pod]] if pushes > 1 else []
            shares = [share for share in shares if share is not None]
            return f'{100 * max(shares):.0f}%' if shares else '-'

        rows.append((
            i + 1, datetime.datetime.fromtimestamp(start).strftime('%H:%M:%S'), f'{end - start:.1f}', pushes,
            f'{drain:.2f}', round(pushes / drain) if drain else '-', f'{100 * still / drain:.0f}%' if drain else '-',
            sum(start <= e[0] < next_start for e in errors), peak('app'), peak('gateway'),
            int(grew('app', 2)), int(grew('app', 3)), int(grew('gateway', 4)), int(grew('app', 5)),
            f'{cpu("app"):.1f}', f'{cpu("gateway"):.1f}', f'{cpu("client"):.1f}',
            round(1e6 * total_cpu / pushes) if pushes else '-', memory('app'), memory('gateway'),
            f'{100 * max(node_busy, default=0):.0f}%',
            round(1e6 * node / pushes) if node is not None else '-',
            '?' if missed is None else missed,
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
