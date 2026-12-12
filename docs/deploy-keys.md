# Give a laptop or CI runner its own deploy key

Use one named key per runner or laptop. The key can operate **one app**, including deploying code, executing commands, and changing that app's secrets and services. It cannot list all apps, deploy another app, grant keys, or administer the host. This is access for trusted app operators and code, not a sandbox for untrusted tenants. **A deploy key can select [host networking](ports.md#host-networking) for its app.** That container can access host-loopback network services. There is no distinct approval for this setting.

## Grant access (administrator)

Have the runner generate a dedicated SSH key (e.g. `ssh-keygen -t ed25519 -f ~/.ssh/vamos-ledger`) and give you **only the `.pub` file**. Keep the private key on the runner or in its CI secret store. Use your existing root or passwordless-sudo server registration and matching Vamos bundle. On an older installation, upgrade the CLI first, then schedule `vamos server upgrade --yes prod` as [host maintenance](host-lifecycle.md#caddy-ingress): it restarts the agent and can interrupt public traffic. Run key administration when the host is idle:

```sh
vamos server principal grant --server prod --app ledger --key ./vamos-ledger.pub --yes ledger-ci
vamos server principal list --server prod
```

`ledger-ci` is a key name, not an SSH username. `ledger` is the exact app name in `vamos.yaml` (not a wildcard). `list` shows the name, app, and SHA-256 fingerprint; add `--json` for automation. It lists only keys managed by these commands (up to 256 per server). The original bootstrap key and manually configured principals are not replaced or listed.

## Connect and deploy (runner)

Provision the server's **independently verified SSH host key** in `known_hosts` and select the dedicated identity explicitly in `~/.ssh/config`:

```sshconfig
Host ledger-prod
    HostName server.example.com
    User vamos
    IdentityFile ~/.ssh/vamos-ledger
    IdentitiesOnly yes
```

From the checkout, with a compatible `vamos` CLI installed:

```sh
vamos server connect --bridge --domain apps.example.com prod ledger-prod
vamos status --server prod --app ledger
# Existing service: check its identity, then bind this checkout before deploying.
vamos service bind web --server prod -f vamos.yaml
vamos deploy --service web --server prod -f vamos.yaml
```

For a new app, skip status and binding and deploy from its manifest. Bind each existing service you intend to update; [service bindings](services.md#explicit-identity-bindings) are local to the checkout. Don't copy the administrator's `.vamos/` directory or private key. `connect --bridge` checks the installed identity and protocol via the bridge and writes only the local server registry. It does not enroll a key, invoke sudo, or bootstrap the host. Use `status --app ledger` rather than `apps` with a scoped key. If a deploy is denied for another app, verify the manifest's app name and the SSH alias/key with the administrator. That refused request did not start a deployment; do not resume it.

## Rotate or revoke (administrator)

For rotation, grant the replacement key **under a new name** and test it from the runner before revoking the old key:

```sh
vamos server principal revoke --server prod --yes ledger-ci
vamos server principal list --server prod
```

Revocation stops new requests; it does not cancel previously admitted operations, disconnect an active console, or undo changes the key already made. Other keys, including the bootstrap operator's, continue to work. If a response is lost, inspect `list` and repeat the same intended action before issuing a different grant.

## Deploy from GitHub Actions

The reusable workflow [`.github/workflows/deploy-app.yml`](../.github/workflows/deploy-app.yml) deploys one app from a CI runner using a scoped deploy key. It installs a pinned release CLI (checksum-verified), writes the runner SSH identity and known hosts, registers the server with `server connect --bridge`, binds each service already deployed for the app (fresh checkouts have no identity bindings), runs `vamos deploy`, and prints status as evidence. Builds run remotely on the host; the runner needs no Docker or registry access.

### One-time setup (administrator)

1. Generate a dedicated keypair for the app and keep the private key only for secret storage:

   ```sh
   ssh-keygen -t ed25519 -N '' -C 'vamos-ci:<app>@github-actions' -f ~/vamos-<app>-ci
   ```

2. Grant the public key as a single-app principal (see above):

   ```sh
   vamos server principal grant --server prod --app <app> --key ~/vamos-<app>-ci.pub --yes <app>-ci
   ```

3. Store two repository secrets in the app repository:
   - `VAMOS_SSH_KEY`: the private key file contents.
   - `VAMOS_KNOWN_HOSTS`: the independently verified `known_hosts` line(s) for the server. Generate them for the actual port — a non-standard port requires the bracketed form, e.g. `ssh-keyscan -p 1022 <host>`. Verify the fingerprints out of band; do not trust a keyscan fetched from the runner network.

### Call the workflow

Pin the workflow by release tag (or commit SHA) and pass the server identity. `version` pins the installed CLI; bump it together with the workflow ref when cutting a release:

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency:
  group: deploy-${{ github.ref }}
  cancel-in-progress: false
permissions:
  contents: read
jobs:
  deploy:
    uses: nchapman/vamos/.github/workflows/deploy-app.yml@v0.11.0
    with:
      server: prod
      ssh-host: server.example.com
      ssh-port: '22'
      manifest: vamos.yaml          # optional; default
      base-domain: apps.example.com # optional; omit to verify the host's own
      version: v0.11.0
    secrets:
      VAMOS_SSH_KEY: ${{ secrets.VAMOS_SSH_KEY }}
      VAMOS_KNOWN_HOSTS: ${{ secrets.VAMOS_KNOWN_HOSTS }}
```

Gate deployment on your test suite by calling it as a required job (`uses: ./.github/workflows/ci.yml` with a `workflow_call` trigger, then `needs:`), or merge the check into the same workflow.

### Operating notes

- **App runtime secrets stay staged server-side.** CI re-applies the pinned versions on every deploy and never needs the values. Rotating a secret remains an explicit local or scheduled operation: `vamos secrets stage --stdin NAME`, then deploy.
- **New services need no prior binding.** A genuinely new service is created by the first deploy; later runs bind it like any other existing service.
- **Protected or `update: manual` services are not refreshed by an ordinary whole-app deploy.** Use the scoped preview/approval flow from the owner's machine; a CI deploy of the rest of the app still proceeds.
- **Rerun safety depends on where a failure lands.** Failures before host admission leave no incomplete operation, and rerunning the workflow is safe: invalid inputs, preflight refusals, and connection failures the CLI reports as `request not submitted` (an SSH reset during connect — hosts under scanner traffic can drop bursts at sshd's `MaxStartups` limit; raising it stops the random drops). A failure admitted host-side (including a failed build that started, or a deploy whose outcome is unknown) leaves an incomplete operation that the next deploy refuses until you reconcile it: inspect with `vamos status --server NAME --app APP`, then `resume` or deploy with `--supersede OPERATION_ID` from a machine with operator access. The workflow's diagnostics step prints the phase, operation ID and those exact recovery commands whenever this happens. A failed run has not changed the effective release unless its deploy completed; for public services the old container keeps serving while the candidate is checked. `workflow_dispatch` deploys the selected branch, so normally dispatch `main`.
- **One CI deployer per app.** Several checkouts may deploy the same app, but concurrent CI runs from different repositories collide on the host's per-app queue; the loser can land on the incomplete-operation fence and need manual reconciliation.
- **Green status is evidence about the last operation**, not a health guarantee; the app can fail afterwards independently.
- **Host key rotation breaks CI by design.** The runner pins `VAMOS_KNOWN_HOSTS` and connects with `StrictHostKeyChecking=yes`; after rotating the host's SSH key, update the secret or deploys fail closed. Store private keys with Unix line endings; CRLF corrupts them.
- **Host administration stays out of CI.** The scoped key cannot list other apps, grant keys or administer the host; `server upgrade`, firewall and teardown remain root tasks.
- If the SSH connection to the host is flaky, a deploy may report an unknown outcome. Inspect `vamos status --server NAME --app APP` before rerunning; a queued or active operation is reconciled by the host, not by a second runner.
