# Operations

Day-2 stuff: backups, watch renewal, log inspection, troubleshooting.

## Backups

Everything important is in Postgres. The token ciphertexts in the
`account` table are useless without your `ENCRYPTION_KEY`, so keep both:

1. **Database**: snapshot the `db_data` Docker volume, or `pg_dump`:
   ```bash
   docker compose exec db pg_dump -U skulid skulid \
     > backup-$(date +%Y%m%d).sql
   ```
2. **Encryption key**: keep `ENCRYPTION_KEY` somewhere offline. If you
   lose it, the database is recoverable but every Google account must
   be reconnected.
3. **Session secret**: optional to back up — losing it just bounces
   active logins to the login page.

## Re-registering webhooks

Google push channels expire after 7 days. The scheduler renews them
automatically when there's <24h left, but two situations require manual
re-registration:

- **Your `EXTERNAL_URL` changed.** The old webhook URL is dead and
  Google will give up retrying.
- **You restored from a backup older than 7 days.** Channel state in
  the DB is stale.

Fix: **Settings → Re-register all webhooks**. This stops every existing
channel and creates a new one for every calendar.

## Audit log

**Audit** in the nav shows the last 200 actions. Each entry has:

| Column  | Meaning                                                   |
| ------- | --------------------------------------------------------- |
| When    | UTC timestamp                                             |
| Kind    | `rule`, `smart_block`, `task`, `habit`, `buffer`, or `ai` |
| Rule    | Sync rule ID (if `kind=rule`)                             |
| Block   | Smart block ID (if `kind=smart_block`)                    |
| Action  | `create`, `update`, `delete`, `error`, etc.               |
| Source  | Source Google event ID                                    |
| Target  | Target Google event ID                                    |
| Message | Free text (error details, backfill summary, etc.)         |

For deeper inspection, the table is `audit_log` in Postgres.

### Retention

`audit_log` is the highest-churn table in the schema — smart-block and
buffer recompute both re-diff on every sync, so a busy calendar
appends rows continuously. Since the UI only ever shows the last 200,
everything older is pure disk.

Rows older than **90 days** are pruned automatically, on the same 6-hourly
tick as the AI conversation cleanup. Change the window with
`AUDIT_RETENTION_DAYS`; set it to `0` to disable pruning and keep everything.

The prune deletes in batches of 5,000 rather than one statement, so the first
run against a table that has already grown for a year doesn't hold locks or
bloat WAL. In steady state it's a single statement touching almost nothing.

To see how much is there:

```bash
docker compose exec db psql -U skulid -d skulid \
  -c "select count(*), min(ts), max(ts) from audit_log;"
```

## Logs

The daemon writes structured JSON logs to stdout:

```bash
docker compose logs -f app
```

Filter by interesting things with `jq`:

```bash
docker compose logs -f app \
  | jq 'select(.level == "ERROR")'

docker compose logs -f app \
  | jq 'select(.msg == "http") | "\(.method) \(.path) \(.status) \(.dur)"' -r
```

## Container health

Both services report health to Docker. `db` uses `pg_isready`; `app` probes
its own `/healthz`:

```bash
docker compose ps
```

A wedged daemon — deadlocked, connection pool exhausted, stuck goroutine —
keeps its process alive, so Docker's restart policy alone would never notice
it. The healthcheck is what turns that into a restart.

The probe is `skulid -healthcheck`, the same binary the container already
runs. The runtime image is distroless: it has no shell, no `curl` and no
`wget`, so a conventional `CMD-SHELL` healthcheck cannot work there. The
binary probing itself avoids shipping a second one just to answer the
question.

To run it by hand:

```bash
docker compose exec app /skulid -healthcheck; echo "exit=$?"
```

`0` means serving, non-zero means not.

