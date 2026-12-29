# Changelog

## 0.1.1 — Services starting and stopping at the same time

- Register, allocate and deregister are handled one at a time, including the
  Caddy config reload each one causes. Simultaneous calls could lose a route.
- The registry file is written to a temporary file and renamed into place. Two
  overlapping writes could corrupt it, after which portd started with an empty
  list and saved that over the real one.
- The registry is read from disk once per Caddy process instead of at every
  config reload. A file that cannot be read is kept as
  `<persist_file>.unreadable-<time>`.
- Registering or allocating a name that already exists puts its route back if it
  is missing, and registering again applies changed settings to the route.
- A service that recovers from failed health checks gets its route back. The
  reload that removed the route also discarded the unhealthy state, so recovery
  was never noticed.
- A health check that changes a route no longer stalls Caddy's config reload
  until the request times out.
- Allocation skips ports another process holds on all interfaces, such as
  container ports forwarded by Colima. macOS lets such a port be bound again on
  127.0.0.1.
- portd follows `CADDY_ADMIN` when it is set, as Caddy does, instead of always
  calling localhost:2019.
