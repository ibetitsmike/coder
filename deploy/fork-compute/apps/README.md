# Private apps on an operator platform

Use this adapter only with the private staging and conditional promotion protocol below.
An object bucket, public origin, or unconditional switch is not sufficient.
Coder neither builds images nor runs application code.

## Configure a target

Set `CODER_COMPUTE_APPS_CONFIG` on Coder to a protected JSON file.
Use one entry per site, a unique slug, and separate credentials per site and purpose.
Use HTTPS origins without paths or trailing slashes.
Use a different registrable domain for apps than for Coder.

```json
[
  {
    "organization_id": "4c1f8663-6f33-46dc-966c-939f1dec7d72",
    "site": "handbook",
    "type": "static-site/v1",
    "operator": "https://deploy.internal.example.org",
    "token": "<site-scoped deploy token>",
    "coder": "https://coder.example.com",
    "gateway": "https://handbook.example.org",
    "gateway_token": "<random secret of at least 32 bytes>"
  }
]
```

Create a profile of the same type with settings `{"site":"handbook"}`.
Use `{}` for instance settings and `handbook` for binding scope.
Pin the operator and gateway to this organization and instance ID before use.
Never recycle a slug for a different app or repoint a live target to change trust.
Freeze writes, migrate and verify data, rotate credentials, restart Coder and the gateway, and reauthorize grants before resuming.

For `server-app/v1`, add these fields to the site entry:

```json
{
  "builder": "https://builder.internal.example.org",
  "builder_token": "<build-only token>",
  "builder_key": "<base64 Ed25519 public key>",
  "repository": "ops/internal-app",
  "runtime": {
    "image": "registry.internal.example.org/ops/internal-app",
    "identity": "internal-app",
    "bindings": ["dad49cd7-410f-4dfd-9231-ea5f75bffc0f"],
    "secret_refs": ["vault:ops/internal-app"],
    "log_sink": "ops/application-logs"
  }
}
```

The external platform must enforce workload identity and live authorization for each dependency binding.
Only the runtime resolves secrets. Configure private pulls, logs and probes there.
Bill usage to the organization until retirement, not to a workspace or publisher.

## Deploy and roll back

POST to `/api/v2/organizations/{org}/compute/execute/{binding}/publish` with `app.publish`.
The JSON request includes `expected_generation` (initially `0`) and either a base64 `bundle` in the platform's static bundle format or a 40-character lowercase OpenStorage `commit`.
The JSON body limit is 16 MiB. Do not include secrets.
Use `app.rollback` and `/rollback` with `expected_generation` and a previous `revision` instead.
Admins can POST to `/api/v2/organizations/{org}/compute/manage/{instance}/status` to read the current generation and revision.
On an ambiguous failure read status before retrying, since the operator may already have switched.

The trusted builder accepts `POST /v1/build` with the build token as bearer and this JSON shape in the specified field order:

```json
{"organization_id":"...","instance_id":"...","site":"...","repository":"...","commit":"...","image":"..."}
```

Fetch the pinned OpenStorage commit, build in isolation, sign the OCI image and push it to the private repository.
Return HTTP 200 with `digest` (`sha256:` plus 64 lowercase hex characters) and `signature` (base64 Ed25519 signature over the exact request body, one LF and the digest, no trailing LF).
This attestation binds the build to the site and source. The platform must also verify the OCI signature before running the image.

The deploy API accepts bearer-authenticated JSON POST requests under `/v1/sites/{site}/{organization_id}/{instance_id}/`.
Reject mismatched identities and credentials. Never redirect.
Return HTTP 200 with only the fields below on success, otherwise a non-success status.

1. `stage`: Store `revision` immutably and idempotently, without serving it.
   For static sites verify the SHA-256 revision against decoded `bundle` bytes and safely unpack in isolation.
   For servers verify `build`, `signature` and `runtime` against policy and stage `runtime.image` by `revision` digest only.
   Return `revision` and `private: true`.
2. `probe`: Test the supplied `revision` privately. Return `revision`, `private` and `healthy`.
3. `promote`: Accept `revision`, `expected_generation` and `rollback`.
   Atomically verify health and generation and switch the stable private origin, incrementing generation by one.
   For rollback allow only retained previously healthy deployments of this app.
   On conflict return 409 without switching. Preserve the previous live revision on failed deployment.
4. `status`: Accept `{}`. Like `promote`, return the current `revision`, `generation`, `healthy`, `private` and optional integer `usage` (bytes) and `cost` (millionths of a US dollar).
   Omit either metric if the operator cannot report it.

## Run the gateway separately

Build `go build -o app-gateway ./deploy/fork-compute/apps` from the same pinned checkout as Coder.
Set `APP_GATEWAY_CONFIG` to a protected JSON file containing only `organization_id`, `instance_id`, `coder`, `gateway`, `gateway_token` and `private_origin` (the stable HTTPS origin).
Keep the deployment and builder credentials off the gateway.
Run the binary behind a TLS terminator on the same host forwarding to `127.0.0.1:8090` with the original Host header.
Only the gateway may reach the private origin. Disable caching and redact query strings, credentials and request bodies from logs.

Browser viewing requires an identity grant, without `task_id` or `runner_key_id`.
Give each viewer an `app.view` binding for their user UUID and the link `https://handbook.example.org/_coder/login/{binding}`.
The binding ID identifies the grant but does not authorize access.
The browser signs in on Coder. The gateway exchanges a single-use code within one minute, then checks the viewer's authorization on every request.
Sessions expire after 15 minutes. Reopen the link to log in again.
Codes and sessions are in memory: use a single Coder replica or route login and gateway requests to the same replica. Restarting it invalidates sessions.
This gateway supports HTTP apps without origin cookies, service workers or protocol upgrades.
