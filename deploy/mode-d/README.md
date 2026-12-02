# Deployment Mode D (Cloud Control Plane + Tenant VPC Self-Hosted Edge Dispatcher)

Mode D keeps the Control Plane and Agent Harness Runner in the cloud while executing tools inside a customer's private VPC via outbound-only `oac-dispatcher` authenticated by an `oac_edge_*` token.

## Provisioning Flow

1. Mint a tenant-scoped edge token via `POST /v1/edge_dispatchers` (`{"name":"vpc-prod"}`). Save the returned `token` (`oac_edge_...`).
2. Create a `self_hosted` environment via `POST /v1/environments` with `{"name":"vpc-prod","config":{"type":"self_hosted"}}`.
3. Configure `deploy/mode-d/edge-dispatcher.env` from `edge-dispatcher.env.example` and start `oac-dispatcher`.
4. Only sessions targeting that tenant's `group_id` AND a `self_hosted` environment are visible to the edge dispatcher. Revoking the token via `DELETE /v1/edge_dispatchers/{id}` locks it out immediately.
