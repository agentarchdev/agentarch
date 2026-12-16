# Archived illustrative chart files

`Chart.yaml.example` and `values-local.yaml.example` in this directory were the
root-level illustrative umbrella chart and local values design. They are kept
for design history only and are **not installable charts**:

- They were moved out of the repository root so `helm install` cannot target
  them by accident.
- The single runnable chart and install interface is [`deploy/`](../../../deploy/README.md),
  published as an OCI artifact from `.github/workflows/publish-chart.yml`.
- The runnable local development profile is
  [`deploy/values-local.yaml`](../../../deploy/values-local.yaml); the
  production example is
  [`deploy/values-production.example.yaml`](../../../deploy/values-production.example.yaml).

Do not copy these archived files into an install path or treat their
dependencies, names or values as the current contract. See
[`deploy/README.md`](../../../deploy/README.md) for the current values reference,
Secret contract and production install instructions.
