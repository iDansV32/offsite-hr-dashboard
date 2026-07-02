# Production deployment runbook — contractor-reachable hosting

_Goal: put the HR dashboard at a stable HTTPS URL that `offsite.com`
contractors can reach (accept invites, edit profile, respond to
pulses), without exposing real HR data unsafely._

This is a **P0** change (real PII, public exposure, auth boundary).
Work top to bottom; do not skip the bootstrap (§3) or the rollback
plan (§7).

---

## 0. Preconditions (all confirmed before starting)

- [x] Contractors have `offsite.com` Google Workspace accounts. The app
      locks sign-in to `GOOGLE_OAUTH_HOSTED_DOMAIN=offsite.com` and the
      invite service refuses non-`@offsite.com` emails. **Do not relax
      either** — that turns a tight boundary into "any Google account."
- [x] The current local DB (~2,510 test records) is disposable. It is
      **not** what goes to production — production gets a fresh DB (§2).
- [ ] Governance gate (§8) acknowledged: fine while coaching notes are
      empty/minimal; the bar rises the moment leads write real notes.

---

## 1. Recommended stack (boring, single-vendor, native identity)

You're already a Google Workspace org, so the fewest moving parts is
all-Google:

| Layer | Choice | Why |
|---|---|---|
| Identity proxy (in front) | **Google IAP**, restricted to `offsite.com` | Second auth gate *before* traffic reaches the app; reuses your Workspace + IAM admin. |
| App host | **Cloud Run**, min/max instances = **1** | Managed TLS, no servers. Single replica is mandatory (see §1.1). |
| Database | **Cloud SQL for Postgres**, private IP, automated backups, PITR | Managed, encrypted at rest, not internet-reachable. |
| Secrets | **Secret Manager** | `HR_COACHING_NOTE_KEY` + DB URLs + OAuth/SMTP creds never live in a file. |

**Drop-in alternative for the proxy layer:** Cloudflare Access +
Cloudflare Tunnel (offsite.com policy) in front of any host. Same idea,
different vendor. Everything below (§2–§8) is identical regardless of
host.

### 1.1 Single replica is mandatory

The rate limiter and the Fireflies scheduler are in-memory /
single-instance by design (README "CSRF & rate limiting"; design §9 in
`M3.7-automatic-fireflies-sync-design.md`). Run **exactly one** app
replica until a shared rate-limit store is added. Do not autoscale.

---

## 2. Provision the database (fresh — never lift-and-shift local)

1. Create the Cloud SQL Postgres instance, **private IP only**, backups
   + point-in-time recovery on.
2. Provision the three Postgres roles the app expects — migration role
   (owns tables, `CREATEROLE`), `hr_dashboard_app` (`NOBYPASSRLS`, owns
   nothing), `hr_dashboard_audit` (`NOLOGIN`). Bootstrapped by
   `init/01_create_migration_role.sql` + versioned migrations. No role
   may have `BYPASSRLS`.
3. Apply migrations with the **migration** role, or the Cloud Run
   migration job template in `deploy/cloudrun/migrate-job.yaml`:
   ```bash
   DATABASE_URL='postgres://hr_dashboard_migration:…@<private-host>/hr' \
     ./bin/hr_dashboard_migrate
   ```
4. **Do NOT run `make seed`.** It refuses to run when `HR_ENV` is
   `production`/`prod` (`cmd/hr_dashboard_seed/main.go:64`) — by design.
5. ⚠️ **Know which non-human rows migrations create.**
   `migrations/018_meetings.sql` and `migrations/020_pulse.sql` insert
   service principals (`Fireflies Sync Service`, `Pulse Token Verifier`)
   and pulse templates. Those are operational rows, not demo contractors.
   Before trusting the prod DB, confirm the only human rows are the §3
   inactive grantor + active lead, and no contractors exist until they are
   invited:
   ```sql
   SELECT id, role, display_name, email FROM people ORDER BY created_at;
   ```

---

