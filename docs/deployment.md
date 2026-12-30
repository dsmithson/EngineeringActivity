# Deploying to Kubernetes

The Helm chart in [`helm/engineering-activity`](../helm/engineering-activity) installs:

| Component | Kind | Notes |
| --- | --- | --- |
| Web/API | Deployment + Service | Serves the dashboard and `/api/v1/*`; HTTP Basic auth from a Secret |
| Metrics | Service (`<release>-metrics`, port 9090) | Prometheus scrape target; never exposed through the Ingress |
| Collector | CronJob, `5 * * * *` in `Etc/UTC`, `concurrencyPolicy: Forbid` | Run-to-completion; exits nonzero when a source fails |
| Git mirror | PVC (40Gi, kept on uninstall) | Bare mirror of each collected repository |
| Migrations | Job `<release>-migrate-r<revision>` | Liquibase `update`, context filter `live` |
| Backfill | Optional Job | For example `--months 24`; also performs the first full mirror fetch |
| PostgreSQL 17.9 | Optional StatefulSet + PVC | Disable to use an existing database |
| Ingress | Optional | Host-based; TLS when a TLS Secret exists |
| ServiceMonitor | Optional | For the Prometheus Operator |

Start your values file from [`deploy/values.example.yaml`](../deploy/values.example.yaml) and keep
it in your own deployment repository. This repository deliberately holds no environment's values.

## How migrations are ordered

Migrations are an ordinary Job rather than a Helm `pre-install` hook. A hook runs before any
release resources exist, so on a first install it could not wait for the bundled PostgreSQL. Instead:

1. The migration Job's init container waits until PostgreSQL accepts TCP connections, then runs
   `liquibase update`. Its name includes the Helm revision, so each install or upgrade applies the
   changelog baked into that revision's `migrations` image.
2. The web Deployment, collector CronJob and backfill Job each have a `wait-for-schema` init
   container (the same image) that runs `liquibase status` until the database is up to date.
   Workloads never start against an older schema.
3. Liquibase's `DATABASECHANGELOGLOCK` serializes concurrent updates. If a migration fails, the
   Job fails, workloads stay in `Init`, and the previous web Pods keep serving.

The context filter is `live`. Development sample data is tagged `@dev-seed` and never runs in a
cluster. Do not set `migrations.contextFilter` to `dev-seed`.

### With Argo CD

Argo CD renders charts with `helm template`, where the release revision is always 1, so the
migration Job's name never changes. The Job therefore carries Argo `Sync` hook annotations with
`BeforeHookCreation`: Argo deletes and re-runs it on every sync, and Helm ignores the annotations.
Liquibase `update` is idempotent, so the extra runs are harmless.

Point the Application at `helm/engineering-activity` in this repository (a pinned revision or
`main`) and at your values file with a second, `ref: values` source. To adopt a release you first
installed by hand, set `helm.releaseName` to the existing release name, and keep `fullnameOverride`
and `nameOverride` matching what is running: Deployment and StatefulSet selectors are immutable.

## 1. Choose images

