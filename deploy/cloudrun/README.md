# Cloud Run deployment templates

These files are templates, not live infrastructure. Replace every
`REPLACE_*` placeholder before use, keep secrets in Secret Manager, and
run the production checklist in `docs/production-deployment-runbook.md`
before exposing the service.

## Image

Build and publish the image with your normal Artifact Registry path:

```bash
gcloud builds submit \
  --tag REPLACE_REGION-docker.pkg.dev/REPLACE_PROJECT_ID/hr-dashboard/hr-dashboard:REPLACE_TAG
```

The image contains both:

- `/app/hr_dashboard_server` as the default entrypoint.
- `/app/hr_dashboard_migrate` plus `/app/migrations` for the migration job.

## IAM prerequisites

Create two dedicated service accounts:

```bash
gcloud iam service-accounts create hr-dashboard-run \
  --display-name='HR dashboard runtime'

gcloud iam service-accounts create hr-dashboard-migrate \
  --display-name='HR dashboard migrations'
```

Grant both service accounts the platform access they need:

```bash
for SA in hr-dashboard-run hr-dashboard-migrate; do
  gcloud projects add-iam-policy-binding REPLACE_PROJECT_ID \
    --member="serviceAccount:${SA}@REPLACE_PROJECT_ID.iam.gserviceaccount.com" \
    --role=roles/cloudsql.client
done
```

`roles/cloudsql.client` is required when connecting through Cloud SQL's
Cloud Run integration or connector path. This template also uses Direct
VPC egress to a private database address, so the VPC/subnet and Cloud SQL
private IP/private services access must be configured before deploy.

Grant Secret Manager access at the secret level. Runtime secrets go only
to the runtime service account:

```bash
for SECRET in \
  hr-dashboard-app-database-url \
  hr-dashboard-pulse-responder-database-url \
  hr-dashboard-coaching-note-key \
  hr-dashboard-google-oauth-client-id \
  hr-dashboard-google-oauth-client-secret \
  hr-dashboard-smtp-host \
  hr-dashboard-smtp-username \
  hr-dashboard-smtp-password \
  hr-dashboard-smtp-from-addr
do
  gcloud secrets add-iam-policy-binding "$SECRET" \
    --member=serviceAccount:hr-dashboard-run@REPLACE_PROJECT_ID.iam.gserviceaccount.com \
    --role=roles/secretmanager.secretAccessor
done
```

Migration secrets go only to the migration service account:

```bash
for SECRET in \
  hr-dashboard-migration-database-url \
  hr-dashboard-app-role-password \
  hr-dashboard-pulse-responder-role-password
do
  gcloud secrets add-iam-policy-binding "$SECRET" \
    --member=serviceAccount:hr-dashboard-migrate@REPLACE_PROJECT_ID.iam.gserviceaccount.com \
    --role=roles/secretmanager.secretAccessor
done
```

Check that no role-password secret version is empty before migration:

```bash
for SECRET in hr-dashboard-app-role-password hr-dashboard-pulse-responder-role-password; do
  test -n "$(gcloud secrets versions access latest --secret "$SECRET")"
done
```

## Migrations

Create or update the migration job, then execute it once:

```bash
gcloud run jobs replace deploy/cloudrun/migrate-job.yaml --region REPLACE_REGION
gcloud run jobs execute hr-dashboard-migrate --region REPLACE_REGION --wait
```

The job connects over Direct VPC to the private database address held in
the `hr-dashboard-migration-database-url` secret. It also needs the
role-password secrets consumed by migration placeholders.

## Service

Create or update the service from the template. The template carries
`run.googleapis.com/iap-enabled: "true"` so a declarative replace keeps
the IAP bit enabled:

```bash
gcloud run services replace deploy/cloudrun/service.yaml --region REPLACE_REGION
```

Still run the explicit IAP update after the first deploy and after any
major reconcile; it is idempotent and keeps the intent visible in the
operator log:

```bash
gcloud run services update hr-dashboard \
  --region REPLACE_REGION \
  --no-allow-unauthenticated \
  --iap
```

Grant the IAP service agent permission to invoke the Cloud Run service:

```bash
gcloud run services add-iam-policy-binding hr-dashboard \
  --region=REPLACE_REGION \
  --member=serviceAccount:service-REPLACE_PROJECT_NUMBER@gcp-sa-iap.iam.gserviceaccount.com \
  --role=roles/run.invoker
```

Grant IAP access to a narrow `offsite.com` Workspace group rather than
every individual contractor:

```bash
gcloud iap web add-iam-policy-binding \
  --member=group:REPLACE_CONTRACTOR_GROUP@offsite.com \
  --role=roles/iap.httpsResourceAccessor \
  --region=REPLACE_REGION \
  --resource-type=cloud-run \
  --service=hr-dashboard
```

For routine image-only updates, prefer a partial deploy that preserves
the existing service settings:

```bash
gcloud run deploy hr-dashboard \
  --region=REPLACE_REGION \
  --image=REPLACE_REGION-docker.pkg.dev/REPLACE_PROJECT_ID/hr-dashboard/hr-dashboard:REPLACE_TAG \
  --no-allow-unauthenticated \
  --iap
```

After every deploy, verify that Cloud Run still reports IAP enabled and
that anonymous traffic does not reach the app:

```bash
gcloud run services describe hr-dashboard --region=REPLACE_REGION
# Output must contain: Iap Enabled: true

curl -i https://REPLACE_STABLE_HOST/healthz
# Must not return the app's 200 {"status":"ok"} response without IAP auth.
```

## Profile photos

`service.yaml` mounts a private GCS bucket at `HR_DASHBOARD_UPLOAD_DIR`
(`/var/hr-dashboard/uploads`) via GCS FUSE, so uploaded photos survive
restarts and redeploys (Cloud Run's local filesystem is in-memory and
ephemeral — launching without this silently breaks every avatar on the
next redeploy). Create the bucket and grant the runtime service account
object read/write **before** deploying:

```bash
gcloud storage buckets create gs://REPLACE_PRIVATE_PROFILE_PHOTO_BUCKET \
  --location=REPLACE_REGION \
  --uniform-bucket-level-access \
  --public-access-prevention

gcloud storage buckets add-iam-policy-binding gs://REPLACE_PRIVATE_PROFILE_PHOTO_BUCKET \
  --member=serviceAccount:hr-dashboard-run@REPLACE_PROJECT_ID.iam.gserviceaccount.com \
  --role=roles/storage.objectUser
```

`roles/storage.objectUser` is read+write on objects (least privilege for
this use). The mount relies on the gen2 execution environment, already set
in `service.yaml`. To defer object storage instead, delete the `volumes` +
`volumeMounts` blocks from `service.yaml` and disable the upload affordance
in the profile editor — but do **not** launch on the in-memory filesystem.