## 3. Bootstrap the first lead/admin (critical — easy to miss)

OAuth **never auto-creates people**. A Google login only succeeds if a
matching `people` row already exists:

- Returning user → `LookupBySubject`.
- First login → `LinkByEmail`, which **only matches `auth_active=true`**
  rows (`internal/auth/stores.go:229`).
- Invitee → `PendingInviteClaim`, which matches the `auth_active=false`
  row the invite created.
- Otherwise → neutral deny.

Since seed is blocked in prod, the **first** lead/admin has no row and
therefore no way in. The active human row must look like this:

```sql
-- One-off bootstrap. Use the operator's REAL offsite.com email.
INSERT INTO people (role, display_name, identity_source, auth_active, email)
VALUES ('lead', 'Madison Crane', 'google_workspace', true, 'madison@offsite.com');
```

The `invite_manager` capability that lets her onboard everyone else must
be granted by a separate admin row — the DB forbids self-grants. Use the
template in `deploy/sql/bootstrap_first_operator.sql` instead of typing
the row inserts by hand. It creates one inactive admin grantor row, one
active lead row, and one capability grant in a single transaction:

```bash
psql "$DATABASE_URL" \
  -v bootstrap_lead_email='madison@offsite.com' \
  -v bootstrap_lead_name='Madison Crane' \
  -f deploy/sql/bootstrap_first_operator.sql
```

After this, **every other person enters through the in-app invite
flow** — no more manual inserts.

---

## 4. Environment / secrets contract

These map to the production boot invariants in `AGENTS.md` (the server
**refuses to boot** if any fail under `HR_ENV=production`).

| Var | Value | Notes |
|---|---|---|
| `HR_ENV` | `production` | Forces Secure cookies + JSON logs; blocks dev-auth + seed. |
| `HR_DASHBOARD_ADDR` | `0.0.0.0:8080` | Must be explicit. Binding `0.0.0.0` is safe **because** IAP/Cloud Run fronts it — the container is not directly internet-exposed. Match Cloud Run's port. |
| `HR_DASHBOARD_PUBLIC_URL` | `https://<stable-host>` | Baked into invite/pulse email links at send time. |
| `DEV_AUTH_ENABLED` | unset / `false` | Must be off. Server refuses to boot otherwise. |
| `HR_COACHING_NOTE_KEY` | strong secret, ≥16 chars | **Decrypts coaching notes.** From Secret Manager. Not the `.env.example` default. Losing it = losing the data (see §7). |
| `APP_DATABASE_URL` | app-role URL | Must not be the `app_dev_password` default; must not target `@localhost`/`@127.0.0.1`. |
| `PULSE_RESPONDER_DATABASE_URL` | pulse-responder role URL | Required for contractor pulse submissions. The server probes this pool for unsafe query logging too. |
| `DATABASE_URL` | migration-role URL | Only needed at migrate time — **omit from the running server's env**. If present, must not use the `migration_dev_password` default. |
| `GOOGLE_OAUTH_CLIENT_ID` / `_SECRET` | from Google Cloud console | Full OAuth required in prod. |
| `GOOGLE_OAUTH_REDIRECT_URL` | `https://<stable-host>/auth/callback` | Must exactly match the URI registered on the OAuth client. |
| `GOOGLE_OAUTH_HOSTED_DOMAIN` | `offsite.com` | Required in prod. Restricts sign-in to the org. |
| `SMTP_HOST/PORT/USERNAME/PASSWORD/FROM_ADDR` | real provider | Needed — invites + pulses send real email. `SMTP_REQUIRE_TLS=true`. |

> **Bulk-send latency ceiling (REL-003).** Bulk invite and team-pulse sends
> are sequential on the single replica, and each SMTP conversation is
> bounded at 60s after dial (15s dial timeout on top). Worst case for a
> batch of N recipients against a stalled provider is therefore ~N×75s of
> failed deliveries — visible as `status='failed'` rows with the retry
> path intact, not a hung server. If a provider incident makes this
> common, retry the failed rows after the incident rather than resending
> the batch.
| `HR_FIREFLIES_API_KEY`, `KIMI_API_KEY`, … | **leave unset** initially | Smaller attack surface. Turn on AI/Fireflies later, deliberately. |

