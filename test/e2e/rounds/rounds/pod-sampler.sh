# Runs inside a pod, with the seconds between the samples as its argument. First line: "pid <this process>", for stopping it.
# Then one line per sample:
#   1 time, 2 sockets in TIME_WAIT, 3 connections opened, 4 failed connection attempts,
#   5 listen-queue overflows, 6 retried connection attempts,
#   7 CPU time the container has used (µs), 8 its memory without the page cache (bytes),
#   9 CPU time in use on the whole node, 10 CPU time in all (ticks)
echo "pid $$"
while :; do
  awk -v time="$(date +%s.%N)" '
    /^TCP:/            { time_wait = $7 }
    /^Tcp: [0-9]/      { opened = $6; failed = $8 }
    /^TcpExt: [A-Z]/   { for (i = 2; i <= NF; i++) column[$i] = i }
    /^TcpExt: [0-9]/   { overflows = $column["ListenOverflows"]; retries = $column["TCPSynRetrans"] }
    $1 == "usage_usec" { cpu = $2 }
    $1 == "anon"       { memory = $2 }
    $1 == "cpu"        { for (i = 2; i <= 9; i++) all += $i; busy = all - $5 - $6 }
    END                { printf "%s %d %d %d %d %d %.0f %.0f %.0f %.0f\n",
                           time, time_wait, opened, failed, overflows, retries, cpu, memory, busy, all }
  ' /proc/net/sockstat /proc/net/snmp /proc/net/netstat /sys/fs/cgroup/cpu.stat /sys/fs/cgroup/memory.stat /proc/stat
  sleep "${1:-1}"
done
