# SBOX Specification

Linux local-first sandbox control plane. A single host daemon (`sboxd`) owns task state, event ordering, model budgets, and node lifecycle. Each task owns a private workspace, an independently isolated agent, and a role-specific compute topology. Workers own one or more compute nodes; the built-in Master owns only an Agent Box. Default egress is offline. Privileged adapters fail closed when their prerequisites are absent. A newly created task remains metadata until isolated compute and agent resources are started on demand.

## Wire contract

Authenticated same-origin REST APIs live under `/api/v1`. Authentication uses either an `Authorization: Bearer` credential or an `HttpOnly` session cookie issued by `POST /api/v1/login` (`{"password":"…"}`, backwards-compatible with `{"token":"…"}`) with per-IP brute-force rate limiting. Login issues a unique 12-hour cookie; `POST /api/v1/logout` durably revokes its digest and closes all active event streams and terminal sessions bound to that cookie.

Task IDs and node/exec/snapshot identifiers are opaque safe path segments. Core routes:

- `GET /api/v1/capabilities` — reports local host prerequisites.
- `GET/POST /api/v1/tasks`, `GET/PATCH/DELETE /api/v1/tasks/{id}` — task lifecycle and configuration (`nodes[].source_read_only` protects `/workspace/src` per node).
- `POST /api/v1/tasks/{id}/{prompt,steer,follow-up,interrupt-prompt,interrupt,compact,resume,release}` — messaging, atomic interrupt-and-prompt, interruption, context compaction (`/compact`), budget resumption, and idle resource release. Message payloads accept `{"text":"…","attachment_ids":[]}`.
- `GET/POST /api/v1/tasks/{id}/snapshots`, `DELETE /api/v1/tasks/{id}/snapshots/{snapshot}`, `POST /api/v1/tasks/{id}/snapshots/{snapshot}/restore` — snapshot management (`POST` takes `{"tag":"…"}`).
- `GET /api/v1/tasks/{id}/events` — ordered event replay. Supports `since_seq=n` (forward replay) as well as `tail=1` and `before_seq=n` (reverse history pagination). Returns at most 128 events per page within a 512 KiB payload budget (one larger event may occupy a page). Response headers include `X-Sbox-Has-More`, `X-Sbox-Oldest-Seq`, and `X-Sbox-Latest-Seq`.
- `GET /api/v1/tasks/{id}/stream?since_seq=n` — WebSocket equivalent. Opting into `format=batch-v1` delivers either a single event object or an ordered JSON array of up to 128 already-committed events with no artificial batching timer.
- `GET /api/v1/tasks/{id}/logs/{exec_id}` and `/artifacts/{path}?offset=n&limit=n` — bounded workspace byte-range reads (capped at 64 KiB, emitting `Content-Range`).

Data shapes:

- **Event**: `{seq, task_id, kind, at, data}`. One-hertz telemetry uses `seq: 0` on live task streams; persisted event cursors always advance with positive sequences.
- **Task**: `{id, name, state, engine, network, token_limit, used_tokens, nodes, ...}`. Nonzero `reserved_tokens` and `estimated_tokens` appear when applicable; monetary fields (`budget_usd`, `spent_usd`, `reserved_usd`) appear only when nonzero.
- **Task states**: `QUEUED`, `IDLE`, `RUNNING`, `INTERRUPTING`, `PAUSED`, `FAILED`.
- **Node**: `{name, level, state, pss_bytes?}`; unavailable telemetry counters serialize as `null`.
- **Errors**: JSON `{"error":"…"}`.

Duplicate interrupts coalesce cleanup; a concurrent budget pause takes precedence, and caller cancellation does not abort in-flight cleanup.

### Quotas and billing

New worker tasks default to a 1,000,000-token quota. `POST`/`PATCH` `token_limit` accepts `0` (unlimited) or a positive integer up to `1,000,000,000,000`. An omitted or zero USD cap disables monetary enforcement. Usage is conserved across confirmed `used_tokens`, outstanding `reserved_tokens`, and `estimated_tokens` (conservative fallback when upstream receipts are missing). Unpriced models enforce token limits only.

Before forwarding a request, the model proxy reserves maximum input plus requested output capacity. If the reservation exceeds remaining budget, admission is rejected with HTTP 429, the task pauses, and the blocked request size is persisted until replenishment or an explicit resume after in-flight reservations settle. Upstream provider 429 responses return `MODEL_RATE_LIMITED` with a sanitized retry window without consuming local quota.

## Guest contract

Transport is `AF_UNIX` or `AF_VSOCK`, carrying one JSON request and one JSON response per connection terminated by LF:

