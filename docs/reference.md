# Reference

## Configuration

| Variable | Purpose |
| --- | --- |
| `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OPENAI_MODEL` | Chat endpoint. Ollama: `http://localhost:11434/v1`, key `ollama`. `OPENAI_MODEL=none` turns chat off: `POST /api/chat/stream` answers 503, the chat page says so, and the terminal chat can't start (run with `-serve`). Search, MCP and push need only the embedding model. An empty value means the default model. |
| `CHAT_MODEL` | Read by the compose file only, as the app's `OPENAI_MODEL` and the chat model to download (default `gemma3`, 3.4 GB). `CHAT_MODEL=none` gives a search-only server that downloads only `nomic-embed-text` (274 MB). A separate name, so an `OPENAI_MODEL` line in `.env` for `go run` doesn't change the container. |
| `EMBEDDING_BASE_URL`, `EMBEDDING_API_KEY`, `EMBEDDING_MODEL` | Embedding endpoint; defaults to the chat endpoint. |
| `EMBEDDING_DIM` | Must match the embedding model (768 for `nomic-embed-text`). Fixed into the schema on first run; a later start with another value stops with an error that names both. |
| `EMBEDDING_QUERY_PREFIX`, `EMBEDDING_DOCUMENT_PREFIX` | Text prepended before embedding (default none; see the [prefix experiment](experiments.md#experiment-embedding-task-prefixes-no-significant-gain-not-shipped)). |
| `RETRIEVAL_MIN_SCORE` | Similarity floor on the best retrieved chunk: below it the question counts as out of scope (default 0.55, 0 disables). |
| `DATABASE_URL`, `POSTGRES_PASSWORD`, `POSTGRES_PORT` | App database; the compose file reads the password and publishes Postgres on `127.0.0.1:${POSTGRES_PORT:-5432}`. Change the port (and `DATABASE_URL`) if a local Postgres already uses 5432. |
| `EVAL_DATABASE_URL` | Eval database (truncated on every run). |
| `SYSTEM_PROMPT_FILE` | System prompt, default `prompts/system-custom.md`. |
| `INGEST_DIR`, `PROCESSED_DIR`, `IMAGES_DIR` | Watched folder, archive folder, uploaded images. A text file dropped in `INGEST_DIR` is queued for indexing, then moved to `PROCESSED_DIR`; a file the queue did not take (unsupported, unreadable, `@` in its name, or a database error) stays where it is. |
| `SEED_DIR` | Folder queued for indexing at startup, for example `./corpus`. Its files are not moved. The queue skips a file already indexed with the same embedding scheme and the same content (SHA-256), so a restart only embeds what changed; the startup line `seeded` counts `queued`, `unchanged` and `failed` files. The files make up the `SEED_PROJECT` project. Subfolders are ignored. Must differ from `INGEST_DIR`. Default empty (off). |
| `SEED_PROJECT` | The project the seed fills, created if missing; the eval searches it too. When every file was queued, the project becomes exactly the seeded files, so a file removed from `SEED_DIR` leaves it. When a file failed, the project keeps its old files (a `WARN` line says so) and the next start tries again. Same name rules as other projects. Default `std`. |
| `HTTP_ADDR` | Web server address (default `127.0.0.1:8080`). |
| `RAG_MODE` | `repl` (default): terminal chat plus the web server and watcher. `serve`: only the web server and watcher, until SIGINT or SIGTERM; the process exits with an error if the server cannot listen. The `-serve` flag does the same. `worker`: only the index workers and, with `METRICS_ADDR`, the metrics server: no web server, watcher, seed or REPL. It needs `DATABASE_URL` and `INDEX_WORKERS` of 1 or more, and exits with an error if the database can't be opened. The `-worker` flag does the same (with `-serve` it is a usage error). See [Scaling indexing](#scaling-indexing). |
| `VISION_MODEL` | Optional model for `/api/caption`. |
| `PUBLIC_READ` | `true` (or `1`) opens the read routes (chat, source status, images) to requests without a key on a non-loopback bind. Anything else, a typo included, keeps them closed. Write and admin routes always need a key there. Default off; the compose file turns it on unless the environment or `.env` sets `PUBLIC_READ=false`. Do that before pushing private docs (see [Access rules](#access-rules)). |
| `CHAT_TIMEOUT` | Limit for one chat request, retrieval plus the streamed answer (Go duration, default `120s`). It also bounds one search, over `/v1/search` or MCP. The query rewrite has its own 15 s limit and then falls back to the last user message. |
| `RATE_LIMIT_PER_MIN` | Requests per minute over every `/api`, `/v1` and `/mcp` route together (default 30; 429 when exceeded), counted per key when a valid key is sent and per client IP otherwise. The IP is the TCP peer address, so behind a reverse proxy all requests without a key share the proxy's budget. |
| `LOG_LEVEL` | `debug`, `info` (default), `warn` or `error`. See [Logs](#logs). |
| `METRICS_ADDR` | Address of a second listener that serves only `/metrics` (Prometheus format), for example `127.0.0.1:9090`. Must use another port than `HTTP_ADDR`. Default empty (off). The compose file sets `0.0.0.0:9090` without publishing it. See [Metrics](#metrics). |
| `INDEX_WORKERS` | Index jobs this process runs at once (default 1). Each worker chunks and embeds one source at a time; with a CPU embedding model more workers mostly compete for the same cores. `0` runs no workers in this process: set it on the API process when `worker` replicas do the indexing. See [Database](#database). |

Changing the embedding model or dimension requires a fresh table: `docker compose down -v` (this deletes the local database volume) and re-ingest. Changing the document prefix only needs a re-ingest; the app logs a warning at startup when stored chunks were embedded differently.

## Database

The schema is versioned SQL in `db/migrations/`, embedded in the binary. At startup the app applies the files the database doesn't have yet, each in one transaction together with its row in `schema_migrations`, under a Postgres advisory lock, so replicas that start at the same time take turns. A database created before migrations existed is adopted in place: migration 1 only creates what is missing. If the database is at a newer version than the binary (after a rollback), the app refuses to start; run the newer release. Migrations only go forward: a mistake is fixed by a new migration.

Tables:

- `documents`: one row per chunk: text, JSONB metadata (`source`, `embed_scheme`, `content_sha256`, ...) and the embedding. `source_id` links the chunk to its `sources` row (deleting the source deletes its chunks); it is empty for images, which are indexed without the queue.
- `sources`: one row per indexed document (a corpus file, an upload or a pushed package), by unique `name`. `module_path`, `module_version` and `package_path` are set for a pushed package and empty for the rest. `raw_text` keeps the text, so a new embedding model can re-index it without the original file. `content_sha256` (hex SHA-256 of the text) is the version wanted; `embed_scheme`, `chunks` and `indexed_at` describe the stored chunks. `status` is `queued`, `indexed` or `failed`, with `last_error`.
- `projects` and `project_sources`: a project is a named set of sources (a team's dependencies, or the standard library). A source can be in many projects; its chunks are stored once. Names are 1 to 64 letters, digits, `.`, `_` or `-`, starting with a letter or digit. A project's set is replaced whole, in one transaction: if any name has no source, nothing changes.
- `api_keys`: one row per API key (see [API keys](#api-keys)): `name`, `scope`, `prefix` (the key's first 12 characters), the key's SHA-256, `created_at`, `last_used_at` and `revoked_at`. The key itself is not stored. The eval's reset of its database keeps this table.
- `index_jobs`: the indexing queue. `status` is `queued`, `running`, `done`, `failed` or `superseded`, with `attempts`, `last_error`, `run_after` (retry backoff), `lease_until` and `worker_id`. A source has at most one queued job (a partial unique index); a running job may exist next to it.

Enqueueing a text for a source does one of three things, in one transaction with the source row locked: nothing, if that text is already indexed with the current embedding scheme; return the job already queued or running for that text; or store the text and queue a job (a queued job is reused, because a job reads the newest text when it starts). Names are 1 to 512 bytes of UTF-8 without NUL; `@` is kept for [pushed packages](#pushing-package-docs), so a seeded or watched file with `@` in its name is refused: the app logs an error and leaves the file where it is. The text must be UTF-8 without NUL and not blank.

Search can be limited to one project. It is exact: the question is compared with every chunk in scope (the project's chunks, or all of them without a project), so no nearer chunk is missed. There is no vector index: migration 6 dropped the HNSW index, because it [lost answers](experiments.md#change-exact-search-no-hnsw-index-shipped) once several projects shared the table.

The time grows with the number of chunks in scope. Median, database only, 768 dimensions, on a 20-thread laptop CPU:

| Chunks in scope | 1 search at a time | 16 at once |
| ---: | ---: | ---: |
| 1,923 | 4.5 ms | 10.7 ms (about 1,380 searches/s) |
| 4,391 | 9.6 ms | not measured |
| 20,011 | 42 ms | not measured |
| 26,583 | 54 ms | 149 ms (about 100 searches/s) |

Upgrading a database from before `sources` existed (migration 2) adds one `indexed` row per source already in `documents`, so nothing is re-embedded. The hash and scheme are copied only when all of a source's chunks agree on them; otherwise they stay empty and the next enqueue re-indexes that source. `raw_text` stays empty until the same text is enqueued again. Migration 3 links the chunks already stored to their `sources` row by name.

Workers (`INDEX_WORKERS` per process) run the jobs. A worker claims the oldest runnable job with `FOR UPDATE SKIP LOCKED`, so two workers never take the same one, and holds it with a 60 s lease that it extends every 20 s while it chunks and embeds (outside any transaction). It then writes the chunks and marks the source `indexed` in one transaction with the source row locked, but only if the job is still its own and the source still wants the text it embedded; otherwise a newer text was enqueued, the job becomes `superseded`, and the newer text's job does the work. A failed job is queued again after 10 s, 20 s, 40 s and so on (at most 10 min); after 5 attempts the job and its source are `failed` with the last error (the source stays `queued` if a newer text is waiting). A job whose worker crashed comes back when its lease runs out, and that counts as an attempt, so a text that crashes every worker stops after 5. On shutdown a worker stops claiming and cancels the embedding in progress: that job is not failed, and is retried when its lease runs out (so up to 60 s after the next start). An embedding that already finished is still written.

### Scaling indexing

Every process that runs workers takes jobs from the same table, and `SKIP LOCKED` keeps them apart, so indexing scales by adding processes. Run the API with `INDEX_WORKERS=0` and the same image with `-worker` (or `RAG_MODE=worker`) as many times as needed; each worker replica runs `INDEX_WORKERS` workers. With the compose file:

```sh
INDEX_WORKERS=0 docker compose up -d                              # the API only queues
docker compose run -d --no-deps -e INDEX_WORKERS=1 app -worker    # once per worker replica
```

The image's command is `-serve`; `-worker` replaces it. On one machine with a CPU embedding model, more workers mostly share the same cores: scale across machines, or with a GPU or a hosted embedding endpoint.

## Logs

The app writes JSON to stderr, one record per line (stdout is left to the terminal chat). Levels:

- `error`: the server or a dependency failed (database, embedding or chat endpoint, a panic).
- `warn`: a request was refused for a reason worth a look (the injection filter, an unreadable body), or something degraded (a mismatched embedding scheme).
- `info`: normal work: one access line per request, startup, indexing (one line per index job, with `job_id`, `source`, `attempt`, `chunks`, `duration_ms` and `result`; never the text), and one `search` line per search (`/v1/search` or MCP) with `query_len`, `project`, `k`, `hits` and `refused` (never the query: it can name private code).
- `debug`: the access lines of `/healthz` and `/readyz`, which probes call every few seconds, and the text of each search query (`search query`).

Every request gets an ID: the client's `X-Request-Id` when it is 1 to 64 characters from `A-Z a-z 0-9 . _ : -`, otherwise 32 random hex characters. It is sent back in the `X-Request-Id` response header and added as `request_id` to every record logged for that request, so an error can be found from the ID a client reports. The access line has `method`, `route` (the matched pattern, or `unmatched`), `path`, `status`, `bytes`, `duration_ms` and `remote_addr`, and `key_id` when the request authenticated with a key (its ID; never the key or its prefix). It never has the query string or a header: queries can name private code, and `Authorization` holds a key. A chat stream that fails after it started still logs status 200 (SSE sends the headers first); the `error` record with the same `request_id` tells the rest. The same goes for a failed MCP search: it is an error inside a 200 answer.

## Metrics

With `METRICS_ADDR` set, the app serves Prometheus metrics at `/metrics` on that address only; the public address answers `/metrics` with 404. Metrics name every route and show the traffic, so keep the address private: the compose file sets it but does not publish the port, so only a scraper on the compose network reaches it.

| Metric | Type | Labels |
| --- | --- | --- |
| `http_request_duration_seconds` | histogram, buckets 5 ms to 120 s (chat streams last up to `CHAT_TIMEOUT`) | `method`, `route`, `code` |
| `http_requests_in_flight` | gauge | none |
| `index_jobs_finished_total` | counter: job attempts that ended | `result`: `done`, `superseded` (a newer text came in), `retry` (failed, will run again) or `failed` (no attempts left) |
| `index_job_duration_seconds` | histogram, buckets 1 s to 1 h: claim to the end of the write, per finished attempt | none |
| `index_chunks_embedded_total` | counter: chunks embedded, also those of a superseded job (it measures embedding work) | none |
| `index_jobs` | gauge: jobs in the database, counted at scrape time (one `GROUP BY` query, 2 s timeout); every status is reported, 0 included | `status`: `queued`, `running`, `done`, `failed`, `superseded` |
| `search_stage_duration_seconds` | histogram, buckets 1 ms to 10 s: one stage of a search, recorded also when it fails | `stage`: `embed` (the embedding model call) or `db` (the vector query, with the wait for a connection) |
| `searches_total` | counter: searches by how they ended | `result`: `hits`, `refused` (nothing reached the floor, or nothing is indexed), `error` (a timeout too) or `canceled` (the client went away) |
| `db_pool_acquired_conns`, `db_pool_idle_conns`, `db_pool_total_conns`, `db_pool_max_conns` | gauges from the connection pool | none |
| `db_pool_acquire_wait_seconds_total` | counter: time callers waited because no connection was idle (one was opening, or all were in use). Growing fast with `acquired` = `max`: the pool is too small | none |
| `go_*`, `process_*` | Go runtime and process (CPU, memory, open files) | none |

`route` is the same value as in the access log: the matched pattern (`/images/*`, not the file name) or `unmatched`. `method` is one of the standard methods or `other`. Both are bounded, so random paths and invented methods can't create new series.

Every search is counted: `GET /v1/search`, MCP and the chat use the same retriever (the eval records nothing). The two stages show which part is slow: the model or the database. Not in either stage: the rewrite of a chat follow-up (a chat model call) and the JSON of the answer. When `db` grows, compare it with `db_pool_acquire_wait_seconds_total`: the wait for a connection is part of `db`.

The job counters are per process: sum them over the API and worker replicas. `index_jobs` reads the shared table, so every replica reports the same numbers; use one of them (`max`), not the sum. If the database can't answer, `index_jobs` is left out of that scrape (never reported as 0) and the error is logged; the other metrics are still served, so the pool metrics can show the outage. Attempts cut short by shutdown or a lost lease are not counted as finished: they are logged (`result` `interrupted` or `lease_lost`) and finish later on some worker.

## API keys

A key is `gdr_` followed by 43 random base64url characters (256 bits). Only its SHA-256 is stored, and a key is found by that hash; a fast hash is enough because a random 256-bit key can't be guessed. The first 12 characters (`prefix`) are kept to tell keys apart in a list.

Each key has a scope, and each scope allows everything the ones below it do:

| Scope | Allows |
| --- | --- |
| `read` | search and status |
| `write` | read, plus upload and push |
| `admin` | write, plus creating and revoking keys and projects |

Create a key with the binary itself. It writes to the database directly, so there is no default password or bootstrap key. It needs `DATABASE_URL` (and `EMBEDDING_DIM` if it is not 768), and applies the migrations like the server does:

```sh
KEY=$(rag admin create-key -name ci -scope write)
```

Only the key goes to stdout; a note with its ID, prefix and scope goes to stderr. The key is shown this once. A missing `-name`, a scope other than `read`, `write` or `admin`, or a missing `DATABASE_URL` exits 2 before connecting; a database error exits 1. Names are 1 to 64 bytes of UTF-8 without control characters. A key that is revoked or unknown is refused the same way, so a client can't tell the two apart. `last_used_at` is written at most once a minute per key.

### Access rules

| Scope needed | Routes |
| --- | --- |
| none | `/healthz`, `/readyz`, `/chat` (the page) |
| `read` | `POST /api/chat/stream`, `GET /v1/search`, `/mcp`, `/mcp/{project}`, `GET /v1/sources/*`, `GET /images/*` |
| `write` | `POST /v1/packages`, `PUT /v1/projects/{name}/sources`, `POST /api/upload`, `POST /api/upload/image`, `POST /api/caption` |
| `admin` | `POST /v1/projects`, `GET /v1/keys`, `POST /v1/keys`, `DELETE /v1/keys/{id}` |

- **A key that is sent is always checked.** If `Authorization: Bearer <key>` names a key that is unknown or revoked, the answer is 401 on every bind, so a wrong key is never quietly treated as no key. A key anywhere else (the query string, another header) is ignored: URLs end up in logs and browser history. If the database can't be reached, the check fails with 500, never 401. Without a database there are no keys, and the header is ignored.
- **Loopback bind** (`HTTP_ADDR` on `127.0.0.1`, `::1` or `localhost`): every route is open, for local use. The request's `Host` must then name this machine too (`localhost` or a loopback IP, any port), otherwise the answer is 403. This stops DNS rebinding, where a web site's own name starts to point at 127.0.0.1.
- **Any other bind:** each route needs a key with its scope. No key is 401 with `WWW-Authenticate: Bearer`; a key with too small a scope is 403. `PUBLIC_READ` opens the read routes; write and admin routes always need a key. `Host` is not checked here, because the server can't know its public names. So with `PUBLIC_READ` a page that uses DNS rebinding can read whatever the server holds, also when the port is published on 127.0.0.1 only, as in the compose file. Set it to `false` before pushing private docs.
- **Requests from other web sites** are refused with 403 on every bind, unless they are `GET`, `HEAD` or `OPTIONS`: a page you visit can't upload a document through your browser. The server looks at `Sec-Fetch-Site`, and where a browser doesn't send it (plain HTTP to any name but localhost) it compares `Origin` with `Host`. Programs such as `curl`, `rag push` and MCP clients send neither and are not affected. A reverse proxy must pass on the browser's `Host` with its port (nginx: `proxy_set_header Host $http_host;`); without it, the chat page gets 403 over plain HTTP.
- At startup the app logs one line, `http access`, with `keys_required` (false on loopback) and `public_read`. **A reverse proxy on the same host that forwards to a loopback bind makes every route open** to whoever reaches the proxy: bind the app to a non-loopback address and use keys instead. The `Host` check doesn't catch this: by default nginx sends the address it forwards to as `Host`.
- `UPLOAD_API_KEY` is gone. If it is still set, the app logs a warning and ignores it; uploads on a public bind need a write key.
- The chat page never sends a key. It shows its upload buttons only on a loopback bind, and when reads need a key it says so and disables the input.

### Admin API

Every route needs an `admin` key (or a loopback bind). Bodies are JSON (`Content-Type: application/json`, otherwise 415), at most 1 MB (413), with no unknown fields (400). Creating or revoking a key and creating a project each log one line.

| Method | Endpoint | Answer |
| --- | --- | --- |
| `POST` | `/v1/keys` `{"name", "scope"}` | 201 `{"id", "name", "scope", "prefix", "key"}`. The only answer that carries the key. Bad name or scope: 400. |
| `GET` | `/v1/keys` | 200 `{"keys": [{"id", "name", "scope", "prefix", "created_at", "last_used_at", "revoked_at"}]}`, newest first, revoked keys too. |
| `DELETE` | `/v1/keys/{id}` | 204, also for a key already revoked; 404 for an unknown id. Keys are not cached, so the next request with a revoked key gets 401. |
| `POST` | `/v1/projects` `{"name"}` | 201 `{"name"}`; 409 if it exists; 400 for an invalid name. |

```sh
ADMIN=$(rag admin create-key -name me -scope admin)
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name":"ci","scope":"write"}' http://127.0.0.1:8080/v1/keys
# {"id":2,"name":"ci","scope":"write","prefix":"gdr_Xq3v9KpL","key":"gdr_..."}
curl -X DELETE -H "Authorization: Bearer $ADMIN" http://127.0.0.1:8080/v1/keys/2
```

## HTTP API

| Method | Endpoint | Description |
| --- | --- | --- |
| `GET` | `/chat` | Browser chat UI. Without a chat model it says chat is off and disables the input. |
| `POST` | `/api/chat/stream` | `{"messages":[...]}` → SSE `delta` / `done` / `error` events. Only `user`/`assistant` roles are accepted. Requires `Content-Type: application/json` (415 otherwise) and a body of at most 1 MB (413). 503 when the server has no chat model (`OPENAI_MODEL=none`). |
| `POST` | `/api/upload` | Queue a `.txt` / `.md` file for indexing. It is stored as source `upload/<timestamp>-<name>`, so it never replaces a corpus document. Answers `202 {"source", "job_id", "status": "queued", "status_url"}`; follow `status_url` until `status` is `indexed` (or `failed`). Text that is blank or not UTF-8 gets 400; no database, 503. |
| `GET` | `/v1/search?q=...&project=...&k=...` | Search without the chat model: `{"project", "refused", "not_indexed", "hits": [{"score", "source", "module", "version", "package", "chunk_id", "text"}]}`, best hit first. `module`, `version` and `package` appear only on hits from a [pushed package](#pushing-package-docs). `q` is required, at most 2048 bytes after trimming, valid UTF-8. `k` is 1 to 20 (default 5). `project` is optional (without it, search covers every chunk); an invalid name is 400, an unknown one 404. `refused` is true when even the best hit is below `RETRIEVAL_MIN_SCORE`; then `hits` is `[]`. `project` and `not_indexed` appear only with a project: `not_indexed` counts its sources that are queued or failed, so the results may be incomplete. Same retriever as the chat, and no chat-model call. No database: 503. |
| `POST` | `/mcp/{project}`, `/mcp` | The same search for AI coding tools, over [MCP](#mcp). |
| `GET` | `/v1/sources/{name}` | A source's indexing state: `{"source", "status", "chunks", "indexed_at", "job_id", "job_status", "attempts"}`, or 404. `status` is `queued`, `indexed` or `failed`; the stored error stays in the server (it can name internal hosts). The name is the rest of the path, so `upload/...` names work; escape spaces and `%`. |
| `POST` | `/v1/packages` | Queue one Go package's docs. See [Pushing package docs](#pushing-package-docs). |
| `PUT` | `/v1/projects/{name}/sources` | Replace a project's whole set of sources. See [Pushing package docs](#pushing-package-docs). |
| `POST` | `/api/upload/image` | Ingest an image by its description. |
| `POST` | `/api/caption` | Caption an image (when `VISION_MODEL` is set). |
| `GET` | `/images/{file}` | Uploaded images (no directory listing). |
| `GET` | `/healthz` | Liveness: the process is up. |
| `GET` | `/readyz` | Readiness: 200 when the vector store answers a ping within 2 s, 503 otherwise. |

Every response carries an `X-Request-Id` header (see [Logs](#logs)). Each route needs a key with its scope on a non-loopback bind (see [Access rules](#access-rules)); the admin routes are under [Admin API](#admin-api). Every `/api`, `/v1` and `/mcp` route shares one rate limit (`RATE_LIMIT_PER_MIN`). Error responses carry a generic message; the details go to the server log.

```sh
curl -H "Authorization: Bearer $WRITE_KEY" -F file=@notes.md http://127.0.0.1:8080/api/upload
# {"source":"upload/1765620000000000000-notes.md","job_id":3,"status":"queued","status_url":"/v1/sources/upload/1765620000000000000-notes.md"}
curl http://127.0.0.1:8080/v1/sources/upload/1765620000000000000-notes.md
curl -H "Authorization: Bearer $READ_KEY" 'http://127.0.0.1:8080/v1/search?q=how+do+I+wrap+an+error&project=std&k=2'
# {"project":"std","refused":false,"not_indexed":0,"hits":[{"score":0.73739284,"source":"errors.txt","chunk_id":"errors.txt#0","text":"package errors // import \"errors\"\nPackage errors implements functions to manipulate errors..."},...]}
```

### MCP

AI coding tools search the docs over the [Model Context Protocol](https://modelcontextprotocol.io) (streamable HTTP). The URL picks the project: `/mcp/{project}` searches that project, `/mcp` every chunk on the server. The server keeps no session, so any replica can answer any message, and a restart disconnects nobody.

- **One read-only tool,** `search_go_docs`, with `query` (required, at most 2048 bytes) and `k` (1 to 20, default 5). It runs the search of `/v1/search`, with the same floor. An argument outside these limits, or one the tool doesn't have, is a tool error that names it, so the model can correct the call.
- **The answer is text,** best passage first. Each one has a header line, then its text indented by four spaces. Package docs are written by other people, so a line that starts at the margin is always the server's own: no passage can look like another one's header. This doesn't stop a passage from containing instructions; the first line tells the model that it is reference text.
- **Nothing close enough** is a normal answer that says so, not an error. While some of the project's sources are queued or failed, one line says how many.
- An unknown project is 404 and an invalid name 400 on every message, so a typo in a client's configuration shows when it connects. No database: 503.
- Each message counts as one request of `RATE_LIMIT_PER_MIN`. A client sends two or three to connect, then one per search. A JSON-RPC batch (an array of messages) is 400, or it would be many searches for the price of one. A message over 64 KB is 413.
- When a search fails inside the server, the tool error says only `search failed`; the log has the cause. `CHAT_TIMEOUT` limits a search here too.
- The server offers no stream for notifications (its one tool never changes), so `GET` is 405 and a connected client never delays a shutdown.

```sh
curl -H "Authorization: Bearer $READ_KEY" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_go_docs","arguments":{"query":"how do I wrap an error","k":2}}}' \
  http://127.0.0.1:8080/mcp/std
```

### Connecting Claude Code

Give each repository its own project's URL. Claude Code reads the server's instructions when it starts and loads the tool through its tool search when a question needs it. In a test with Claude Code 2.1.353 and a made-up private module, it searched before it answered each of three questions, and every answer had the fact from the docs. Asked without the server, it didn't know the fact.

**For one person:**

```sh
claude mcp add --transport http godocs https://docs.example.com/mcp/myapp --header "Authorization: Bearer $GODOCS_KEY"
```

Claude Code keeps the key in `~/.claude.json`. For a server on your own machine (a loopback bind), leave out `--header`: no key is needed.

**For a team,** commit a `.mcp.json` at the root of the repository. It holds no key: Claude Code fills in `${GODOCS_URL}` and `${GODOCS_KEY}` from each developer's environment.

```json
{"mcpServers": {"godocs": {
  "type": "http",
  "url": "${GODOCS_URL}/mcp/myapp",
  "headers": {"Authorization": "Bearer ${GODOCS_KEY}"}
}}}
```

Each developer runs `claude` once in the repository and approves the server.

- **One read key per developer** (`POST /v1/keys` with `"scope": "read"`). The rate limit counts per key, so one busy session doesn't slow down the others, and a key can be revoked alone. Don't hand out the write key that CI pushes with.
- **The standard library** is not in a project. To search it too, add a second server with `/mcp/std`.
- **`/mcp` searches everything:** every project, so several versions of one module side by side, and also uploads and watched files, which belong to no project. Use it for those. A repository should use its own project's URL.

**Troubleshooting.** The messages as `claude mcp list` shows them (Claude Code 2.1.353):

| Message | Cause |
| --- | --- |
| `Dynamic Client Registration rejected (HTTP 404)` | No `Authorization` header is configured, but the server needs a key. Claude Code then tries OAuth, which this server doesn't offer. |
| `Server rejected the configured Authorization header (HTTP 401) ... invalid API key` | The key is wrong or revoked. Or `GODOCS_KEY` is not set: then the text `${GODOCS_KEY}` is sent as the key, and a loopback server refuses it too. A warning below the list names the variable: `Missing environment variables: GODOCS_KEY`. |
| `'url' is not a valid URL` | `GODOCS_URL` is not set (the same warning names it). |
| `MCP endpoint not found` | The project in the URL doesn't exist. |
| `ECONNREFUSED` | Nothing listens at that address: the server is down, or the port is wrong. |
| `Pending approval` | A server from `.mcp.json` that this developer hasn't approved yet. Run `claude` in the repository and approve it. |
| `Connected · tools fetch failed — Error POSTing to endpoint: Too Many Requests` | This key is over `RATE_LIMIT_PER_MIN`. In a session, a search then ends with the tool error `Error POSTing to endpoint: Too Many Requests`, and the model doesn't learn how long to wait (in the test it tried once more at once, then told the user it had no answer). Give each developer a key, or raise the limit. |

### Pushing package docs

[`rag push`](#rag-push) does this for a whole Go module; this is the API under it. A project's dependencies reach the server in two steps, both with a `write` key and JSON bodies (`Content-Type: application/json`, otherwise 415). An admin creates the project first ([Admin API](#admin-api)).

1. `POST /v1/packages` with `{"module", "version", "package", "text"}`, once per package. `text` is the output of `go doc -all <package>`.
   - 202 `{"source", "job_id", "status": "queued", "status_url"}`, or 200 `{"source", "status": "indexed"}` when this text is already indexed, so pushing again is cheap.
   - The server builds the source name: `<module>@<version>`, then the package's path inside the module, for example `github.com/jackc/pgx/v5@v5.9.2/pgxpool`. Files and uploads can't have `@` in their name, so a push never replaces one.
   - 400 when a field breaks the Go tool's rules: `module` and `package` must be import paths, `package` must be in `module`, and `version` must be a full module version (`v1.2.3`, a pseudo-version, `+incompatible`; not `v1`), or `replaced-` and 12 lowercase hex digits for a module replaced by local code.
   - 413 when the text is over 10 MiB, or the whole body over 12 MiB.
2. `PUT /v1/projects/{name}/sources` with `{"sources": [...]}`, the names from step 1. It replaces the whole set in one transaction. Any existing source may be listed, also a file like `sync.txt`.
   - 200 `{"project", "sources", "not_indexed"}`.
   - 400 when a name is unknown (the answer lists up to 20 of them), when there are more than 5000, or when `sources` is missing. The project does not change. An empty list `[]` empties it.
   - 404 when the project does not exist.

```sh
PKG=github.com/go-chi/httprate
VERSION=$(go list -m -f '{{.Version}}' $PKG)
go doc -all $PKG | jq -Rs --arg m $PKG --arg v $VERSION '{module: $m, version: $v, package: $m, text: .}' |
  curl -H "Authorization: Bearer $WRITE_KEY" -H 'Content-Type: application/json' --data-binary @- http://127.0.0.1:8080/v1/packages
# {"source":"github.com/go-chi/httprate@v0.16.1","job_id":2,"status":"queued","status_url":"/v1/sources/github.com/go-chi/httprate@v0.16.1"}
curl -X PUT -H "Authorization: Bearer $WRITE_KEY" -H 'Content-Type: application/json' \
  -d '{"sources":["github.com/go-chi/httprate@v0.16.1"]}' http://127.0.0.1:8080/v1/projects/team-a/sources
# {"project":"team-a","sources":1,"not_indexed":1}
```

Pushed text is not written to disk and not scanned by the injection filter: docs are data, and a tokenizer's docs may contain `<|im_start|>`. Treat it as untrusted input (see [Known limitations](../README.md#known-limitations)).

### rag push

`rag push` sends the docs of a Go module's dependencies and makes them the project's whole set. It runs where the module builds (a developer's machine or CI) and needs the `go` command there, so the docs are those of the versions in `go.mod`, and private modules work without giving the server access to them.

```sh
export GODOCS_URL=https://docs.example.com GODOCS_KEY=gdr_...   # a write key; not needed for a loopback server
rag push -project myapp
# found 17, queued 15, unchanged 2, no API 0, failed 0; project myapp: 17 sources, 9 not indexed yet
```

| Flag | Meaning |
| --- | --- |
| `-url` | The server. Default `GODOCS_URL`. |
| `-project` | An existing project ([an admin creates it](#admin-api)). Default `GODOCS_PROJECT`. |
| `-dir` | A folder in the module. Default `.`; the packages are the ones `./...` matches there. |
| `-transitive` | Also push the dependencies of the dependencies, `internal` packages included. For this repo that is 116 packages instead of 17. |

- **The key comes only from `GODOCS_KEY`.** There is no flag for it, so it stays out of the shell history and CI logs. Use an `https` URL for any server that is not local.
- **What is pushed:** every package outside the standard library that the module's own packages or their tests import. `go list` picks the files for the current OS and build tags, so a package imported only on another OS is not seen. A package that exports nothing is skipped (`no API`).
- **Versions** are those in `go.mod`. A module with a `replace` line is named by its docs instead (`replaced-` and 12 hex digits of their SHA-256), since the version in `go.mod` is not the code that is built.
- **All or nothing for the project.** If a package fails, the others are still pushed, but the project keeps its last set and the exit code is 1. A folder without Go packages is an error too, not an empty project.
- **One module per project:** a push replaces the whole set, so two modules pushing to the same project would undo each other.
- **Pushing again is cheap:** `unchanged` packages are already indexed. One that still waits for a worker counts as `queued` again, but gets no second job.
- **Rate limit:** on 429 the command says so, waits as long as `Retry-After` asks (at most 2 minutes) and tries again, up to 5 times per request. With the default `RATE_LIMIT_PER_MIN` of 30, a first push of more than 29 packages takes over a minute.
- Exit codes: 0 done, 1 the project was not changed, 2 wrong arguments.

To push on every change to `main` with GitHub Actions:

```yaml
name: Push docs
on:
  push:
    branches: [main]
permissions:
  contents: read
concurrency:           # a newer push replaces an older one that is still running
  group: push-docs
  cancel-in-progress: true
jobs:
  push-docs:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: go run github.com/Hakim-CS/go-docs-rag/cmd/rag@<commit> push -project myapp
        env:
          GODOCS_URL: ${{ vars.GODOCS_URL }}
          GODOCS_KEY: ${{ secrets.GODOCS_KEY }}
          GOTOOLCHAIN: auto   # lets go fetch the Go version this tool needs, if go.mod has an older one
```

Replace `<commit>` with a full commit hash of this repository: the step holds a key, so it should run code that can't change. If the module has private dependencies, the job needs `GOPRIVATE` and git credentials, as it does for `go build`.

## Tests

CI runs four jobs on every push and pull request: `test` (gofmt, vet, race tests, the Postgres tests), `lint` (golangci-lint v2.15.0, standard linters, config in `.golangci.yml`), `docker` (the image, end to end; see below) and `eval` (the retrieval gate). The Makefile runs the same checks locally:

```sh
make test     # gofmt (tracked files), go vet, go test -race
make lint     # golangci-lint v2
make eval     # starts eval-db, then go run ./cmd/eval (embeds with the endpoint in .env)
```

```sh
go test -race ./...
# include the Postgres integration test:
TEST_DATABASE_URL=postgres://rag:eval@localhost:5433/rag_eval?sslmode=disable go test ./...
```

The `docker` job builds the image and runs it with Postgres and Ollama. It checks that the server gets ready and that search without a key answers 401. Then it creates a key with `rag admin create-key` and a project, pushes the dependency docs of the small module in `push/testdata/app` with `rag push`, and waits up to about two minutes until they are indexed. The top search hit must be the right function. Then it calls the tool over MCP with `curl`, as an AI coding tool would: without a key the answer must be 401, with the key the hit must be the same function. At the end `docker stop` must exit 0. When a step fails, the job prints the server log.

The migration tests create and drop their own databases on that server, so its user needs `CREATEDB` (the compose and CI users are superusers).
