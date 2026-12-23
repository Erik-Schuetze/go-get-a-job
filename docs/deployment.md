# Deploying to Kubernetes

All manifests in `deploy/` are plain YAML (no Kustomize/Helm) and were
validated with `kubectl apply --dry-run=server` against a real cluster.
They assume a `longhorn` StorageClass is available (used for the SQLite
and ntfy PVCs - block storage, not a network filesystem, since SQLite
explicitly warns against NFS-style locking). Swap `storageClassName` in
`deploy/pvc.yaml` / `deploy/ntfy-pvc.yaml` if your cluster uses something
else.

**Copy `deploy/` into your own (private) GitOps repository first.** If Argo CD
or Flux points at this repo, every change here deploys to your cluster - while
*your* config lives in a repository you do not own. One owner for both is the
point.

The commands below apply the manifests directly, which is the quickest way to
try things out; they assume you are in a clone of this repo.

### 1. Image

`.github/workflows/docker-build.yml` builds and publishes the image to
`ghcr.io/erik-schuetze/go-get-a-job` automatically on every push to `main`
(and on `v*` tags). Release image tags follow semver and mirror the git tag
exactly, so tag `v0.7.0` publishes `v0.7.0` - the same string as the GitHub
release and the same string you copy into the manifest. (`main` and a
short-SHA tag are published alongside it for traceability, but both are
mutable by definition, so nothing that runs unattended may reference them.)

`deploy/cronjob.yaml` points at a **release tag plus that same release's
digest**, e.g.:

```yaml
image: ghcr.io/erik-schuetze/go-get-a-job:v0.7.0@sha256:63ebbdc3ea5b6c74dab6be26906399ab65f85eaf47947d3458d24e48e93a0c0e
imagePullPolicy: IfNotPresent
```

The digest is what makes it immutable: a scheduled run always executes
exactly the reviewed image, never "whatever is newest in the registry".
That matters because the CronJob runs unattended - an unpinned `:latest`
plus `imagePullPolicy: Always` means every run is a silent, unreviewed
upgrade with no diff and no rollback artifact.

To move to a new release, read both values from a single `docker buildx
imagetools inspect` of the tag you are moving to, then change the tag *and*
the digest in `deploy/cronjob.yaml` in one reviewed commit; the previous
digest is your rollback. The tag is the one you passed in and the digest is
the `Digest:` line it prints, so the two always agree:

```shell
docker buildx imagetools inspect ghcr.io/erik-schuetze/go-get-a-job:v0.7.0
# -> the "Digest:" line is the digest to pin
```

> `v0.1.0` predates that convention and was published as `0.1.0`, so it is
> the one release whose image tag has no leading `v`. Every release from
> `v0.2.0` on is `vX.Y.Z`.

If you forked this to your own GitHub account, update the image reference in
`deploy/cronjob.yaml`: the workflow publishes to your own
`ghcr.io/<you>/go-get-a-job` once you push.

### 2. Create the namespace, config, ntfy, and network policy

```shell
kubectl apply -f deploy/namespace.yaml
# The example config, so the CronJob has something to mount. Replace it with
# your own before relying on the results - see [docs/configuration.md](configuration.md).
kubectl apply -f deploy/configmap.example.yaml
kubectl apply -f deploy/ntfy-configmap.yaml
kubectl apply -f deploy/ntfy-pvc.yaml
kubectl apply -f deploy/ntfy-deployment.yaml
kubectl apply -f deploy/ntfy-service.yaml
kubectl apply -f deploy/pvc.yaml
# Last, once the workloads above are confirmed healthy (see [docs/security.md](security.md)):
kubectl apply -f deploy/networkpolicy.yaml
```

`deploy/namespace.yaml` also carries a Pod Security Admission `restricted`
label, and `deploy/networkpolicy.yaml` is a default-deny. Both are
fail-open when they don't engage, so **verify them** rather than trusting
that the YAML applied - see [docs/security.md](security.md).

### 3. One-time ntfy user/token setup

The ntfy server starts with `auth-default-access: deny-all`, so nothing
can publish or subscribe until you create a user and grant it access to
one topic.