Each [release](https://github.com/dsmithson/EngineeringActivity/releases) publishes three public
`linux/amd64` images to GitHub Container Registry:

```yaml
images:
  registry: ghcr.io/dsmithson
  web:        {tag: "0.4.0"}   # engineering-activity-web
  collector:  {tag: "0.4.0"}   # engineering-activity-collector
  migrations: {tag: "0.4.0"}   # engineering-activity-migrations
```

Pin one exact version for all three; never `latest` or `main`. The chart refuses to render
without explicit tags. On a mixed-architecture cluster, add a `kubernetes.io/arch: amd64` node
selector to `web`, `collector` and `postgresql`.

To build your own instead (for example into a private registry), pass the version so the app can
report it:

```bash
v=$(cat VERSION)
for target in web collector migrations; do
  docker build --platform linux/amd64 --target $target --build-arg VERSION=$v     -t "registry.example.com/engineering/engineering-activity-$target:$v" .
done
```

How releases are cut: [releasing](releasing.md).

## 2. Namespace and Secrets

Secrets are created outside Helm and never committed.

```bash
kubectl create namespace activity
# The database password is interpolated into DATABASE_URL, so keep it URL-safe (hex is ideal).
kubectl -n activity create secret generic activity-secrets \
  --from-literal=database-password="$(openssl rand -hex 16)" \
  --from-literal=azure-devops-pat='<read-only PAT>' \
  --from-literal=dashboard-username='<user>' \
  --from-literal=dashboard-password='<password>'
```

Add a `docker-registry` Secret too if your registry is private, and list it in `images.pullSecrets`.

### Azure DevOps PAT

Create it at `https://dev.azure.com/<your-org>/_usersSettings/tokens`:

- **Organization:** only the one you collect (not "All accessible organizations").
- **Scopes:** Custom defined → **Code: Read** and **Work Items: Read**. Nothing else: Code Read
  covers repository metadata, pull requests and `git fetch` of the mirror; Work Items Read covers
  WIQL, revision history and workflow states.
- **Expiration:** the longest your policy allows; note the date. When it expires the collector
  fails with `error_class=auth` and `activity_sync_last_success_timestamp_seconds` stops advancing.

The collector reads exactly what the PAT's owner can read. Rotate the PAT with
`kubectl create secret … --dry-run=client -o yaml | kubectl apply -f -`; the next run picks it up.

For a throwaway install only, `secrets.create=true` renders a Secret from `secrets.values.*`
passed with `--set`. Never put real values in a file.

## 3. Install or upgrade

```bash
helm upgrade --install activity helm/engineering-activity -n activity -f my-values.yaml
kubectl -n activity get pods,jobs,cronjobs
kubectl -n activity logs job/activity-migrate-r1
```

Validate without touching a cluster:

```bash
helm lint helm/engineering-activity -f my-values.yaml
helm template activity helm/engineering-activity -n activity -f my-values.yaml
```

No local Helm? Run the pinned image, for example
`docker run --rm -v "$PWD:/repo" -v "$HOME/.kube:/root/.kube:ro" alpine/helm:3.16.2 upgrade …`.

Upgrades use the same command with new image tags. The new migration Job runs first and new web
Pods wait for it.

## 4. Initial history: backfill

The scheduled collector bootstraps the previous seven days automatically. For long-range
reporting, run the backfill Job. It shares the ReadWriteOnce mirror volume with the CronJob, so
suspend the CronJob while it runs:

```bash
helm upgrade activity helm/engineering-activity -n activity -f my-values.yaml \
  --set collector.suspend=true --set backfill.enabled=true --set backfill.months=24 --set backfill.id=1
kubectl -n activity logs -f job/activity-backfill-1
# When the Job completes, re-run the plain upgrade to resume the CronJob:
helm upgrade activity helm/engineering-activity -n activity -f my-values.yaml
```

The first backfill also clones the full mirror (a large monorepo can take hours). The Job allows
14 hours, and the collector stops 10 minutes earlier to record its outcome. To run it again, bump
`backfill.id`. A one-off scheduled-style run is
`kubectl create job --from=cronjob/activity-collector activity-manual-<n>`.

### Repository with the same name as the project

Versions up to 0.4.1 deleted the task checkpoint whenever they looked up a repository with the
same name as the project. Task history is still in the database, but its recorded coverage starts
only about a week back, so the dashboard shows older periods as before collection coverage. If this
applies to you, run the collector once after upgrading, with the hourly CronJob suspended
(`collector.suspend=true`), because only one of the two can run at a time:

```
--mode backfill --sources tasks --months 24
```

Use as many months as your original backfill, and resume the CronJob afterwards. The chart's
backfill Job also works, but it re-reads commits and pull requests too.

## 5. Seeding a cluster database from a local backfill

If you already ran a backfill locally (`compose.live.yaml`, see
[local development](local-development.md)), copying it avoids re-reading history from Azure DevOps.

```bash
# 1. Dump the local live database (data only; Liquibase creates the schema).
docker compose --env-file .env.live -f compose.yaml -f compose.live.yaml exec -T postgres \
  pg_dump -U activity -d activity --data-only --exclude-table=databasechangelog --exclude-table=databasechangeloglock -Fc > activity-live.dump
# 2. Install with the CronJob suspended so migrations create the schema but nothing collects yet.
helm upgrade --install activity helm/engineering-activity -n activity -f my-values.yaml --set collector.suspend=true
# 3. Restore into the bundled PostgreSQL. Pre-seeded rows such as the 'unassigned'/'unknown'
#    identities already exist; clear them and restore in one transaction.
kubectl -n activity exec -i activity-postgres-0 -- \
  sh -c 'psql -U activity -d activity -c "DELETE FROM identities"; pg_restore -U activity -d activity --data-only --disable-triggers --single-transaction' < activity-live.dump
# 4. Resume hourly collection from the restored watermarks.
helm upgrade activity helm/engineering-activity -n activity -f my-values.yaml
```

Both databases must be at the same changelog version: run the same image tag locally before dumping.

## 6. Checking sync health

- **Collector logs** are JSON lines: `kubectl -n activity logs job/<job>`. Each source logs
  `outcome`, `window_start`/`window_end`, `fetched`/`inserted`/`updated`/`unchanged`,
  `unknown_stats`, `requests`/`retries`/`throttles` and a bounded `error_class` (`auth`, `throttled`, `git`,
  `database`, `config`, …). No tokens or payloads are logged.
- **Status API:** `kubectl -n activity port-forward svc/activity-web 8080:80`, then
  `GET /api/v1/status` (Basic auth): per-source watermark, coverage start, last success and outcome.
- **Metrics** (cluster-internal): `kubectl -n activity port-forward svc/activity-metrics 9090`,
  then `GET /metrics`. Collector values come from summaries persisted in PostgreSQL, so they
  survive the batch Pod exiting.

The work item snapshot is collected only by runs that name it: `--sources work_items`. Without
`--sources`, a run collects commits, pull requests and tasks. Only one run refreshes the snapshot
at a time; another records the outcome `skipped` and does not fail. `activity_collection_runs_total` and `activity_collection_last_run_*`
leave out snapshot-only runs, which appear under `source="work_items"` in the per-source metrics.

A snapshot run normally reads only what changed. Once a day it reads every item, which also finds
deleted and moved ones; `--mode reconcile --sources work_items` does this on demand. It also reads
every item when iterations were added, renamed, moved or removed.

- **Adding a type to `BOARD_WORK_ITEM_TYPES`:** run `--mode reconcile --sources work_items` once.
  Until then, only items of the new type that change appear.
- **Renamed or moved area paths:** Azure DevOps does not report the affected items as changed, so
  they can show the old path for up to 24 hours (`RECONCILE_EVERY`). Reconcile to update them now.
- **Error class `mass_deletion`:** a full read found that more than `BOARD_MAX_GONE_PERCENT` (20)
  percent of the items, and at least 20 of them, are no longer returned, or that the project lists
  none at all. Nothing was written. Usually the credential lost access to part of the project, so
  check that first. If the items really are gone, for example after removing a type from
  `BOARD_WORK_ITEM_TYPES`, run once with
  `--mode reconcile --sources work_items --confirm-mass-deletion`.

  The daily full read stays due after a refusal, so every later scheduled run tries it again and is
  refused too, until access returns or someone confirms. **The board stops updating until then.**
  That is deliberate: old data is better than a board that has quietly lost items. You can
  recognize it by failed `work_items` runs with this error class, a watermark that no longer moves,
  and a log message with the number of items.

  The check covers full reads only. It does not catch items that disappear in the normal runs
  between them, or access that is lost gradually, a little under the limit each day. Alert on an
  unusually high `gone` count in the logs as well.
- **Error class `quality_rules`:** a data-quality rule failed, or a statement ran longer than 30
  seconds. The work items were saved and collection continues, but the findings are from the last
  successful evaluation. The run is recorded as `partial` and exits nonzero, while the source stays
  `success` with this error class. The log names the rule.

The number of items marked gone is logged as `gone`, and is also included in `updated`.

The collector refreshes statistics on the snapshot tables, which needs their owner (the role that
runs the migrations) or the `MAINTAIN` privilege. The chart uses `database.user` for both. If you
run the collector as another role, grant it `MAINTAIN` on `work_item_snapshot` and
`work_item_tags`; the collector logs a warning when the tables have no statistics.

Useful alerts:

```promql
activity_exporter_up == 0                                         # web cannot read PostgreSQL
time() - activity_sync_last_success_timestamp_seconds > 3 * 3600  # a source stopped syncing
activity_sync_last_outcome{outcome="failed"} == 1
increase(activity_source_throttles_total[1h]) > 20
```

### Time zone of the current sprint

`board.timeZone` (`BOARD_TIME_ZONE`, default `UTC`) is the IANA zone, for example `America/Denver`,
whose calendar date decides the current sprint. With UTC, a team at UTC-7 sees the next sprint from
5 pm on the last day of the current one. The chart passes the value to the web server and to every
collector Pod. **If you run either outside the chart, set the same value for both**; otherwise the
board and its data quality page can disagree about the current sprint. An unknown name stops both at
startup with an error that names the setting.

The API uses a new value as soon as the web Pod restarts, the quality findings after the next
`work_items` run. The setting is unrelated to `collector.timeZone`, which is for the CronJob
schedule, and to the time zone selector on the activity page.

## 7. Prometheus scraping

With the Prometheus Operator (for example kube-prometheus-stack), set
`monitoring.serviceMonitor.enabled=true`; add `monitoring.serviceMonitor.labels` if your
Prometheus selects ServiceMonitors by label. The metrics Service also carries `prometheus.io/*`
annotations for annotation-based setups.

The metrics endpoint has no authentication. It exposes only operational aggregates; labels are
limited to source, repository name, outcome, route and status class, never people, PRs, SHAs or
run ids. It is reachable only inside the cluster.

## 8. Volumes, retention and backups

- **Prefer block storage for PostgreSQL.** Databases on NFS are prone to corruption.
- **Check your storage class's reclaim policy.** With `Delete`, deleting a PVC destroys its volume.
  The chart leaves both PVCs in place on uninstall; never delete them in a routine reinstall.
- **PostgreSQL PVC** (`data-<release>-postgres-0`) is kept by the StatefulSet on uninstall.
- **Git mirror PVC** has `helm.sh/resource-policy: keep`. It is a cache: losing it costs a re-clone.
- **A PVC is not a backup.** Schedule a logical backup, for example a nightly:

  ```bash
  kubectl -n activity exec activity-postgres-0 -- pg_dump -U activity -d activity -Fc > activity-$(date +%Y%m%d).dump
  ```

  Restore into an empty chart-created database with `pg_restore --clean --if-exists -d activity`,
  then let the collector catch up. Facts can be re-collected from Azure DevOps, except history it
  no longer exposes (deleted branches and work items).

## 9. Using an existing PostgreSQL server

```yaml
postgresql:
  enabled: false
database:
  host: postgres.example.internal
  port: 5432
  name: activity
  user: activity
  sslmode: require
```

Create the database and an owner role first. Liquibase creates all tables, plus a
`dashboard_read` NOLOGIN role for read-only report users. The Secret's `database-password` is
that user's password.

## Values reference (most used)

| Key | Default | Purpose |
| --- | --- | --- |
| `images.registry`, `images.*.repository/tag`, `images.pullSecrets` | none / required tags | `ghcr.io/dsmithson` and a release version, or your own registry |
| `secrets.existingSecret`, `secrets.keys.*` | `activity-secrets` | Secret name and key names |
| `azureDevOps.organization/project/repositories` | required | Collection scope |
| `azureDevOps.workItemTypes/completionStates` | `[Task]` / QA build, ready to test, closed | What counts as a completed task |
| `web.branding.*` | Engineering / Activity / Your repositories | Header and footer text and link |
| `postgresql.enabled`, `postgresql.storage.*` | `true`, 10Gi | Bundled database |
| `database.*` | `activity` / 5432 / `disable` | Connection settings |
| `board.timeZone` | `UTC` | Zone that decides the current sprint, for web and collector |
| `collector.schedule/timeZone/suspend` | `5 * * * *` / `Etc/UTC` / false | CronJob |
| `collector.overlap/bootstrap/reconcileEvery/reconcileWindow` | 2h / 168h / 24h / 168h | Window planning |
| `collector.mirror.*` | 40Gi RWO, kept | Git mirror volume |
| `backfill.enabled/months/id` | false / 24 / "1" | Historical Job |
| `ingress.*` | disabled | Host, class, TLS Secret |
| `web.auth.enabled` | true | Basic auth (disable only behind an authenticating ingress) |
| `monitoring.serviceMonitor.enabled`, `monitoring.annotations` | false / true | Scrape configuration |
| `migrations.contextFilter` | `live` | Never `dev-seed` |
| `fullnameOverride`, `nameOverride` | empty | Resource names and the `app.kubernetes.io/name` label |
