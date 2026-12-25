# Organization compute (experimental)

Set `CODER_EXPERIMENTS=fork-compute` on Coder and restart it.
The flag gates the API, Terraform discovery and **Organization settings > Compute**.
Configure the external services before adding profiles:

- [Git on OpenStorage v0.20.0](git/README.md) needs a separate deployment and signing key for each organization.
- [Private sites and server apps](apps/README.md) need an operator with conditional deployment, a private origin and a gateway on another domain. Server apps also need a trusted builder and private registry.
- Terraform modules need dedicated TLS hostnames, a shared private directory and an isolated external provisioner. See below.

Coder does not install, upgrade or delete external software or data.
Back up each target and the Coder database separately. A registry backup must include its manifest and archives together.

## Connect and delegate

Administrators can do this in **Organization settings > Compute**: approve a profile, connect a resource, grant access, revoke it, and disconnect or reconnect a resource.
Creating Git repositories, uploading and publishing modules, and task grants need the API.

For the API, use a Coder session over HTTPS. The paths below are relative to `/api/v2/organizations/{organization}/compute`.
Management requires current membership and organization update permission.
Execution requires an unrestricted session or API token (`coder:all` and `*:*`), including for isolated runners. A binding does not extend a restricted token.
A concurrent catalog edit returns `409`. Reload inventory before retrying.

1. `POST /profiles` approves a new version. For example:

   ```json
   {
     "name": "internal",
     "version": 1,
     "type": "terraform-modules/v1",
     "operator": "platform",
     "limits": "100 MiB",
     "settings": {"host": "modules.example.org", "policy": "private", "quota_bytes": 104857600}
   }
   ```

   `limits` is a display label. Enforced limits belong in adapter settings or at the operator.
   Do not submit credentials or private keys. Name, operator, limits and binding scope are visible in inventory.
2. `POST /instances` with `{"name":"modules","profile":"internal","version":1,"settings":{}}` returns an `id`.
   The organization owns the instance. It does not follow the creator or any workspace.
3. `POST /bindings` creates a single operation grant. Replace both UUIDs and set a future RFC3339 expiry:

   ```json
   {
     "instance_id": "00000000-0000-4000-8000-000000000001",
     "consumer": "00000000-0000-4000-8000-000000000002",
     "operation": "module.read",
     "scope": "ops/network/aws@1.2.0",
     "expires_at": "2027-01-02T15:04:05Z"
   }
   ```

   Use a dedicated organization service account for a workload. For a task, use a new isolated runner and a dedicated service-account API token for that execution only.
   Service accounts require a Premium license. Task grants accept only a service account.
   Include `task_id` (active chat UUID) and `runner_key_id` (public token ID) in the administrator's binding request.
   Coder resolves the task owner, its current runner and the user message that started the turn. A different token or a completed or restarted turn cannot renew access.
   A user message delivered while the turn runs also ends the grant. Create a new one for the rest of the turn.
   Keep the token in the runner, never in a shared workspace. Destroy it after the turn. A binding without these fields is an identity grant, not proof of task isolation.
4. `GET` the base path to list authorized instances and operations. Workspace entries come from the existing workspace query.
   `limit` controls workspace page size (default and maximum 50). Advance `offset` by the page size until you reach `workspace_count`. Only the first page includes external instances.
   `POST /probes/{id}` refreshes health. Observations older than five minutes are unknown. Missing usage or cost is unreported, not zero.
   Administrators also see whether each binding is `active`, `expired`, `membership_changed` or `turn_ended`.
   A binding works only while its consumer has the roles held when it was created. A role change pauses it, and restoring the same roles resumes it. A consumer who was removed and added again needs a new binding. Delete a binding to end it for good.
   `DELETE /bindings/{id}` stops renewal. Short-lived credentials already issued may remain valid until expiry.

## Terraform registry

Point dedicated TLS virtual hosts at Coder and preserve the Host header.
Set `CODER_COMPUTE_MODULE_HOSTS` to their comma-separated lowercase names and `CODER_COMPUTE_MODULE_DIR` to an absolute private directory on all Coder replicas.
Use a filesystem supporting advisory locks and atomic rename. Do not serve this directory over HTTP.

For private content, use the profile above. Upload a ZIP of at most 16 MiB to `POST /manage/{id}/upload/ops/network/aws@1.2.0`.
Download it via `POST /manage/{id}/review/ops/network/aws@1.2.0`, check its contents and compare its SHA-256 against `X-Module-SHA256`.
Send `{"sha256":"<reviewed digest>"}` to `POST /manage/{id}/publish/ops/network/aws@1.2.0`.
Only published bytes are available. A miss never contacts another registry.

For pull-through, use a separate profile and hostname. Example `settings`:

```json
{
  "host": "cache.example.org",
  "policy": "pull-through",
  "quota_bytes": 104857600,
  "retention_days": 30,
  "upstreams": [{"registry":"upstream.example.org","namespaces":["ops"],"download_origins":["https://archives.example.org"]}]
}
```

The upstream must serve Terraform's `/v1/modules/` protocol and `X-Terraform-Get` HTTPS ZIP URLs without redirects.
The first exact-version request resolves and caches the content. A new profile version starts with a separate store.
A previously recorded digest cannot change after eviction. No cache content becomes private approval.

Use `POST /manage/{id}/render/ops/network/aws@1.2.0` for an HCL example.
For an existing version, `GET /templates/{versionUUID}/modules?host=modules.example.org` suggests new sources from import metadata. It neither redirects traffic nor changes that version.
Nested, dynamic and non-registry sources are unsupported. Provider installation and state remain separate.

### External provisioner (pool-only access)

Use a dedicated `provisionerd start --key` for the same organization. Set these environment variables on that process only:

- `CODER_COMPUTE_MODULE_HOST`: selected registry hostname.
- `CODER_COMPUTE_MODULE_ORGANIZATION_ID` and `CODER_COMPUTE_MODULE_BINDING_ID`: organization and `module.read` grant UUIDs.
- `CODER_COMPUTE_MODULE_TOKEN_FILE`: absolute path to the mounted consumer's raw Coder token, readable only by the trusted pool.
- `CODER_COMPUTE_MODULE_TEMPLATE_IDS`: comma-separated approved template UUIDs.
- `CODER_COMPUTE_MODULE_IMPORT_SHA256`: optional comma-separated SHA-256 values of reviewed template source tar archives for first imports with a version ID but no template ID. Add the assigned template ID before building workspaces.

Route only reviewed templates to this pool using provisioner tags. A credential covers one exact address and version.
All authors with access to admitted templates must be trusted with the pool credential. This is not per-job isolation.
At the network boundary deny direct registry, archive and arbitrary code egress. Allow only the selected host and required Coder, provider and infrastructure endpoints. Isolate the credential mount from unrelated jobs.
The pool ignores per-version module archives and fetches from the selected registry before provider initialization. Use fresh imports when switching policy and disable the previous pool.

## Disconnect or hand over

`DELETE /instances/{id}` freezes access and removes its bindings. It does not stop external billing or purge data.
Freeze writes at the old target, invalidate credentials, back up, copy data and compare refs or versions.
Confirm the replacement endpoint and trust roots, approve a higher version of the same profile, then `POST /instances` with the original `id` and `name` and new version and settings.
Reissue bindings only after verification. Keep the old target recoverable until a restore drill succeeds. Retire or purge only through the operator's separately authorized process.