Create the pipeline user **without** `--role=admin` and grant it read/write
on the topic it actually publishes to:

```shell
kubectl -n go-get-a-job exec deploy/ntfy -- env NTFY_PASSWORD='<choose-a-password>' \
  ntfy user add go-get-a-job-user

# Grant access to the one topic the pipeline publishes to (job-matches in the
# example config).
kubectl -n go-get-a-job exec deploy/ntfy -- ntfy access go-get-a-job-user job-matches rw

kubectl -n go-get-a-job exec deploy/ntfy -- ntfy token add go-get-a-job-user
# -> prints something like: token tk_xxxxxxxxxxxxxxxxxxxx created for user go-get-a-job-user
```

Use that token as `NTFY_TOKEN` in the next step.

> **Why not `--role=admin`?** An admin token can administer the whole
> server - create users, read every topic, change settings. This server is
> commonly published under a public hostname so a phone can reach it away
> from home (see step 6), so the credential the pipeline carries should be
> the smallest one that works: publish/subscribe on one topic. `deny-all`
> plus a per-topic ACL means a leaked pipeline token can write to
> `job-matches` and nothing else.
>
> **Rotating it.** Treat this token as a real production credential:
> `ntfy token add` a new one, update the Secret, then
> `ntfy token remove <old-token>` (or delete the user, which revokes all of
> its tokens at once and forces a fresh login in the phone app as well).
> Everything the App uses is in `auth.db` on the ntfy PVC, so this is an
> `auth.db`-backed manual operation - nothing here is in Git.

To receive notifications yourself, create a second user for your phone and
give it `ro` (or `rw`) on the same topic:

```shell
kubectl -n go-get-a-job exec deploy/ntfy -- env NTFY_PASSWORD='<your-password>' \
  ntfy user add your-phone-user
kubectl -n go-get-a-job exec deploy/ntfy -- ntfy access your-phone-user job-matches ro
```

### 4. Create the secret

Create the Secret directly with `kubectl` - no file is ever written to disk,
so nothing sensitive passes through this repo, git, or any AI tool:

```shell
kubectl create secret generic go-get-a-job-secrets \
  --namespace go-get-a-job \
  --from-literal=DEEPSEEK_API_KEY='<your-deepseek-api-key>' \
  --from-literal=NTFY_TOKEN='<the-token-from-step-3>'
```

### 5. Deploy the CronJob

```shell
kubectl apply -f deploy/cronjob.yaml
```

By default it runs daily at 06:00 cluster time (`spec.schedule` in
`deploy/cronjob.yaml`) - jobs typically stay open for weeks, so there's no
need to poll more often unless you want tighter latency.

To test immediately rather than waiting for the schedule:

```shell
kubectl -n go-get-a-job create job --from=cronjob/go-get-a-job go-get-a-job-manual-1
kubectl -n go-get-a-job logs -f job/go-get-a-job-manual-1
```

### 6. Reach ntfy from your phone

In-cluster, ntfy is reachable at
`http://ntfy.go-get-a-job.svc.cluster.local` (see `deploy/ntfy-service.yaml`;
the Service keeps `port: 80` so callers never need a port suffix, while the
container itself listens on `8080` as an unprivileged user - `targetPort` is
spelled out explicitly for that reason).

For push notifications away from your home network, route a hostname to that
Service through whatever reverse-proxy + dynamic-DNS setup you already use for
your other personal sites, update `base-url` in `deploy/ntfy-configmap.yaml`
to match, then install the [ntfy app](https://ntfy.sh/#subscribe) and
subscribe to your topic (`job-matches` in the example config) using the
username/password from step 3.

A public hostname makes the ntfy server internet-facing, with its own
`deny-all` auth as the only barrier between the open internet and your
notification store. That is why step 3 creates a least-privilege user and
why `deploy/ntfy-deployment.yaml` runs non-root on a pinned image. If your
phone can reach the cluster over a VPN or your LAN, prefer that - nothing
here requires ntfy to be publicly reachable.
