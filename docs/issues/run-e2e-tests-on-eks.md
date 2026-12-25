# Run the e2e load tests on EKS

"Both repos" are this one (Go) and [wsgw-jakarta](https://github.com/pdkovacs/wsgw-jakarta) (Java), next to it. "Section 20" is
the one in the Java repo's
[measurements](https://github.com/pdkovacs/wsgw-jakarta/blob/main/docs/drafts/e2e-p99-vs-go-measurements.md).

**Goal:** find how much one gateway takes, for Go and Java, in a setup like a typical production one. On the laptop,
everything shares 16 cores, and the CPU is full at 256 users.

## Decided
- Both versions, Go and Java.
- At most 100-200 USD for these tests.
- A restricted AWS profile, not the administrator's.
- One gateway instance. Several are a separate step, see the end.
- **No optimization that a typical production setup wouldn't have.** So traffic crosses zones as it would there, but it
  doesn't leave the region.

## 1. The admin setup (Terraform, `test/e2e/deploy/aws/eks-admin`)
- Written, not applied yet. Its README has the steps. An administrator applies it once.
- It creates the permission set `WsgwEksTest`, a budget alert, and the IAM roles of the cluster, the nodes and the Job that runs
  the rounds.
- The restricted profile can't write IAM, and in EC2 it can only change what has the tag `Project=wsgw-e2e-eks`.

## 2. The cluster (Terraform, `test/e2e/deploy/aws/eks`)
- Written, not run yet. Its README has the details.
- A root module of its own: `aws-deploy` applies all of `aws/tf`, Cognito included, and its AWS provider (`~> 4.0`) is old.
- The restricted profile creates it. It keeps its state in the existing S3 bucket, under `wsgw/e2etest/eks/`.
- Pod Identity gives the Job of section 5 its AWS role. Other pods get none.
- Region `eu-west-1`, three zones. Node groups, x86, not burstable (no `t3`):

  | Node group | Nodes | Zones |
  |---|---|---|
  | Gateway: 2 vCPU, so that it fills up first | 1 | a |
  | App, Envoy, Valkey: 4 vCPU | 3 | one each in a, b, c |
  | Driver: 8 vCPU | 1 | b |
  | Monitoring: 2 vCPU | 1 | c |

- One node group per node, so that each node's zone is certain. All but the monitoring node have a taint, so that no other
  pods run there: the manifests need tolerations for it.
- No NAT gateway: the nodes have public addresses, but accept nothing from the internet. The cluster's API accepts only your
  IP address.
- Tasks `eks-up`, `eks-down`, `eks-extend` and `eks-check`. The tag is on everything.
- `eks-up` also schedules the nodes to scale to zero after 8 hours, in case `eks-down` is forgotten. The budget alert can
  come hours too late for that.

## 3. Zones, and how close this is to production
- **Three app instances, one per zone.** Production would spread them to survive the loss of a zone. The one gateway is in a
  single zone, so about two thirds of its traffic with the app crosses zones.
- **Envoy stands in for the load balancer** in front of the app. A load balancer has a node in each zone, so Envoy gets an
  instance in each, too.
- **The placement is fixed**, and the same for Go and Java. Left to the scheduler, it could differ from run to run, and the
  difference would look like one between the versions.
- Before the rounds, measure the round trip within a zone and between zones, and record it with the results.
- AWS charges for traffic between zones by the GB. That should be cents here.

What still differs from a typical production setup, to be stated with the results:
- Clients connect to the gateway directly, without a load balancer or TLS, and from inside the region.
- The gateway has a node to itself, so that its limit can be measured.
- The logs are at debug level, because the scripts count the pushes in them.
- No NAT gateway. That doesn't affect the measured traffic, which stays inside the cluster's network.

## 4. Images and manifests (both repos)
- Written, not used on AWS yet. The steps are in the README of section 2.
- ECR repositories `wsgw-e2e/*`, and tasks that push the seven images, tagged with the git commit. They have a Terraform module
  of their own (`test/e2e/deploy/aws/ecr`), so that the images can be there before the cluster is, and survive it.
- Kustomize overlays for EKS; the minikube manifests stay as they are. They change:
  - the image names, and `imagePullPolicy: Never`
  - **`LoadBalancer` to `ClusterIP`**: on EKS, the services could get public addresses, and the test passwords are in the repo
  - which node group and zone each pod runs in, and CPU requests. Both repos use the same file for these.
  - 8 GiB of memory for the driver, so that it doesn't limit the runs
- Each version is deployed switched off, and `eks-on` switches between them, as they share the nodes.
- The deploy tasks for minikube have an explicit `KUBE_CONTEXT` (`minikube` by default), so that nothing lands in the wrong cluster.
- Monitoring: Alloy and Prometheus only, traces off. Loki would add load, and the rounds don't need it.

## 5. The round scripts (`test/e2e/rounds`)
- Written, not used on AWS yet. Their README has the details.
- `CLUSTER=eks` instead of `minikube`, which stays the default.
- On EKS, a small pod on each node filters the pushes out of the app's log files there. `minikube ssh` and `docker logs` don't
  exist on EKS. The kubelet's log size limit is raised in section 2, or lines would get lost.
- The runs are started and Prometheus is queried through `kubectl port-forward`.
- The summary shows how busy the gateway's, the app's and the driver's node are during the pushes, to show that the gateway was
  the limit. The CPU is sampled every 0.25 s on EKS: a run at 128 users lasts about half a second.
- `zone-latency.sh` measures the round trip between the nodes.
- **The rounds run as a Job in the cluster** (`task e2e:eks-rounds`), so the laptop can be off meanwhile:
  - It runs on the monitoring node, and starts with `zone-latency.sh`.
  - It uploads to S3 (`wsgw/e2etest/results/`, in the bucket with the Terraform states) at the start, every minute, and at the
    end. At the end, it adds a snapshot of Prometheus's data.
  - When everything is uploaded, it stops the nodes. `eks-down` still has to be run by hand.

## 6. Measure
- Check first: a short run at 32 users per version, no missing messages, and the same numbers on minikube as before.
- Then raise the users: 32, 64, 128, 256, 512.
  - From the CPU time per push in section 20, 2 vCPUs would take at most about 25,000 pushes per second in Go, and 18,000 in
    Java. The laptop was already at or above that at 128 users, so the gateway should be full early.
  - The pushes grow with the square of the users: about 12,000 at 128, and 196,000 at 512. Above the limit, more users mostly
    make the run longer, which gives steadier numbers.
- If the app or the driver fills up first, enlarge that one.
- At the levels that matter: Go and Java in turns, two blocks, as in section 20. Results go into a new section. They can't be
  compared directly with section 20, which had one app instance.
- Fetch the results with `eks-rounds-fetch`. Run `eks-down`, then check that no nodes, disks or load balancers are left.

## Time and cost
- Creating the cluster takes 15-20 minutes, and each comparison about 50.
- My guess is 1-2 USD per hour while it runs. I'll work it out from current prices before creating anything.
- The account's vCPU quota has to allow 24.

## Later: several gateways
Not possible with the current code: a push can reach a gateway that doesn't have the connection. That one answers 410, and
the app then discards a live connection. Two ways to solve it:

- **Route by connection id** (preferred): the gateway puts its own name into the id, and Envoy sends the push to that gateway.
  A small change in both versions, without a lookup or an extra hop between gateways.
- **Bring back Go's cluster mode** (tag `CLUSTER_MODE_v1.0.0`, removed in `b418089`): it looks up the connection's gateway in
  Valkey, and forwards the push. It predates the congestion control, and Java never had it.

The Go README rules out several gateways, so this would change direction. Measuring one gateway comes first in any case.
