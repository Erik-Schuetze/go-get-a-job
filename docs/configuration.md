# Configuring what it watches

Every key lives in one YAML document. `config/config.example.yaml` is the
annotated reference for all of them, and `deploy/configmap.example.yaml` is the
same thing wrapped in a ConfigMap. Edit your own copy - no code changes or
rebuilds needed, just re-apply the ConfigMap.

A real config is not neutral: the `ai.profile` text reads like a short CV, and
`filter.locations` names the countries you can work from. Keep it in
a repository you control rather than a public one or a fork of one. Whatever
manages it, the ConfigMap is semi-trusted at run time - see [ConfigMap edits can
steal your secrets](#configmap-edits-can-steal-your-secrets).

### Adding a company on a hosted job board

Greenhouse, Lever, Ashby, SmartRecruiters, Personio, Recruitee, Teamtailor,
and Workable are all one config entry: find the company's board token from its
careers page URL and use it as `company`.

```yaml
sources:
  - type: greenhouse        # or lever, ashby, smartrecruiters
    company: some-board-token
    displayName: "Some Company"
```

For the four whose board is a company **subdomain**, the token is that
subdomain. Personio's feed is XML rather than JSON, and it is the ATS many
mid-size German employers use:

```yaml
sources:
  - type: personio          # https://contabo.jobs.personio.de
    company: contabo
    displayName: "Contabo"
  - type: recruitee         # https://acme.recruitee.com
    company: acme
    displayName: "Acme"
  - type: teamtailor        # https://acme.teamtailor.com
    company: acme
    displayName: "Acme"
  - type: workable          # https://apply.workable.com/acme/
    company: acme
    displayName: "Acme"
```

Two of these behave unlike the rest, and it is worth knowing before you
debug them:

- **Personio does not 404 on a wrong company name.** It redirects to
  Personio's own marketing site, so the response is HTML. The connector
  detects that and reports "wrong company subdomain, or the board moved"
  rather than a confusing XML parse error.
- **Workable can answer `200` with an empty `jobs` list** for a slug that
  is close to a real account. An unknown slug does 404, but a nearly-right
  one does not, so an empty result is treated as success and the
  dead-source guard (see [`guard:`](#guard---noticing-a-board-that-has-gone-quiet))
  is what notices a board that has gone quiet.

### Adding a Workday company

Workday has no single well-known API host, so a one-time manual lookup is
needed:

1. Open the company's real careers page with browser devtools open
   (Network tab).
2. Search for any job title.
3. Find the request to
   `https://{host}/wday/cxs/{tenant}/{site}/jobs`.

```yaml
sources:
  - type: workday
    host: acme.wd3.myworkdayjobs.com   # full hostname from the URL
    tenant: acme                       # path segment after /wday/cxs/
    site: AcmeCareers                  # path segment after that (case-sensitive)
    displayName: "Acme"
```

### Adding SAP

SAP has a dedicated connector that reads the public SAP careers board at
`jobs.sap.com`, using its paginated listing and each posting's `JobPosting`
JSON-LD description. It does not take a `company` slug.

```yaml
sources:
  - type: sap
    displayName: "SAP SE"
```

### Verifying a board before you add it

A wrong or retired board token does **not** stop the run: the connector logs
one `ERROR source fetch failed` line, the other sources still produce
matches, and the process exits `1` so a scheduler can see that something
went wrong. A misconfigured company can still sit in your config for months
producing nothing you would notice, so check a board before trusting it.

The quickest way is the binary itself, which is the only check that exercises
the exact connectors you will run:

```sh
make build
./bin/go-get-a-job -config myconfig.yaml -validate
```

It fetches every source in config order, one line each, and prints
`unhealthy: fetch failed` / `unhealthy: board returned no postings` /
`unhealthy: postings are missing required fields`. It makes the same requests
a real run would (paced by the shared client, so it cannot arrive as a burst),
and sends no notifications and no AI calls, so it costs nothing but the
requests. A **non-empty board that legitimately has no open roles** is
reported as unhealthy too - it cannot tell that case apart from a wrong slug,
which is exactly the ambiguity it is meant to surface.

To check one board by hand instead, one `curl` per company is enough:

```sh
# Greenhouse (200 = ok, 404 = board retired/renamed)
curl -sS -o /dev/null -w '%{http_code}\n' \
  https://boards-api.greenhouse.io/v1/boards/grafanalabs/jobs
curl -sS -o /dev/null -w '%{http_code}\n' \
  https://boards-api.greenhouse.io/v1/boards/anthropic/jobs

# Lever / Ashby (board slugs can contain dots, e.g. Mistral's "mistral.ai")
curl -sS -o /dev/null -w '%{http_code}\n' https://api.lever.co/v0/postings/palantir?mode=json
curl -sS -o /dev/null -w '%{http_code}\n' https://api.ashbyhq.com/posting-api/job-board/openai
curl -sS -o /dev/null -w '%{http_code}\n' https://api.ashbyhq.com/posting-api/job-board/mistral.ai

# SmartRecruiters is the exception: it answers 200 with an empty result for
# *any* slug (its slugs are also case-sensitive - "BoschGroup" resolves,
# "Bosch" does not), so check the body instead of the status code
curl -sS 'https://api.smartrecruiters.com/v1/companies/BoschGroup/postings' |\
  grep -o '"totalFound":[0-9]*'

# Personio / Recruitee / Teamtailor / Workable (404 = wrong slug, except
# Personio and Workable - see "Adding a company on a hosted job board")
curl -sS -o /dev/null -w '%{http_code}\n' https://contabo.jobs.personio.de/xml
curl -sS -o /dev/null -w '%{http_code}\n' https://acme.recruitee.com/api/offers
curl -sS -o /dev/null -w '%{http_code}\n' https://acme.teamtailor.com/jobs.json
curl -sS -o /dev/null -w '%{http_code}\n' \
  'https://apply.workable.com/api/v1/widget/accounts/acme?details=true'

# SAP (connector targets jobs.sap.com listings)
curl -sS -o /dev/null -w '%{http_code}\n' -H 'RSC: 1' \
  'https://jobs.sap.com/en/jobs/?pageSize=50&page=1'
```

Workday reports the specific problem in the status code, which is worth
knowing because only one of the four is fixable by editing your config:

```sh
curl -sS -o /dev/null -w '%{http_code}\n' -X POST \
  -H 'Content-Type: application/json' -H 'Accept: application/json' \
  -d '{"appliedFacets":{},"limit":20,"offset":0,"searchText":""}' \
  https://nvidia.wd5.myworkdayjobs.com/wday/cxs/nvidia/NVIDIAExternalCareerSite/jobs
```

- `200` - good tenant and site; use it.
- `422` - the **tenant** (host prefix) is wrong.
- `404` - tenant is right, the **site** slug is wrong (case-sensitive).
- `401` - the tenant exists but requires credentials, so anonymous API
  reads are off. No connector setting can work around this; skip the
  company.

Two companies that look like they should work but do not, so you don't add
them:

- **HashiCorp** - its Greenhouse board was retired (the old
  `boards.greenhouse.io/hashicorp` URL now redirects to a 404) around the
  IBM acquisition; hiring moved to IBM's careers site, which exposes no
  public JSON API.
- **Atlassian** - a real Workday customer on `atlassian.wd5.myworkdayjobs.com`,
  but every anonymous `/wday/cxs/...` request returns `401 Unable to verify
  credentials for system account`, for every site slug. Not scrapeable.

### Tuning relevance

Two knobs, with a clear division of labour: `filter` decides what is worth
asking about, `ai.profile` decides how much you want it.

- `filter.keywords`: the **recall** gate. A posting's title+description must
  match at least one entry, case-insensitively, before it is ever sent to the
  AI scorer. Keep it broad and list every adjacent title you would consider
  (`platform engineer`, `sre`, `devops`) - it exists to skip obviously
  irrelevant postings cheaply, not to rank them. Leave it empty (`[]`) to
  disable it.
- `filter.locations`: the **legal** gate - where you can actually work. A
  whitelist, not an allow/deny pair; see below.
- `filter.minAIScore`: 0-1 threshold for a notification to fire.
- `ai.profile`: the **precision** lever. Free text describing what you're
  looking for, and what the model actually judges postings against. This is
  where you say which of your keywords you want most ("platform engineering
  primarily, SRE for extra coverage"); the scoring prompt already discounts
  generic matches, so there is no ranked-keyword syntax to learn.
- `ai.instructions`: optional hard rules appended to the scoring prompt - see
  below.

#### `filter.locations` - accept, unmatched

A whitelist of the places you can legally work from. Naming one is what sends a
posting to the AI scorer; a posting that names any other place is dropped before
it costs an AI call. There is no `deny` list, so nothing needs updating when you
see a posting from a country you forgot to enumerate.

Matching is case-insensitive and **word-boundary aware**, and entries are
phrases. That means `US` matches `Austin, US` but not `Australia`, `Belarus`, or
`Prussia`, and `European Union` is a single entry rather than three words
matching independently.

```yaml
filter:
  locations:
    accept:
      - Germany
      - EMEA
      - European Union
    unmatched: reject
```

- **`accept`** is country and region names only. A posting located
  `"Berlin, Germany (Remote)"` matches `Germany`, so remote roles that name a
  place you can work from need no special entry.
- **`unmatched`** decides what happens to a location that names a real place you
  have not accepted: `reject` (the default) drops it, `pass` sends it to the AI
  scorer too. `reject` is safe as a default because remote postings never land
  here.
- Leave `accept` empty (`[]`) to skip location filtering entirely.

Anything that says nothing about *which* country you would be in goes to the AI
scorer regardless of this setting: an empty location, a filler value like `N/A`,
and any remote phrasing - `Remote`, `Fully remote`, `Anywhere`, `Worldwide`,
`Home office`, `Work from home`, `Ortsunabhängig`. That is deliberate. The set
of phrasings a portal might use for "anywhere" is not enumerable, and a
pre-filter that guesses wrong silently drops the global remote roles you most
want. So the pre-filter only ever rules on places it can read, and the
relocation rules in `ai.instructions` below do the rest.

The cost is that a posting located `"Remote - Canada"` reaches the scorer, which
is one AI call spent where a hardcoded denial would have been free. The scorer
reports that as a `locationOk: false` veto rather than as a low score, so the
posting is saved but not announced - see "How a match is presented".

Dropped-location diagnostics appear at the end of each run and, per posting,
under `--log-level debug`, so you can see *why* something was filtered rather
than guessing.

#### `ai.instructions` - hard rules the pre-filter can't express

A free-text block appended to the scorer's **system** prompt, after the fixed
scoring contract. Use it for constraints that are a matter of judgment rather
than a place the whitelist can recognize:

```yaml
ai:
  instructions: |
    Treat "Remote - <country>" exactly like an onsite role in that country.
    A role that is remote globally, or workable from Germany, is fine. If a
    posting requires being legally based outside Germany or requires
    relocation, set locationOk to false.

    A senior-sounding title at a company whose product is not itself
    infrastructure is a mild negative, not a match.
```

Two things to know:

- **It is trusted operator text.** It goes into the system prompt, not into the
  fenced-off, untrusted job posting, so anything you paste there is obeyed as an
  instruction. Never copy text out of a job posting, an issue, or an email into
  it. The postings themselves are still neutralized and fenced, and the JSON
  output contract cannot be overridden from here.
- **It costs tokens on every call.** It is capped (4000 characters) and the
  config fails to load if you exceed it.

The wording above matters: rules about *where* a role is belong in `locationOk`,
not in the score. Scoring and location are answered separately and the score is
deliberately kept free of location, because a rule phrased as "score it 0.2 or
below" mixes the two and there is then no way to tell "this is the wrong job"
from "this is the right job in the wrong place" when reading a notification.

#### Using another OpenAI-compatible provider

`ai.baseURL` and `ai.model` point the scorer at any provider that implements
`POST /chat/completions`. The URL includes the provider's prefix but not that
path, for example `http://llama.llm.svc.cluster.local:8080/v1`.

With `ai.apiKeyEnv` set, the named variable is required and its value is sent as
a bearer token, so the URL must use https. Leave `ai.apiKeyEnv` empty for a
server with no authentication. That is accepted only for an in-cluster or
loopback host; a public endpoint needs a key. Plain http is allowed in that
unauthenticated local case.

`ai.requestTimeout` (default `60s`) bounds one scoring request, including
prompt processing and generation. Raise it for a model that runs locally on
CPU; the timeout is there to abandon a stuck request, not to assume a hosted
response time.

`ai.maxTokens` optionally caps generated tokens. Use it to bound a local
model's wall time, but leave room for the whole verdict: a truncated reply is
an error, not a partial score. `ai.responseFormat` is `json_object` by default.
Set it to `json_schema` to send the verdict's fields as a schema as well; a
provider that enforces JSON grammars can then prevent a small model from
inventing keys.

#### Changing what you are looking for

Editing `filter.keywords`, `filter.locations`, `ai.profile`, `ai.instructions`,
or `ai.model` re-judges the postings the watcher has already seen with the AI
scorer on the next run. Editing `filter.minAIScore` is cheaper: the stored
scores are re-applied against the new threshold without an AI call, and
currently open postings that now clear it are announced as backlog matches.
Nothing else in the config does: `sources`, `notify.*`, `guard`, and
`store.path` change what is fetched or how a match looks, never whether a
stored posting qualifies.

So the obvious case works. Add `grafana` to `filter.keywords` and a line to
`ai.profile` saying Grafana work counts extra, and the next run scores the
Grafana postings already in the database, announces the ones that now clear your
threshold, and leaves the rest alone. Those notices say where they come from:

```
↻ ⭐ Grafana Labs: Grafana SRE · Germany
grafana_labs,backlog
Matched: Grafana, dashboards

Backlog match: re-checked against your current config, first seen 2026-02-01

What: Platform work building Grafana dashboards and alerting for internal teams.
Why: Matches your Grafana and dashboards work and your remote-Germany preference.
```

Three rules bound what an edit can do:

- **Postings you were never told about get announced.** This is the backlog the
  edit was supposed to reveal, and it is the whole point of the feature.
- **Postings you were told about are announced again only if they now land in a
  better `matchTiers` band than the one they were announced in.** Those carry an
  up marker (`↑`) and the score they had before. Without this rule, adding a
  keyword would re-send everything your config still matches; with it, a second
  notice always means the posting became a materially better match than the one
  you read.
- **Postings the new config rejects go quiet.** Their stored score and reason
  are kept, so you can still see what they had been judged to be.

An unchanged config is free: postings already in the store are skipped without
an AI call, exactly as before.

Two things to know before you edit:

- **The re-check covers the postings fetched in that run**, not your whole
  history. Everything still open is fetched every run, so everything you could
  act on is covered; a posting that has closed is not something to be notified
  about.
- **An AI-config edit costs roughly one first run's worth of scoring**, because
  the postings that pass the pre-filter are scored once more. Bounded by how
  many postings are open, not by how large the database is. A `minAIScore` edit
  costs no AI calls: it reuses the stored score and reason.

A run that re-checks anything says so: the log names the part of the AI config
that changed (`changed=[filter.keywords]`) and the run summary counts what it
did (`rescored`, `recovered`, `promoted`).

`-rescore` (see the flags in the [README](../README.md#getting-started)) re-judges every posting a run fetches,
whatever its stored verdict. That is how to apply an edit you made *before*
upgrading to 0.6.0: upgrading changes nothing by itself, deliberately, so a new
binary cannot announce a backlog you never asked for.

Set `notify.type: none` to score and store postings without delivering match,
warning or failure notifications. No ntfy settings are needed. This is for a
separate experiment profile whose results are read from its own store; it is
not a quiet mode for the normal watcher, which would otherwise hide a broken
source as well as a match.

#### `notify.ntfy.matchTiers` - how a match is presented

A notification reads:

```
⭐ Grafana Labs: Platform Engineer · Germany
R&D: Platform · Remote · Full-time · Posted 6 days ago
Matched: Crossplane, Terraform, platform team

What: Platform team role owning Crossplane compositions and the internal platform.
Why: Matches your Crossplane control-plane work and your remote-Germany preference.
Gap: Terraform is being migrated away from, not the primary stack.
```

Three properties are deliberate:

- **The emoji is the score.** `matchTiers` maps score bands to an emoji and an
  ntfy priority, so the notification list is skimmable without opening anything.
- **The location is in the title.** A collapsed notification shows the title and
  little else, and without it two postings for the same role at the same company
  are indistinguishable.
- **There is exactly one emoji.** A *tag* matching an emoji short code is turned
  by ntfy into an emoji prepended to the title - which is why the company goes in
  the tag as a slug (`grafana_labs`) and not as an icon. The slug matches no
  short code, so it appears as a filterable label under the message instead.

```yaml
notify:
  type: ntfy
  ntfy:
    url: http://ntfy.go-get-a-job.svc.cluster.local
    topic: job-matches
    matchTiers:
      - minScore: 0.95
        emoji: "💎"
        priority: 5
      - minScore: 0.85
        emoji: "⭐"
        priority: 4
      - emoji: "💼"
        priority: 3
```

- **`minScore`** is the lowest score the tier covers. Tiers are matched
  top-down, so list them highest-first, and the **last entry must omit
  `minScore`** to act as the catch-all - without one, a notified posting could
  end up with no emoji at all. The config fails to load rather than allow it.
- **`emoji`** is required. It may be any emoji, including a custom one.
- **`priority`** is ntfy's own 1-5 scale (1 min, 5 urgent). Clients expose one
  notification channel per priority, which is what lets you mute the low tiers
  while the top one still rings.
- **A tier whose `minScore` is below `filter.minAIScore` can never be reached**,
  because nothing below the threshold is notified at all. That is not an error -
  you may be about to lower the threshold - but the app logs a warning at
  startup, since the only other symptom is an emoji that never arrives.
- Omit `matchTiers` entirely and the defaults above apply, so an existing config
  keeps working unchanged.

The default boundaries are not round numbers chosen for looks: they were picked
from the scores a real run produced (46 notified matches), where 0.85 and 0.95
fall in gaps between clusters. If your own list produces a different shape, that
is exactly why this is config rather than code.

A posting the scorer vetoes with `locationOk: false` is **saved but not
announced**. Saving it matters: the veto repeats on every run, and a row that is
never written would be re-scored and re-billed forever. The run summary reports
the count as `vetoed_by_location`, next to `filtered_by_location` - neither is
silent, because a posting dropped with no trace is indistinguishable from one
the watcher never saw.

#### `guard` - noticing a board that has gone quiet

```yaml
guard:
  deadSourceRuns: 14        # consecutive empty runs before a warning
  minRequestIntervalMs: 250 # floor between outbound requests
  maxRequestsPerRun: 10000  # hard ceiling on requests in one run
```

The problem this solves is not "a company is not hiring". It is a board that
is *broken*: a slug renamed or migrated to another ATS, an API that changed
shape, a company that moved hiring behind a login. Several providers answer a
nonexistent board with `200` and an empty list, which is byte-for-byte what a
company with nothing open returns - so the run reports success and you learn
nothing. `deadSourceRuns` is the only signal available for that case: every
source that returns postings has its counter reset, every source that returns
nothing has it incremented, and crossing the threshold sends one `ntfy`
warning naming the source.

The deliberate choices here:

- **Empty successes and fetch failures are counted separately.** A board that
  keeps erroring is not a board that returned zero postings, but after
  `deadSourceRuns` consecutive failures it is included in the same warning,
  naming the last error. A single transient failure stays in the logs and the
  run's error status; it never sends a notification.
- **14 is high on purpose.** From a response alone, "the board is broken" and
  "the company has nothing open" are indistinguishable. A boutique
  infrastructure company with three roles legitimately has none for weeks, and
  a warning that fires during those weeks buries the case that matters. Daily
  runs mean a real board failure is reported within about two weeks.
- **The warning repeats every `deadSourceRuns` runs while the source stays
  silent** - not just once. A one-shot reminder gets swiped away and the
  source then never speaks again; a warning on *every* run trains you to
  ignore it. `0` is rejected rather than treated as "off", so unset and
  disabled can never be confused: to disable it, set a value it will never
  reach, e.g. `3650`.
- **A failure to record health is logged, never fatal.** The guard must not
  cost you the matches the run actually found.
- **Detection is per source, not per connector type.** `guard` and the
  warning messages use the source's `Label()` (e.g. `greenhouse/grafanalabs`),
  because six Greenhouse boards are six sources sharing one connector name and
  one shared history would let five healthy boards hide a sixth.
- **`minRequestIntervalMs` and `maxRequestsPerRun` are the same limits
  described under "Request etiquette".** The interval is per host, so one
  throttled board does not hold up requests to another, while the request
  budget stays process-wide: a per-source budget would give a 50-company config
  50x the intended ceiling, which is the opposite of pacing.
