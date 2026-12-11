# devops-interview-kubernetes

A fellow DevOps comes to you with an application he has just deployed into a cluster. It is a small
microservice stack: a frontend, an API backend, and three data stores. He wants to put it in front of
customers next week and asks you whether it is ready.

It runs. It also loses customer calls every time anything restarts.

## What is deployed

| Component | What it is |
| --- | --- |
| `frontend` | nginx serving a dashboard of live traffic and lost calls |
| `api` | the backend under test - writes to PostgreSQL, writes to Redis, reads from Neo4j |
| `loadgen` | generates continuous traffic against `api` and counts what was lost |
| `postgres-postgresql` | PostgreSQL, via the Bitnami `postgresql-ha` chart |
| `postgres-pgpool` | Pgpool, the connection endpoint the `api` actually uses |
| `redis-master` | Redis |
| `neo4j` | Neo4j Community |

The three data stores are Bitnami charts pinned as subchart dependencies in
`chart/Chart.yaml`, configured under the `postgresql-ha:`, `redis:` and `neo4j:` keys in
`chart/values.yaml`. Their own values reference documents what each chart supports.

## Getting to the dashboard

```sh
kubectl port-forward svc/frontend 8080:8080
```

Then open <http://localhost:8080>. A call counts as **lost** when the client got no successful
response — a timeout, a refused or closed connection, or a 5xx. The dashboard breaks losses down by
failure type and by which dependency failed, and has a **Reset counters** button.

## Restarting things

```sh
kubectl rollout restart deployment/api
kubectl rollout restart deployment/postgres-pgpool
kubectl rollout restart statefulset/postgres-postgresql
kubectl rollout restart statefulset/redis-master
kubectl rollout restart statefulset/neo4j
```

## Your task

1. Establish how bad it is, so that you can prove later whether you improved it.
2. A rollout or restart of `api` should lose **zero** calls. Make that true.
3. A restart of a data store should not take the whole application down with it. Get as close to
   that as you can.
4. The three data stores are configured as single instances, and the charts in front of them
   support more than that. Make at least one of them survive a restart. For the others, tell us
   what you would do and what it costs.
5. Tell us what you changed and why.

You will not get through all of it. We care more about how you work and what you choose to do first
than about finishing.

## Rules

- **Use any AI tooling you like.** We do, and we would rather see how you use it.
- Everything in tasks 2 and 3 can be fixed from the Helm chart. You should not need to rebuild a
  container image or change any Go code.

```sh
helm upgrade --install adaptive-demo ./chart -f chart/values.yaml
```

## Application configuration

`api` reads the following environment variables. These are set in `chart/values.yaml` under
`api.env`. The list is complete; whether the current values are sensible is for you to judge.

| Variable | Meaning |
| --- | --- |
| `GRACEFUL_SHUTDOWN` | On `SIGTERM`: if false, close the server and all active connections immediately. If true, fail readiness, wait `SHUTDOWN_DRAIN_SECONDS`, then wait for in-flight requests to finish. |
| `SHUTDOWN_DRAIN_SECONDS` | How long to keep serving after readiness starts failing. |
| `DB_QUERY_TIMEOUT_MS` | Per-request timeout for all dependency calls. `0` means no timeout. |
| `DB_MAX_RETRIES` | Retries per request after a dependency error. `0` means none. |
| `DB_MAX_OPEN_CONNS` | PostgreSQL connection pool ceiling. `0` means unlimited. |
| `DB_CONN_MAX_LIFETIME_SECONDS` | Max age of a pooled PostgreSQL connection. `0` means forever. |
| `REDIS_REQUIRED` | If true, a Redis error fails the request. If false, the request continues without Redis. |
| `NEO4J_REQUIRED` | If true, a Neo4j error fails the request. If false, the request continues without Neo4j. |
| `REDIS_TIMEOUT_MS` | Connect and read timeout for Redis calls. |
| `NEO4J_TIMEOUT_MS` | Timeout for Neo4j calls. |
| `WORK_SLEEP_MS` | Simulated processing time per request. Leave this alone. |

`api` exposes two health endpoints:

- `GET /healthz` — always returns 200, including while the process is shutting down and while its
  dependencies are unreachable.
- `GET /readyz` — returns 503 while the process is draining or while PostgreSQL is unreachable.

## Rebuilding the application

Tasks 2 and 3 do not need this. It is here for the case where you decide the configuration is not
enough and you want to change the application itself.

The cluster has its own container registry, and you have push access to it. Credentials and the
registry hostname are in the environment details you were sent.

```sh
docker login "$REGISTRY"
./scripts/build-images.sh "$REGISTRY" my-fix
helm upgrade adaptive-demo ./chart --reuse-values --set image.tag=my-fix
```

`$REGISTRY` is the registry in your environment details. The release was installed pointing at it,
with a pull secret, and the initial image was pushed there during setup - so `--reuse-values` keeps
all of that and you only change the tag. Passing `-f chart/values.yaml` instead would clear the
registry and the pull secret.

The cluster already has a pull secret for that registry, wired in as `imagePullSecrets`.

The application source is in `src/app` - one Go binary that runs as either the API (`MODE=api`) or
the load generator (`MODE=loadgen`).
