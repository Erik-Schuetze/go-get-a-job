# Security

This is a self-hosted watcher that runs unattended in a home cluster, talks to
three kinds of untrusted third party, and holds two credentials. This section
is the reasoning behind the hardening in `deploy/`, `internal/`, and `.github/`,
most of which is invisible from the manifests alone.

### Threat model in one screen

**Assets**

1. `DEEPSEEK_API_KEY` and `NTFY_TOKEN` (Secret `go-get-a-job-secrets`).
2. ntfy's `auth.db` (password hashes and access tokens) on the ntfy PVC.
3. The integrity of the notification channel - a forged "match" is a phishing
   vector aimed at your phone.
4. The cluster itself: a foothold in either pod must not become a foothold
   in the cluster or the LAN.

**What is trusted, and what is not**

| Input | Trust |
|---|---|
| Secret values (env only, never on disk) | trusted |
| Your ConfigMap (GitOps-managed) | semi-trusted - see "ConfigMap edits" below |
| Job postings from the ATS APIs (titles, descriptions, IDs, URLs) | **untrusted** - anyone can publish a job posting |
| The AI provider's response (`score`, `summary`, `match`, `gap`, `signals`) | **untrusted** |
| Pod network | **untrusted** - a default-deny NetworkPolicy scopes every pod's traffic |

**Secrets never touch this repo.** The Secret is created with
`kubectl create secret` (step 4) and mounted as env vars, so no secret
material is written to disk, committed to Git, or passed through any
tool. `internal/config` only ever logs an env-var *name*, never its value.

### ConfigMap edits can steal your secrets

`ai.baseURL`, `notify.ntfy.url`, and `sources[].host` all come from a
ConfigMap, while `DEEPSEEK_API_KEY` and `NTFY_TOKEN` are injected as env vars
into the same pod. Anyone who can `update` that ConfigMap - but who cannot read
the Secret - can point `ai.baseURL` at a host they control and receive the API
key in an `Authorization` header on the next scheduled run. This is the
single most realistic attack path against this deployment, and it is why:

- `internal/config` validates those fields at startup: `https://` only for
  remote hosts, no userinfo, no query string, no fragment, a bare-hostname
  regex for `sources[].host`, and a slug charset for company/board/tenant/site
  values. A typo fails the run loudly instead of silently sending a token
  somewhere new. The one exception is deliberate: plain `http://` is allowed
  for `*.svc`, `*.svc.cluster.local`, `*.cluster.local`, `localhost`, and
  loopback IPs, because the in-cluster ntfy hop is plain HTTP by design.
- `deploy/networkpolicy.yaml` bounds where an edited URL could actually reach
  (`443` only, no arbitrary ports).
- **You should lock down who can edit the ConfigMap.** With one operator this
  is mostly theoretical, but if more than one person (or a CI system) has
  namespace access, add standard RBAC so that writing the ConfigMap requires
  at least as much trust as reading the Secret:

  ```shell
  kubectl -n go-get-a-job get rolebindings,clusterrolebindings -o wide
  ```

  The practical rule: **anyone who can edit the ConfigMap can exfiltrate the
  secrets**, so treat the two permissions as equivalent when granting access.

The AI provider is a third party: `ai.profile` (your own text) and the
full job description are sent to it. That is a data-sharing decision, not a
vulnerability - but if the postings you watch contain anything you'd rather
not send to an external service, run without `ai:` configured (the keyword
filter still works) or point `ai.baseURL` at a self-hosted
OpenAI-compatible endpoint.

### NetworkPolicy

`deploy/networkpolicy.yaml` is a default-deny with four narrow allows: the
CronJob may reach DNS, `443` to the internet, and ntfy in-namespace; ntfy may
reach DNS and may be reached by the CronJob and by the reverse proxy in front
of it. **This is fail-open**: if the CNI doesn't enforce NetworkPolicy, the
objects apply cleanly and do nothing. Verify it engages, and treat a
trivially-passing negative test as a finding rather than a success:

```shell
# 1. Is a policy-capable CNI actually running?
kubectl get pods -A | grep -iE 'cilium|calico|flannel|kube-router'
#    (k3s ships kube-router's policy controller, so this should be non-empty)

# 2. Positive: the happy path still works.
kubectl -n go-get-a-job create job --from=cronjob/go-get-a-job manual-1
kubectl -n go-get-a-job logs -f job/manual-1

# 3. Negative: a pod in this namespace must NOT reach something unrelated.
kubectl -n go-get-a-job run netpol-probe --rm -it --restart=Never \
  --image=busybox:1.36 -- wget -T5 -qO- http://kubernetes.default.svc.cluster.local/healthz
#    Expect a timeout / connection failure. If it *succeeds*, the CNI is not
#    enforcing and you should not treat this file as a control.
```

Two ordering notes:

- **In-cluster ntfy stays on `port: 80`** while the container listens on
  `8080`, and both ports are allowed in the policy. That is deliberate: the
  Service's `targetPort` is spelled out rather than defaulted, and the extra
  port covers CNIs that evaluate policy before service DNAT. If your CNI
  evaluates egress *before* DNAT, you'll also need to add your service CIDR as
  an `ipBlock` (k3s default `10.43.0.0/16`) - the comment in the file has the
  command to confirm yours.
- **The reverse proxy is in a different namespace.** A same-namespace-only
  ingress rule breaks the public hostname while everything in this repo still
  looks healthy. The policy matches `kubernetes.io/metadata.name: web`; change
  that label if your proxy lives elsewhere.

