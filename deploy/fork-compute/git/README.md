# Connect an organization to OpenStorage

Use one [OpenStorage v0.20.0](https://github.com/coder/openstorage/tree/v0.20.0)
deployment and ES256 key pair per Coder organization. This adapter requires the
compute feature to be enabled. It does not install, upgrade or remove OpenStorage.

## Configure the operator and Coder

1. Use `openstorage keygen --out /secure/team` to generate a new pair outside
   the checkout, or use an existing PKCS#8 P-256 key. Give **only Coder** read
   access to `team.pem`. Configure OpenStorage with `team.pub.pem` and an
   `OPENSTORAGE_ORG` issuer such as `team`.
2. Serve the API and Git smart HTTP on the same HTTPS origin with no redirects.
   Both Coder and your runners must trust the certificate. For a single-node
   trial, the adjacent `compose.yaml` serves organization-owned Git repositories
   without GitHub. The digest pins the exact server build. The trial binds a
   loopback port for your HTTPS reverse proxy. It requires registry access. Set these values
   in the operator's shell, not on runners:

   ```sh
   export OPENSTORAGE_ORG=team
   export OPENSTORAGE_BASE_URL=https://git.example.org
   export OPENSTORAGE_PORT=8085
   export OPENSTORAGE_PUBLIC_KEY=/srv/team/team.pub.pem
   export OPENSTORAGE_DATA=/srv/team/data
   docker compose -f deploy/fork-compute/git/compose.yaml -p team-git up -d
   ```

   Copy the public key and create the persistent data directory first. The
   container's `openstorage` user needs read access to the public key and write
   access to the directory. Back up that directory before changes. For multiple
   replicas, follow the [PostgreSQL and object storage guide](https://github.com/coder/openstorage/blob/v0.20.0/docs/how-to/deploy-production.md).
3. Set `CODER_FORK_GIT_DEPLOYMENTS` on Coder to a JSON array like this and
   restart Coder. Replace the UUID with your organization ID. Use a lowercase
   HTTPS origin without a path, trailing slash or explicit default port.
   A malformed deployment or duplicate organization, origin or signing key
   disables the Git adapter for all organizations.

   ```json
   [{"organization_id":"e4aa29ea-3774-42e1-8ef7-8fcd53331c1f","endpoint":"https://git.example.org","issuer":"team","key_file":"/secure/team.pem"}]
   ```

4. As an organization administrator, set the `git/v1` profile's `settings` to
   `{"endpoint":"https://git.example.org"}`. Use the following instance
   `settings` to authorize a repository and allow a single push branch:

   ```json
   {"repositories":[{"name":"sample","push_branches":["tasks/a"]}]}
   ```

5. Create the repository with an authenticated `POST` to
   `/api/v2/organizations/{org}/compute/manage/{instanceUUID}` and body
   `{"repository":"sample"}`. The response contains the remote URL, not a
   credential. No upstream, GitHub account or sync is required.
6. Grant `push` with scope `sample@tasks/a` to the writer and `clone` with
   scope `sample` to a separate reader. Set an expiry for both bindings.
   Only explicitly listed branches can receive pushes. The signed token
   prohibits force pushes and denies every other ref, including tags.

## Use the credential helper in a trusted runner

Build `go build -o fork-git-credential ./cmd/fork-git-credential` from the repo
root and install the executable at `/opt/bin/fork-git-credential` in each
isolated runner. Inject `CODER_URL` (the Coder HTTPS origin),
`CODER_FORK_GIT_ORGANIZATION` (organization UUID), `CODER_FORK_GIT_BINDING`
(binding UUID) and `CODER_SESSION_TOKEN` (the dedicated consumer's session)
through your runner's secret manager. Never use an admin session, expose the
session to untrusted code or run this in a shared workspace shell. A session
authenticates its user, not a task ID. Use a distinct identity per runner.

Run the following function with a clean Git configuration in each runner:

```sh
bound_git() {
  GIT_TERMINAL_PROMPT=0 git -c credential.helper= \
    -c credential.helper=/opt/bin/fork-git-credential \
    -c credential.useHttpPath=true -c http.followRedirects=false "$@"
}
```

In the writer's repository, run
`bound_git push https://git.example.org/sample.git HEAD:refs/heads/tasks/a`.
In the reader, run
`bound_git clone -b tasks/a https://git.example.org/sample.git`.
Compare `git rev-parse HEAD` in both repositories. The reader cannot push.
Revocation prevents renewal. Existing OpenStorage tokens remain valid for up to
60 seconds, capped by binding expiry. The helper does not cache credentials.