---

## 5. Deploy

1. Build the container image (`Dockerfile`) and publish it to Artifact
   Registry.
2. Apply migrations using `deploy/cloudrun/migrate-job.yaml`.
3. Grant platform IAM from `deploy/cloudrun/README.md`: runtime and
   migration service accounts get their specific Secret Manager secrets,
   Cloud SQL connectivity, and the IAP service agent gets
   `roles/run.invoker`.
4. Wire env from Secret Manager; deploy to Cloud Run with
   **min=max=1** instance using `deploy/cloudrun/service.yaml`. The
   template includes `run.googleapis.com/iap-enabled: "true"`.
5. Enable/confirm **IAP** on the service, allow group = all `offsite.com`
   users (or a tighter group). This is the outer auth gate.
6. Map the stable hostname; set `HR_DASHBOARD_PUBLIC_URL` +
   `GOOGLE_OAUTH_REDIRECT_URL` to it and register that exact redirect
   URI on the Google OAuth client.
7. Create the private profile-photo bucket and grant the runtime service
   account object read/write before the first deploy. The service template
   mounts that bucket at `HR_DASHBOARD_UPLOAD_DIR` with GCS FUSE; Cloud
   Run's container filesystem is not durable enough for HR profile photos.

---

## 6. Smoke test — done = behavior observed, not "it deployed"

- [ ] `GET /healthz` → 200; `GET /readyz` → 200 (DB reachable).
- [ ] After **every deploy**, `gcloud run services describe hr-dashboard
      --region=<region>` contains `Iap Enabled: true`.
- [ ] Hit the app URL unauthenticated → **IAP** challenges you before
      the app is reached. An anonymous `curl -i https://<host>/healthz`
      must not return the app's `200 {"status":"ok"}` response.
- [ ] Sign in as the §3 bootstrapped lead via Google → lands on the
      lead dashboard.
- [ ] **Dev-auth is dead:** `curl https://<host>/api/me -H
      'X-Dev-Actor-Id: 5eed1ead-0000-0000-0000-000000000001'` must
      **not** authenticate (401/redirect), proving the header path is
      off in prod.
- [ ] Send a test invite to a real `offsite.com` inbox → claim it in a
      second account → confirm `account_invites.status='claimed'` and
      `people.auth_active=true` for that invitee.
- [ ] Confirm logs are JSON and **body-blind** (no tokens, no
      `X-CSRF-Token`, no PII in log lines).

---

## 7. Rollback / take-offline

- **Take offline fast:** disable the IAP-protected service (or delete
  the Cloudflare Access app / stop the tunnel), or set Cloud Run
  instances to 0. Either cuts all access immediately.
- **Roll back the app:** redeploy the previous image revision.
- **Database recovery:** restore from automated backup / PITR. **Test a
  restore before launch, including decryption** — a backup you can't
  decrypt with `HR_COACHING_NOTE_KEY` is not a backup
  (`M2-checkpoint.md` #9). Store the key in two safe places.

---

## 8. Governance gate — before real coaching notes

The trust loop (audited reads/writes, encryption at rest, RLS,
uniform-404) is strong, but `M2-checkpoint.md` lists what's still owed
before storing real, subjective coaching observations on people:

- **#7 Key management** — `HR_COACHING_NOTE_KEY` in KMS + a rotation plan.
- **#8 Audit export** — append-only sink outside the app DB.
- **#9 Backup + restore drill** including the key (see §7).
- **#1–5 Policy paper** — DPIA, retention enforcement, subject-access,
  right-to-erasure.

Contractors editing profiles + answering pulses is lower-stakes and OK
to launch. The governance items become **blocking** the moment leads
start writing real coaching notes — gate that feature behind them.