**`/healthz` is a liveness check, not a readiness one.** It reports that the
HTTP server is accepting and serving requests, and deliberately says nothing
about Postgres. Gating it on the database would mean a DB blip restart-loops
the app during an outage it did not cause — which lengthens the outage rather
than shortening it. To check the database, query it directly (see
[Upgrades](#upgrades)).

## Troubleshooting

### "Sync is stopped" banner / an account needs reconnecting

skulid shows a red banner on every page, and a **needs reconnect** pill on
**Accounts**, when Google has permanently refused to renew an account's
access. The Accounts row spells out the reason. Click **Reconnect** on that
row and complete the consent screen; rules, smart blocks and per-calendar
settings all survive, because the account is matched on its Google subject
ID and only the stored tokens are replaced.

Reconnect is bound to the account it was started from. If you complete the
consent screen as a *different* Google account, skulid refuses the result and
says so, rather than quietly adding a second account row while the broken one
stays broken. Use **+ Connect Google account** when you actually mean to add
one.

Google revokes a refresh token when:

- **The OAuth app is still in Testing publishing status.** Tokens die
  after 7 days, every time. This is the usual cause, and reconnecting only
  buys another week — fix the publishing status instead, per
  [Getting Started § Publishing status](Getting-Started#publishing-status-the-one-setting-that-matters).
- Consent was withdrawn at [myaccount.google.com/permissions](https://myaccount.google.com/permissions).
- The account's password changed.
- The token went unused for six months.
- `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` changed, or the OAuth client
  was deleted in Google Cloud. Here every account breaks at once, and no
  amount of reconnecting helps until `.env` matches the real client.

Transient failures — a network blip, a Google 5xx, a rate limit — do *not*
raise the banner. They are retried on the next tick.

To check the state directly:

```sql
SELECT email, needs_reauth, reauth_reason, reauth_detected_at FROM account;
```

### Sync is slow, or the logs mention 429 / rateLimitExceeded

Google's Calendar API is quota-limited, and skulid's workload is bursty:
backfill walks history in one pass, the Planner issues one `Events.list` per
connected calendar per page load, and smart-block and buffer recompute
fire on a 15-second debounce — all multiplied by connected account.

Rate-limited calls are retried automatically with exponential backoff and
jitter, honouring `Retry-After` when Google sends it, up to 4 attempts. So an
occasional 429 is self-healing and needs no action; you'll see the request
succeed a moment later.

Two deliberate limits on that:

- **A 5xx is only retried for idempotent requests** (GET, PUT, DELETE). A
  failed `Events.insert` is never replayed, because a 502 doesn't tell you
  whether the event was created — and a duplicate event on a real calendar is
  worse than a sync that has to be retried later.
- **Transport-level failures aren't retried at all.** A connection that dies
  mid-write may still have delivered the request; that's not distinguishable
  from this layer.

If throttling is persistent rather than occasional, the cause is usually
backfill over a very large calendar. Reduce **Backfill last N days** on the
rule and run it in smaller passes.

### Events aren't syncing

1. **Audit log** — is the rule actually firing? Look for matching
   `kind=rule` entries.
2. **Push channel** — is one registered? `SELECT calendar_id, watch_channel_id, watch_expires_at FROM sync_token;`
   Empty channel ID means watches aren't set up. Hit
   **Settings → Re-register all webhooks**.
3. **Sync token** — invalidate it manually to force a full resync:
   ```sql
   UPDATE sync_token SET sync_token = '' WHERE calendar_id = ?;
   ```
   Then click **Sync now** on a rule that uses that calendar.

### Smart block isn't writing

1. Is it **enabled**?
2. Are the working hours sensible? An empty per-weekday list = no
   working windows that day.
3. Time zone valid? Check `docker compose exec app /bin/sh` doesn't
   exist on distroless — instead, look for
   `smart block recompute failed` in logs.
4. Manual **Recompute** to force a pass.

### "owner mismatch" on login

You're trying to log in as a Google account that doesn't match the
owner recorded by [TOFU](Security-Model#tofu). Either:

- Sign in with the original owner account, or
- Reset ownership: `DELETE FROM setting WHERE key IN ('owner_email', 'owner_google_sub');`
  Then log in fresh.

### "no_refresh" error after login

Google didn't return a refresh token. This usually means the OAuth
client wasn't created with `prompt=consent` and `access_type=offline`,
or the user previously authorized the app and Google decided not to
re-issue. Revoke access at
[myaccount.google.com/permissions](https://myaccount.google.com/permissions)
and try again.

### Watch channel keeps re-firing the same change

Either two channels are registered for the same calendar (rare; happens
if a `Stop` call previously failed), or the loop guard is misfiring.
Check that mirrored events have `extendedProperties.private.skulidManaged="1"`
in the Google UI — if not, your sealed token might be from a different
deployment that wrote without the loop key.

## Upgrades

```bash
docker compose up -d
```

That's the whole thing. The `app` service is `pull_policy: always`, so
`up` re-pulls `ghcr.io/ryakel/skulid:latest` every time — you do not need
`docker compose pull` first.

Two things that are **not** part of upgrading:

- **`--build` does nothing.** `docker-compose.yml` pulls a published image
  and has no `build:` stanza, so there is no build context for the flag to
  act on. Nothing here compiles on your machine.
- **`git pull` doesn't fetch the new binary.** That comes from the
  registry. Pull only when you want an updated `docker-compose.yml` or
  `.env.example`.

Pin a specific release with `SKULID_TAG=v0.1.0` in `.env` if you'd rather
not track `:latest`.

Migrations run on startup. Breaking changes get a numbered migration file
under `migrations/`; to see which schema version an instance is actually
on, ask the database rather than the docs:

```bash
docker compose exec db psql -U skulid -d skulid \
  -c "select max(version_id) from goose_db_version;"
```

## Resetting the instance

To wipe everything and start over:

```bash
docker compose down -v   # -v removes the db_data volume
```

Reconnect Google accounts after restart.

## A calendar creation was interrupted after Apply

Use this read-only procedure for a staged assistant `create_event` when
the worker stopped before recording its result. **Do not click Apply or
Reject again, recreate the event in another chat, or replay the request.**
First establish that the worker is gone. If it might still be active,
wait and check the original conversation again.

1. Identify the original conversation, message and action in your private
   incident record. With existing read-only access, use this parameterized
   query, binding those three IDs in order. Keep event details private.

   ```sql
   SELECT a.id, a.tool_use_id, a.status, a.resolved_at,
          a.result_jsonb IS NULL AS missing_result, c.state
     FROM ai_pending_action a
     JOIN ai_conversation c ON c.id = a.conversation_id
    WHERE a.conversation_id = $1 AND a.message_id = $2
      AND a.id = $3 AND a.tool_name = 'create_event';
   ```

2. Continue only for one matching row with `applied` and a SQL NULL result.
   This records the claim. The external write could have succeeded even
   if the audit is empty. A completed result, missing row, different state
   or uncertain identity needs separate investigation.
3. On the original account and calendar, inspect the event read-only.
   Compare its provider ID to an existing provider receipt or the target
   event ID of a matching `ai` / `create` audit entry if available. Check
   the original times, time zone and requested fields. The private
   `skulidManaged=1` and `skulidAiSession` tags identify a managed event
   and conversation. Multiple actions can share both tags and the same
   event details. A matching title or time alone cannot identify a write.
4. Record the UTC observation, original IDs, evidence references and any
   verified provider event ID in the restricted incident record. Keep
   **event exists** separate from **this action created it**. Without
   evidence uniquely linking the two, leave attribution unresolved.
   No match, conflicting evidence or multiple candidates also remain
   unresolved. Missing evidence never authorizes a retry.
5. Preserve the claim, conversation and audit in every case. There is
   no supported way to finalize an orphaned claim from this observation.
   Leave that conversation on hold and escalate the incident to the
   owner. Do not manufacture a tool result, clear the claim, delete the
   event or resume the interrupted turn. Use a fresh conversation for
   unrelated work only.

## Upgrading the assistant claim protocol (migration 0017)

Schedule a maintenance window. Take a verified backup, pause incoming
requests, drain in-flight calendar and model work, then stop **every**
old app replica and disable automatic restarts. Confirm the old processes
are gone before starting one new instance. Do not perform a rolling
upgrade. A worker that already loaded an action can still write to Google
without another database query. The migration checks for other same-role
connections, but it cannot see disconnected workers. If it refuses to run,
identify the remaining clients and wait for a clean shutdown.

Check that migration 0017 succeeded and inspect the held conversations
before resuming traffic. This query contains no event details.

```sql
SELECT c.id AS conversation, a.message_id, a.id AS action, a.status
FROM ai_conversation c JOIN ai_pending_action a ON a.conversation_id=c.id
WHERE c.upgrade_hold ORDER BY c.id, a.id;
```

The old app could make a write before changing a pending row. Those
rows become `legacy_pending` and stay ineligible for both Apply and
Reject. The upgrade also flags conversations with missing or malformed
recorded results. Check all siblings, even those showing an existing
decision. A missing row cannot be reconstructed from this report.
Reconcile the original request with external evidence as described
above. Preserve private evidence before normal retention or explicit
deletion removes it. A hold does not extend the retention period.
There is no automatic release or supported reset. Use a separate
conversation for unrelated work.

For application rollback, drain and stop every new instance first. Keep
schema 0017 installed. Start the previous application with the assistant
disabled (unset `ANTHROPIC_API_KEY`). Check health and confirm assistant
routes are unavailable. Keep it disabled until the corrected version is
running. Never restore an older snapshot to make a card actionable.
Schema downgrade refuses held or unresolved work. A code rollback does
not reverse external changes or suspend normal retention.
