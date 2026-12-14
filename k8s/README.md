# auditlog on Kyma: 30 days of audit logs in Postgres

These manifests run three things in the `auditlog` namespace:

| Workload | What it does |
|---|---|
| `postgres` (StatefulSet) | Postgres 17 with a persistent volume. Only the auditlog pods may connect (NetworkPolicy) |
| `auditlog-sync` (Deployment, 1 replica) | Loads the last 30 days once, then every 5 minutes reads new records and drops days older than 30. Leaves out Kyverno's permission checks (see [Excluded records](#excluded-records)) |
| `auditlog-serve` (Deployment + Service) | The dashboard, reading from Postgres. It has **no login**, so it is not exposed outside the cluster |

## Before you start

- `kubectl` access to the cluster, with rights to create a namespace.
- The service binding of your `auditlog-management` service instance (`servicebinding.json`, see the main README).
- The image `ghcr.io/franchialan/kyma-audit-log:<version>`, published by the GitHub Actions workflow for every version tag. If the package is private, make it public in its GitHub settings, or add an `imagePullSecret`.

## Deploy

```bash
kubectl create namespace auditlog

# Audit Log Service credentials
kubectl -n auditlog create secret generic auditlog-binding \
  --from-file=servicebinding.json=/path/to/servicebinding.json

# Database password (generated, never committed)
kubectl -n auditlog create secret generic auditlog-db \
  --from-literal=password="$(openssl rand -hex 24)"

kubectl apply -k k8s/
```

Follow the initial load:

```bash
kubectl -n auditlog logs -f deploy/auditlog-sync
```

## Open the dashboard

```bash
kubectl -n auditlog port-forward svc/auditlog 8080:8080
```

Then open http://localhost:8080. While the initial load runs, the dashboard already works and shows a banner for the days that are not loaded yet; the newest days are loaded first.

Don't add an APIRule for the dashboard as it is: anyone who can reach it can read the audit logs. Exposing it needs authentication in front of it first.

## Sizing (measured)

Measured on a busy subaccount (about 15,000 records per hour, mostly Kubernetes API calls):

| | Per day | 30 days |
|---|---|---|
| Records read from the API | ~368,000 | ~11 million |
| Records stored (with the default exclusion) | ~89,000 | ~2.7 million |
| Database size (with the default exclusion) | ~0.34 GB | **~10 GB** |
| Database size (storing everything) | ~1.2 GB | ~36 GB |

About 62% of the space is the original record (compressed by Postgres), 23% the table rows with the extracted fields, and 15% the indexes. The volume requests **30Gi**: about three times the expected size, for growth and Postgres maintenance. **If you remove the exclusion, raise it to 100Gi** before applying. A volume can usually be grown later but not shrunk, so check your own volume after the first days:

```bash
kubectl -n auditlog exec postgres-0 -- psql -U auditlog -c "select pg_size_pretty(pg_database_size('auditlog'))"
```

**Initial load time:** the sync reads 6-hour chunks in parallel (`--concurrency`, default 3, within the API limit of 4–8 requests per second). Measured: 1,750 records per second with 3 readers (710 with one), so the first load of 30 days takes **about 1 hour 45 minutes** (excluded records are read too, then dropped). It resumes where it stopped if the pod restarts, and the newest days are loaded first, so the dashboard is useful long before it ends. Later runs only read the new minutes.

**Query speed** (measured on 30 days, 2.3 million records, Postgres with its default 128 MB of memory): one namespace's first page **35–100 ms**, sorted by user **0.3 s**, namespace counts for the whole range **0.4–0.6 s**, full-text search **60–300 ms**, CSV export of one namespace (28,000 records) **9 s**.

## Excluded records

`sync.yaml` sets `AUDITLOG_EXCLUDE` so the database doesn't store the permission checks (`selfsubjectaccessreviews`) of Kyverno's cleanup controller. It asks "may I delete this?" a few times per second, all day; these checks change nothing in the cluster, and on a busy subaccount they were **76% of all records**. With them the 30 days need about 36 GB instead of 10 GB.

- The rules are shown in the dashboard's status line, so nobody mistakes the database for the complete log.
- The records still exist in the Audit Log Service for its 90 days: `auditlog get` or the dashboard without a database read them from the API.
- Changing the rules applies to records synced from then on. Records already stored stay until their day is dropped by the retention.

Add your own rules separated by `;`. Each rule lists `field=value` conditions that must all match; `*` matches any text. Fields: `user`, `namespace`, `verb`, `resource`, `subresource`, `name`, `category`, `tenant`, `status`. To find the noisiest sources in your database:

```bash
kubectl -n auditlog exec postgres-0 -- psql -U auditlog -c "select username, verb, resource, count(*) from audit_records group by 1, 2, 3 order by 4 desc limit 10"
```

To store everything, delete the `AUDITLOG_EXCLUDE` entry from `sync.yaml` and raise the volume to 100Gi.

## Changing the retention

The database keeps **30 days**: enough for most investigations, while older audit logs (up to the 90 days of the Audit Log Service) are still available with `auditlog get` or the dashboard without a database, which read the API. The dashboard only offers the days the database keeps and says so for older dates.

To change it, set `AUDITLOG_RETENTION_DAYS` in `sync.yaml` and `serve.yaml` (1–90), resize the volume (about 0.34 GB per day with the exclusion, three times that as headroom), and apply again. Lowering it drops the older days at the next sync run; raising it loads the missing days. The dashboard follows the retention of the sync.

## Remove

```bash
kubectl delete -k k8s/
kubectl -n auditlog delete pvc data-postgres-0   # deletes the stored audit logs
kubectl delete namespace auditlog
```
