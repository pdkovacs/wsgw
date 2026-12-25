# The scripts, for running them as a Job in the EKS cluster: see ../eks/remote.sh
FROM amazon/aws-cli:2.44.8 AS aws
FROM registry.k8s.io/kubectl:v1.36.8 AS kubectl

FROM debian:12-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl python3 && rm -rf /var/lib/apt/lists/*
COPY --from=aws /usr/local/aws-cli /usr/local/aws-cli
COPY --from=kubectl /bin/kubectl /usr/local/bin/kubectl
RUN ln -s /usr/local/aws-cli/v2/current/bin/aws /usr/local/bin/aws
WORKDIR /e2e-rounds
COPY . .
ENV KUBECONFIG=/e2e-rounds/kubeconfig.yaml
CMD ["./job.sh"]
