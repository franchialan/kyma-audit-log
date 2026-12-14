# auditlog on Kyma: 90 days of audit logs in Postgres

These manifests run three things in the `auditlog` namespace:

| Workload | What it does |
|---|---|
| `postgres` (StatefulSet) | Postgres 17 with a persistent volume. Only the auditlog pods may connect (NetworkPolicy) |
| `auditlog-sync` (Deployment, 1 replica) | Loads the last 90 days once, then every 5 minutes reads new records and drops days older than 90 |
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

| | Per day | 90 days |
|---|---|---|
| Records | ~362,000 | ~33 million |
| Database size | ~1.2 GB | ~106 GB |

About 62% of the space is the original record (compressed by Postgres), 23% the table rows with the extracted fields, and 15% the indexes. The volume requests **250Gi**, which leaves room for growth and for Postgres maintenance. A volume can usually be grown later but not shrunk, so check your own volume after the first days:

```bash
kubectl -n auditlog exec postgres-0 -- psql -U auditlog -c "select pg_size_pretty(pg_database_size('auditlog'))"
```

**Initial load time:** the sync reads 6-hour chunks in parallel (`--concurrency`, default 3, within the API limit of 4–8 requests per second). Measured: 1,750 records per second with 3 readers (710 with one), so the first load of 90 days takes **about 5 hours**. It resumes where it stopped if the pod restarts, and the newest days are loaded first, so the dashboard is useful long before it ends. Later runs only read the new minutes.

## Changing the retention

Set `AUDITLOG_RETENTION_DAYS` in `sync.yaml` (1–90) and apply again. Lowering it drops the older days at the next sync run; raising it loads the missing days.

## Remove

```bash
kubectl delete -k k8s/
kubectl -n auditlog delete pvc data-postgres-0   # deletes the stored audit logs
kubectl delete namespace auditlog
```
