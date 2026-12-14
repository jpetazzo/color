# webcolor

Simple web server for colorful Kubernetes demos!

This is a web server that serves a single HTML page with
a background color that will basically be `${HOSTNAME%%-*}`
so if you create a deployment named `pink`, the pods
will be named `pink-xxxxyyyyzzzz-abcde` and therefore
the web server will serve a pink background.

If you create deployments named `blue` and `green`
they will serve web page with respectively
blue and green backgrounds, so you can do very
literal blue/green deployment demos.

This is published on the Docker Hub and on GHCR as:
- `jpetazzo/color`
- `ghcr.io/jpetazzo/color`

By default, the server listens on port 80 and responds
to requests immediately (no delay, no queuing), but this
can be changed if necessary.

## Configuration

Everything is configured with environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `80` | Port to listen on. |
| `REQUEST_DURATION` | `0` | How long each request takes (e.g. `3s`, `2.5s`, `500ms`). |
| `UPDATE_INTERVAL` | `100ms` | When the request is not instantaneous, send an update at that interval. |
| `CONCURRENCY_LIMIT` | `max` | How many requests can be served at the same time (at least `1`), or `max` for no limit. |
| `QUEUE_LENGTH` | `max` | How many requests can be queued when the concurrency limit is reached. |
| `SIGNAL_BEHAVIOR` | `exit` | What to do on `SIGINT` and `SIGTERM`: `exit` immediately, `ignore` the signal, or `drain`, |

Notes:
- "updates" are streamed to the client, and should show up in a web browser or with curl;
- requests that are rejected get a 503 error;
- idle keep-alive connections don't count as "active";
- setting the queue length to zero means that requests that can't be processed immediately are immediately rejected;
- when draining, new requests are still accepted (and will delay the exit); queued requests count as active, but special routes (see below) and idle keep-alive connections do not.

## Special routes

These routes respond immediately, and aren't subject to delays, queuing, or concurrency limits.

| Route | Description |
|-------|-------------|
| `/alivez` | Always returns 200. |
| `/readyz` | Returns 200 if a new request would be served right away, 503 if it would be queued or rejected. |
| `/status` | JSON object showing the current configuration and some metrics. |

When using `REQUEST_DURATION` or `CONCURRENCY_LIMIT` on Kubernetes, remember to use
`/alivez` and `/readyz` for healthchecks (not just `/`).
