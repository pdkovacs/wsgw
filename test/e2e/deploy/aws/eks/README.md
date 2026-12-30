# The EKS cluster for the load tests

Apply [../eks-admin](../eks-admin/README.md) first: it sets up the profile `wsgw-eks-test`, the only one used here.

```
aws sso login --profile wsgw-eks-test
task e2e:eks-up       # shows the plan and asks. Takes 15-20 minutes
task e2e:eks-down     # deletes it all, and checks that nothing is left
```

**It costs money until `eks-down`.** In case that's forgotten, the nodes stop 8 hours after the last `eks-up`, or when the rounds are over
(`STOP_AFTER_HOURS=4 task e2e:eks-up` for another time). The cluster itself doesn't stop: it costs much less than the nodes,
but it does cost. `task e2e:eks-extend` restarts the 8 hours, and starts the nodes if they have stopped.

## What it creates

| Node | Zone | Type | vCPUs |
|---|---|---|---|
| `gateway` | a | c7i.large | 2 |
| `app-a`, `app-b`, `app-c` | a, b, c | c7i.xlarge | 4 each |
| `driver` | b | c7i.2xlarge | 8 |
| `monitoring` | c | m7i.large | 2 |

That's 24 vCPUs, which the account's quota for running on-demand standard instances has to allow.

- Pods choose their nodes by the label `wsgw-e2e/role` (`gateway`, `app`, `driver`, `monitoring`), and the zone by
  `topology.kubernetes.io/zone`.
- All but the monitoring node have a taint of the same name and value, which their pods have to tolerate. Everything else, such
  as CoreDNS, runs on the monitoring node.
- The nodes have public addresses, but accept nothing from outside. The cluster's API accepts only the IP address that
  `eks-up` ran from. If yours changes, run it again.

## Images and deploying

The order that costs the least, because the images are there before the cluster is. "Both repos" are this one and
`wsgw-jakarta` next to it:

```
task e2e:eks-repos-up      # once: the image repositories
task e2e:eks-push          # in both repos, after committing
task e2e:eks-up
task e2e:eks-monitoring    # Prometheus and Alloy
task e2e:eks-deploy        # in both repos: deploys the version, switched off
task e2e:eks-on            # in the repo of the version to run: switches the other one off
```

Then `task e2e:eks-rounds -- <label>` in this repo runs the load tests, without needing this machine: see
[test/e2e/rounds](../../../rounds/README.md). They switch the versions on and off themselves, so `eks-on` is only for trying one out.

- **Images** are tagged with the commit, so `eks-push` refuses uncommitted changes, except in `.md` files. `eks-deploy` takes
  the images of the current commit, or of `IMAGE_TAG`.
- **`eks-down` leaves the images.** They cost a few cents a month. `task e2e:eks-repos-down` deletes them.
- **The versions take turns.** They run on the same nodes, which have room for one of them. `eks-deploy` switches its version
  off, so run `eks-on` after it.
- **Several instances of wsgw**: `CLUSTER_MODE=on GATEWAY_INSTANCES=3 task e2e:eks-on`, for Go only. The one gateway node has
  room for one instance, so more of them don't start yet.
- **What differs from minikube** is in `../k8s/common` for both versions: the nodes, the CPU requests, no public services, and
  more memory for the driver. The rest is in `../k8s/go` and in `e2e/deploy/eks` of `wsgw-jakarta`.
- **To reach a service**, e.g. Prometheus:
  `kubectl --context wsgw-eks -n monitoring port-forward service/prometheus-service 9090:80`

## kubectl

`eks-up` adds the context `wsgw-eks`, but doesn't switch to it, so that nothing lands on EKS by accident:

```
kubectl --context wsgw-eks get nodes -L wsgw-e2e/role,topology.kubernetes.io/zone
```

## If something fails

- **`eks-up`**: run it again, it continues where it stopped. If you give up, run `eks-down`.
- **`eks-down`**: run it again. If it can't delete a subnet, a network interface was probably left behind. The profile may
  delete the ones of this cluster.
- **"not authorized"**: the permission set in `../eks-admin/permission-set.tf` lacks something. An administrator has to add it
  and apply.
