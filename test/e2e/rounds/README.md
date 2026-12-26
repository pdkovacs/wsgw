# e2e rounds: comparing this gateway with the Java one

Load tests that compare this repo's version (`go`) with [pdkovacs/wsgw-jakarta](https://github.com/pdkovacs/wsgw-jakarta) (`java`): on
minikube or, with `CLUSTER=eks`, on the [EKS cluster](../deploy/aws/eks/README.md). The results are in the Java repo, in
[e2e-p99-vs-go-measurements.md](https://github.com/pdkovacs/wsgw-jakarta/blob/main/docs/drafts/e2e-p99-vs-go-measurements.md).

## What you need

- minikube with the Docker driver and runtime, `kubectl`, `task`, Python 3, and Go for the scripts
  in `minikube/`. They use the Go version of this repo, or of `GO_REPO`.
- Prometheus as the service `prometheus-service` in the namespace `monitoring` (or `PROMETHEUS_URL`), for checking the
  deliveries.
- **A quiet machine**: everything runs on it, and at 256 users its CPU is the limit.

## Comparing the versions

1. Deploy both. Go's traces have to be off (they are by default), because the Java version has none, and they make Go about a
   quarter slower:

   ```
   # in this repo
   task image-all && task k8s-all NAMESPACE=wsgw-e2e E2EAPP_SCALE=1 E2EDRV_SCALE=1 TRACES=off
   # in the Java repo
   task e2e:k8s:gateway && task e2e:k8s:app APP_INSTANCES=1 && task e2e:k8s:driver
   ```

2. `rounds/compare.sh <label>`: the versions take turns, in two blocks of 128 and 256 users, about 50 minutes in all. It puts the
   scales back at the end, and prints the averages.

A difference counts if it shows up in every block, and is larger than the one between blocks.

## On EKS

What this is for, and the plan: [run-e2e-tests-on-eks.md](../../../docs/issues/run-e2e-tests-on-eks.md). Create the cluster and
deploy both versions as in [its README](../deploy/aws/eks/README.md). Then, in this repo:

```
USERS=32 BLOCKS=1 GO_RUNS=2 JAVA_RUNS=2 KEEP_NODES=1 task e2e:eks-rounds -- check
USERS="128 256 512" task e2e:eks-rounds -- <label>
task e2e:eks-rounds-log       # follow it, if you like
task e2e:eks-rounds-fetch     # copies the results to $ROUNDS_DIR/eks, also while it is running
```

`eks-rounds` starts `zone-latency.sh` and `compare.sh` as a Job in the cluster, with the settings of `compare.sh`. Once it
says "Started", this machine isn't needed any more:

- **The results go to S3**, every minute and at the end: the rounds, `log.txt` with the averages, `zone-latency.txt`, and
  `prometheus.tgz` with all of Prometheus's data.
- **At the end, it stops the nodes**, even if a round has failed, but only after everything is uploaded. With `KEEP_NODES=1`,
  they go on. `task e2e:eks-extend` starts them again. Until `eks-down`, the cluster itself costs money.
- **The timer of `eks-up` still counts**: if it stops the nodes earlier, the rounds end there. The Job then uploads what there
  is, without Prometheus's data. For a long series, first run `STOP_AFTER_HOURS=<hours> task e2e:eks-extend`.
- **The scripts are in an image** that `eks-push` builds from the committed code. After changing a script, commit and push again.

To look at Prometheus's data, unpack `prometheus.tgz` in an empty directory, and run this there. Without the last option,
Prometheus deletes what is older than 15 days:

```
docker run --rm --user "$(id -u)" -p 9090:9090 -v "$PWD/$(ls)":/prometheus:z prom/prometheus:v3.17.0 \
  --config.file=/etc/prometheus/prometheus.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=10y
```

The scripts also run from this machine, with `CLUSTER=eks`, for short trials. It has to stay on then, and nothing goes to S3.

What is different on EKS:

- **Three instances of the app and of Envoy**, one per zone, instead of one (`APPS`).
- **Samples every 0.25 s** instead of 1 s, so that the nodes' CPU is known for short runs, too. The sampler's own CPU time is
  part of its pod's: about four times as much as on minikube.
- **`node gw`, `node app`, `node cl`** in the summary show which node was full while pushing. The gateway's has to be, and the
  others not, for a result to be about the gateway. `node` and `node µs/push` are about the gateway's node only.
- **The gateway, the app and the driver log at `info` level**, as in production, and at `debug` level on minikube.
- **Watch the timer** that stops the nodes: `task e2e:eks-extend` restarts it.

## The scripts

They are in three directories, by where they run:

**`rounds/`: the measuring itself.** Runs on this machine, for minikube or EKS, or as a Job in the EKS cluster: the directory is
exactly what the image contains.

| Script | What it does |
|---|---|
| `compare.sh` | Blocks of rounds, the versions in turns |
| `round.sh` | One round: several runs of the version that is running, recorded into a directory of its own |
| `zone-latency.sh` | On EKS: the network's round trip between the nodes |
| `summary.py` | The recorded rounds as a table, or with `--averages` one line per round |
| `job.sh` | What the Job runs: `zone-latency.sh` and `compare.sh`, the uploads to S3, and stopping the nodes |

`cluster.sh`, `pod-sampler.sh`, `kubeconfig.yaml` and `Dockerfile` are parts of these.

**`eks/`: starting the Job from this machine.**

| Script | What it does |
|---|---|
| `remote.sh` | Starts, follows and cancels the Job, and fetches the results. The tasks `eks-rounds*` use it |

`job.yaml`, `rights.yaml` and `node-tools.yaml` are what it deploys.

**`minikube/`: looking inside**, on minikube only.

| Script | What it does |
|---|---|
| `cpu-by-container.sh` | Where the machine's CPU time goes in a run, monitoring included |
| `profile-go.sh` | CPU, blocking and mutex profiles, and execution traces, of the Go gateway and app |
| `with-go-patch.sh` | Runs any of the scripts with a patched Go version, without touching its repo |
| `patches/go-async-logs.patch` | The Go version writes its logs from a background goroutine. For Go commit `26b10c0`; later versions do so themselves |

`changed-go.sh` is a part of these. Each script's settings are in the comment at its top.

## How the numbers come about

- **Pushes per second**: the messages that arrived at the clients, divided by the time from the first to the last. The driver
  counts and times them, and exports that as metrics (`ws_e2e_test_run_*` and `ws_e2e_test_delivery_*`, with the run's id).
  Prometheus is therefore needed, but no particular log level.
- **In the recordings up to section 20 of the measurements**, the pushes were counted in the app's log instead, by the time when the gateway had
  answered. `summary.py` still reads those recordings.
- **Errors**: from the logs of the gateway, the app and the driver, fetched after the round.
- **Pause between runs** (`GAP`): longer than the 60 s after which Go closes idle connections.
- **Clocks**: the deliveries have the time of the driver's node, and the CPU samples that of the node they are taken on. On EKS,
  those clocks have to agree to well within a second. The start of a run has the time of the machine the scripts run on.
- **Keeping them**: `round.sh` saves these metrics in the round's directory (`deliveries.json`), because Prometheus is gone together with the EKS cluster.
- **Warm runs**: the averages leave out Go's first run, and Java's first four at the first user count.
- **CPU time**: `µs/push` is what the app's and the gateway's pods use, from the start of the run until 5 s after the last
  push. `node µs/push` is what the whole machine uses between the first and the last push. It is only a rough guide at 128
  users, because the pushes take less than the second between two samples.