- `exec`: `{op:"exec", id, argv, timeout_ms}`
- `cancel`: `{op:"cancel", id}`
- `ping`: `{op:"ping"}`
- `sync` / `unmount` / `remount` for snapshot quiescence

Results return `ok`, `error`, and execution metadata. The guest (`sbox-guest`) is a statically linked Rust/musl Linux executable running strictly inside isolation; user commands are never executed on the host as a fallback.

## Implementation requirements and SLO targets

- **Host toolchain**: Go 1.27.4+ for the control daemon and CLI; statically linked Rust/musl for the guest.
- **Latency & footprint targets**: L1 cold-ready P95 ≤60 ms, L2 heartbeat ≤200 ms, L2 triplet restore ≤80 ms, idle VM+`virtiofsd` PSS ≤45 MB, five VMs reading a 1 GB shared layer add ≤250 MB, interrupt P95 ≤50 ms, loaded control API P99 ≤15 ms at ≥500,000 received packets/s and ≥99.5% compute CPU quota. Static guest <2.5 MB, CLI <4 MB, daemon ≤35 MB and idle RSS ≤40 MB.
- **Isolation & integrity**: Credentials confined to host; receipt-backed token accounting and enforcement across pause, replenishment, and restart; confined symlinks via `os.Root`; 4 GiB and 250,000-inode XFS workspace quotas; network isolation and <2% control-domain disturbance.
- **Workbench performance**: 1440×900 rendering under 200 log lines/s, 80 tokens/s, and 1 Hz telemetry at ≥60 FPS, zero long tasks >50 ms, and CLS 0.00.
- **Prerequisite reporting**: Unavailable host prerequisites are reported as a distinct outcome and never counted as a pass.

## Snapshots, sessions, and execution CLI

The following routes are relative to `/api/v1/tasks/{id}` and inherit standard task authentication:

| Operation | Contract and constraints |
|---|---|
| `POST /snapshots` | Returns `201` with `snapshot_id`. Full triplet snapshots (workspace + RAM + session) are supported when all compute nodes of a Pi task run at L2. |
| `GET /snapshots`, `DELETE /snapshots/{id}` | Lists or explicitly deletes snapshots. The active restore point is protected; busy tasks return `409`. |
| `POST /release` | Returns `204`, releasing idle compute and agent resources while preserving workspace, snapshots, and sessions. Active tasks must be interrupted first. |
| `GET /sessions`, `DELETE /sessions/{filename}` | Lists manageable Pi JSONL session files or deletes an inactive file (`204`). Active or currently selected sessions are protected. |
| `sbx exec --timeout 90s <node> -- <cmd>` | Executed inside Agent Box via its task socket. Supports timeouts from `1 ms` to `24 h`; distinguishes timeout, cancellation, and exit code. Logs exceeding 64 MiB retain prefix, total byte count, and tail preview. |
| `sbx status` | Executed inside Agent Box. Lists compute nodes and task-private mesh addresses. Foreground commands and their descendants share the task interrupt boundary. |

Pi supports native JSONL branching, automatic turn checkpoints, and full L2 restore. Claude uses `stream-json` interruption and a task-private session directory with native session continuation.

## Pi checkpoints and restart recovery

Successful, settled Pi turns on ready L2-only tasks automatically capture the workspace, node RAM, and persisted Pi session before admitting new work. Capture verifies the completed assistant message against the archived transcript and records the actual session leaf. Each new checkpoint reflinks the complete active JSONL to preserve native parent links and labels; restores also remain compatible with legacy multi-file archives. An active PTY, unavailable node, or failed capture leaves a browsable entry and a replayable checkpoint error. The host-only snapshot archive uses a separate XFS project capped at 8 GiB and 500,000 inodes. The Timeline reads native parent-linked entries via `GET /tasks/{id}/session-tree` and exposes restore for stored checkpoints while keeping non-snapshotted entries browsable.

Restore stages files outside the guest export and journals original and candidate moves before exposing either tree. When the active XFS project cannot hold both versions simultaneously, restore switches to a second host-managed project with identical hard block and inode limits, moving the original tree without altering file inodes, retagging the live root, Agent mount anchors, and private Pi store, and verifying quota usage before resuming. Mount anchors for `/workspace/.sbox/sessions`, `/workspace/AGENTS.md`, and `/workspace/CLAUDE.md` are preserved in place during workspace swaps.

Current Pi v3 archives build a synced canonical fork from the selected leaf's native parent chain with a fresh session UUID, opened via a single native switch. Older, labeled, or very large (>131,072 entries) archives use Pi's native migration and clone. SQLite atomically commits the restore operation ID, checkpoint reference, active Pi session file, and replay event. Startup reaps stale execution domains and uses that operation ID to idempotently complete a committed restore or roll back an uncommitted fork. Daemon restart stops running guests; a subsequent cold restore recreates guest RAM while preserving token and USD accounting.

