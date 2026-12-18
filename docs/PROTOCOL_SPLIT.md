## Protocol split: downstream vs upstream

Short version: downstream speaks server protocol, upstream speaks client protocol.

- Downstream uses `pgproto3.Backend` because we are the server: parse frontend
  messages, handle SSL/auth, and send backend responses directly on the client
  socket.
- Upstream uses `pgxpool`/`pgconn` because we are the client: pooled connection
  lifecycle, TLS/startup/cancel, context-aware reads, and protocol state
  tracking. We only drop to `PgConn()` for raw Send/Receive when proxying.

Avoid instantiating a separate `pgproto3.Frontend` on the upstream connection;
it can desync `pgx`'s protocol state and poison the pool.

## Transaction pooling and pipelines

The session loop counts one expected `ReadyForQuery` per forwarded `Query`,
`FunctionCall`, or `Sync` on the current lease. All statuses consume a boundary,
but only a matching `I` with no pending boundaries or unfinished extended group
allows normal transaction-mode detach. `Flush` does not close a group. Synthetic
replies and internally consumed exchanges are outside the count. Disconnects,
timeouts and shutdown still clean up the lease without waiting for another `Sync`.