FQDN-based egress allowlisting would be a real tightening here, but it needs
Cilium. The file notes where to swap it in if you run Cilium; without it,
egress is scoped by port, so a ConfigMap-edited `ai.baseURL` could still reach
an attacker's own HTTPS endpoint. That case is handled by the startup
validation above, not by the policy.

### Pod Security Admission

`deploy/namespace.yaml` sets `pod-security.kubernetes.io/enforce: restricted`
(plus `audit`/`warn`). Without that label the namespace has no policy at all,
so the default `privileged` applies and a container running as root with full
capabilities would be admitted without comment.

Both pods in the namespace satisfy `restricted`: non-root with an explicit
UID/GID, all capabilities dropped, `allowPrivilegeEscalation: false`,
`RuntimeDefault` seccomp, read-only root filesystem. Verify the label actually
enforces (a typo'd label enforces nothing, silently):

```shell
kubectl -n go-get-a-job run psa-probe --restart=Never --image=busybox:1.36 \
  --overrides='{"spec":{"containers":[{"name":"psa-probe","image":"busybox:1.36","securityContext":{"privileged":true}}]}}' -- sleep 1
#    Expect: a Forbidden error mentioning "violates PodSecurity ... restricted".
#    If it is admitted, the label is not on this namespace.
```

**Apply order matters.** The PSA label must land *after* the hardened
workloads are confirmed running, or it rejects a workload that has not been
hardened yet and the namespace goes red on the next sync. If a future workload
genuinely cannot meet
`restricted`, downgrade `enforce` to `baseline` and keep `warn`/`audit` on
`restricted` - that surfaces the drift on every sync without blocking it. The
label is a one-line revert.

### The ntfy hop is plain HTTP inside the cluster, HTTPS outside it

The CronJob publishes to `http://ntfy.go-get-a-job.svc.cluster.local`, so
`NTFY_TOKEN` crosses the pod network unencrypted. That is a deliberate
decision, not an oversight:

- The Service is `ClusterIP` and the traffic never leaves the cluster's pod
  network.
- The NetworkPolicy restricts who can be on the other end of that hop to the
  ntfy pod.
- Terminating TLS there would mean plumbing a certificate for an internal
  hostname, for a hop that is already both private and scoped.

The asymmetry is real and worth stating: **the external hop (your phone, or
Caddy in front of ntfy) is HTTPS; the internal hop is not.** If you want the
internal hop encrypted too, serve ntfy with `listen-https` and point
`notify.ntfy.url` at `https://...` - the config validation already accepts it.

### Untrusted input handling

Defense in depth: these are boundaries, not fixes for known exploitable bugs -
no injection, SSRF, or panic vector has been found in these paths.

- **Response bodies are capped** (`internal/httpbody`) on every ATS call, the
  AI call, and ntfy error reads. Timeouts bound duration, not memory.
- **URLs are built with escaping, not `fmt.Sprintf`** (`internal/sources`), so
  a hostile board token or path can alter a path but never the origin, the
  query, or the scheme.
- **Text is sanitized before it reaches a log or an HTTP header**
  (`internal/sanitize`). A newline in a job title would otherwise forge extra
  structured-log records or break the notification; an ANSI/OSC escape would
  rewrite your terminal when you tail the logs by hand.
- **The ntfy `Click` header only accepts absolute `http`/`https`.** `Click` is
  a tap target in the phone app, and `Job.URL` comes straight from third-party
  data - a `javascript:` or `data:` URL would otherwise be offered to you as
  one.
- **Job postings are fenced in the LLM prompt.** Posting text is
  attacker-controlled (anyone can publish a posting), so it is wrapped in
  `<<<JOB_POSTING_BEGIN>>>` / `<<<JOB_POSTING_END>>>` markers, the system
  prompt states that only the system message carries instructions, and any
  fence-shaped text *inside* the posting is stripped so the boundary cannot be
  forged. Verdict field lengths and `signals` count are capped after parsing,
  so a hostile response can't flood the log or the notification. Prompt
  injection here can at worst skew one score - the model has no tools and its
  output is only ever logged, stored, and sent to you.
- **The SQLite database is created `0600` in a `0700` directory**, and its
  schema is applied with a context so a cancelled run doesn't block.

### Supply chain

- **All GitHub Actions are pinned to full commit SHAs** with the version in a
  trailing comment, and every workflow sets an explicit least-privilege
  `permissions:` block. `softprops/action-gh-release` runs in a
  `contents: write` job, so a moved community tag there would be a
  write-capable token against this repo.
- **Both Dockerfile stages are pinned by digest**, as is the runtime ntfy
  image.
- **Dependabot** (`.github/dependabot.yml`) proposes weekly bumps for Go
  modules, the actions above, and Docker base images, grouped into single
  reviewable PRs. A bump shows up as a diff you can read instead of arriving
  silently at 06:00.
- **`security.yml`** runs `govulncheck` and `golangci-lint` on every push and
  PR, plus weekly against an unchanged tree (new vulnerabilities are published
  against code that already exists).

Run the same checks locally - the versions are pinned in the `Makefile` so CI
and your machine agree:

```shell
make lint       # golangci-lint, incl. gosec/bodyclose/errorlint/noctx
make vuln       # govulncheck
make test-race  # go test ./... -race
```

### Reporting a problem

This is a personal project with no security team behind it. If you find
something, open an issue - or if it's sensitive, use GitHub's private
vulnerability reporting on this repository rather than a public issue.