L2 snapshots on Cloud Hypervisor 55+ with device-state-capable `virtiofsd` retain the enumerated workspace after guest flush and unmount, binding the device to a fresh jailed filesystem server on restore. Legacy unplugged checkpoints remain readable (`SBOX_CHV_UNPLUG_FS=1` selects the legacy format for new checkpoints; `SBOX_CHV_FILE_RAM=1` selects private quota-limited XFS guest-memory files).

## Live command logs and on-demand terminals

- **Live command logs**: An `exec.started` event advertises `live_log`. The browser opens `GET /tasks/{id}/logs/{exec_id}/stream` only for expanded, visible command cards. The authenticated WebSocket sends a JSON byte offset followed by binary frames of up to 8 KiB. Reconnects supply their next byte offset, and the preview advances to the latest 32 KiB when unread backlog exceeds the window. Both live and byte-range endpoints pin regular file descriptors inside the workspace and terminate on job completion, logout, or workspace replacement.
- **On-demand terminal startup**: `GET /tasks/{id}/terminal?node=<name>&mode=shell|serial` uses binary WebSocket frames and starts the requested compute node if stopped, serialized with model startup, configuration changes, and restore. Opening a terminal starts no Agent, model proxy, or sibling node, and leaves task billing untouched. HTTP diagnostic probes never start a node. Interrupt cancels a pending boot or active PTY; paused tasks cannot admit new terminals.

## Model registry, attachments, and orchestration API

- **Model registry**: `GET/POST /api/v1/models`, `PATCH/DELETE /api/v1/models/{id}`, and `POST /api/v1/models/{id}/test` manage upstream model profiles (API protocol, upstream model ID, context window, output ceiling, optional tariffs, vision and thinking flags). Responses expose `has_key` and `key_hint` without leaking secrets. Each model request snapshots its route and tariff atomically. Idle model switches preserve the Pi session; thinking-level changes apply through running Pi RPC.
- **Attachments**: `POST /api/v1/tasks/{id}/attachments` accepts raw PNG, JPEG, or WebP up to 10 MiB; `GET /api/v1/tasks/{id}/attachments/{aid}` serves authenticated bytes. Inline image reservations scale by pixel dimensions (256 to 4,096 tokens per image). The proxy accepts inline media only.
- **Concurrency & Master orchestration**: `GET/PATCH /api/v1/settings` configures worker concurrency, Master idle timeout, and post-report resource release. At capacity, worker prompts return HTTP `202` with persisted queue entries; FIFO scheduling counts pending launches against active slots. The Master receives combined child reports, failures, and budget pauses via `master_inbox` (coalescing for 1.5 s when idle, or delivering at turn boundaries) and releases its Pi process after idle timeout while retaining session history.
- **Role-scoped `sbx` CLI**: Worker `sbx` supports `status`, `exec`, `bg {start,stop,list,logs}`, `board {set,get}`, `save`, and `report` (each guest supervises up to 8 named background services with bounded in-memory logs; `stage-bin` stages executables into guest tmpfs under `/tmp`). Master `sbx task` supports `create`, `import`, `prompt`, `steer`, `interrupt`, `resume`, `list`, `status`, `board`, `report`, `deliverables`, `deliverable-read`, and `delete`, restricted strictly to its own child workers. Model-proxy sockets never route administrator REST calls.
- **Deliverables & workspace import**: `GET /api/v1/tasks/{id}/{board,reports,deliverables,files}` lists persisted records or workspace entries. `POST /api/v1/tasks/{id}/import` accepts a multipart file or archive confined strictly within `/workspace/src`. `GET /api/v1/tasks/{id}/deliverables/{did}` supports bounded byte reads and `download=1`; deliverables preserve identity and digest across checkpoint restore. `DELETE /api/v1/tasks/{id}` releases resources, clears files and quota registrations, and retires database rows.
- **Global workbench stream**: `GET /api/v1/workbench` returns initial boards, Master unread count, kernel profiles, mesh IPs, and global cursor; `GET /api/v1/events/global?since_seq=n` streams task state, board, deletion, and unread updates.
- **MCP server (`sbox-mcp`)**: Exposes task creation, configuration, messaging, interruption, snapshots, `task_events`, `task_board`, `task_report`, `deliverable_list`, `deliverable_read`, `task_delete`, and `model_list` over stdio JSON-RPC with bounded concurrent dispatch and priority cancellation.
