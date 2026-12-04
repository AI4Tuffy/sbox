# SBOX

Linux local-first sandbox control plane. A single host daemon owns task state, event ordering, model budgets and node lifecycle. Each task owns a private workspace, an independently isolated agent, and a role-specific compute topology. Workers own one or more nodes. The built-in Master owns only an Agent Box. Default egress is offline. Privileged adapters must fail closed when their prerequisites are absent. A newly created task is metadata until isolated compute and agent resources are ready.

## Wire contract
Authenticated same-origin REST under /api/v1. Bearer token or HttpOnly session cookie established by POST /api/v1/login {"token":"…"}. Task IDs and node/exec/snapshot identifiers are opaque safe path segments. GET/POST /tasks, GET/PATCH /tasks/{id}, POST /tasks/{id}/{prompt,steer,follow-up,interrupt,snapshots}, GET /tasks/{id}/snapshots, POST /tasks/{id}/snapshots/{snapshot}/restore. Requests for messages carry {"text":"…","attachment_ids":[]}; snapshot creation takes {"tag":"…"}. GET /tasks/{id}/events?since_seq=n replays ordered events; /tasks/{id}/stream?since_seq=n is the WebSocket equivalent. Clients can opt into `format=batch-v1` to receive either one event object or an ordered JSON array from one replay page (at most 128 events). There is no batching timer. The committed sequence cursor and byte limits apply to both formats. Event shape {seq,task_id,kind,at,data}; task shape includes {id,name,state,engine,network,token_limit,used_tokens,nodes}. Nonzero reserved_tokens and estimated_tokens appear when applicable. Monetary fields budget_usd, spent_usd and reserved_usd appear only when their values are nonzero. Task states QUEUED, IDLE, RUNNING, INTERRUPTING, PAUSED, FAILED. Node shape {name,level,state,pss_bytes?}; telemetry with unavailable counters uses null. JSON errors carry {"error":"…"}. Workspace byte ranges exposed by GET /tasks/{id}/logs/{exec_id} and /artifacts/{path}?offset=n&limit=n, capped at 64 KiB. Duplicate interrupts share cleanup. A concurrent budget pause takes precedence, and caller cancellation does not cancel cleanup. Other details live alongside each adapter.

New tasks default to a 1,000,000-token quota. POST/PATCH `token_limit` accepts a positive integer up to 1,000,000,000,000. A missing USD cap disables the monetary limit. Usage is conserved as confirmed `used_tokens`, outstanding `reserved_tokens`, and `estimated_tokens` for missing receipts. Unpriced models support token-only enforcement. The proxy reserves the maximum input plus requested output before forwarding and pauses the task with 429 if the reservation exceeds remaining capacity.

## Guest contract
Transport is AF_UNIX or AF_VSOCK, one JSON request and one JSON response per connection, terminated by LF. Exec {op:"exec",id,argv,timeout_ms}; cancel {op:"cancel",id}; ping {op:"ping"}; sync/unmount/remount for snapshot quiescence. Result includes ok, error and execution fields where appropriate. Guest lives inside isolation. Never run user commands on the host as a substitute.

## Acceptance gates
L1 cold-ready P95 ≤60 ms, L2 heartbeat ≤200 ms, L2 triplet restore ≤80 ms, idle VM+virtiofsd PSS ≤45 MB, five VMs reading 1 GB shared layer add ≤250 MB, interrupt P95 ≤50 ms, loaded control API P99 ≤15 ms at ≥500,000 received packets/s and ≥99.5% of the compute CPU quota. Static guest <2.5 MB, CLI <4 MB, daemon ≤35 MB and idle RSS ≤40 MB. Credentials confined to host, receipt-backed token accounting and token-limit enforcement through pause, replenishment and restart, $0.05 cap charged ≤$0.06 on the priced fixture, confined symlinks, 4 GiB and 250,000-inode XFS quotas, network isolation and <2% control-domain disturbance. Render at 1440×900, exercise eight UI states under 200 log lines/s, 80 tokens/s and 1 Hz telemetry, ≥60 FPS, no long task >50 ms and CLS 0.00. Unavailable prerequisites are a distinct outcome and never count as a pass.

## Implemented details
Go 1.27.4 or later is required for the host. The guest is a statically linked Rust/musl Linux executable. GET /api/v1/capabilities reports local prerequisites. Task creation accepts optional nodes[].source_read_only to protect /workspace/src for that compute node. GET /tasks/{id}/terminal accepts node and mode=shell|serial; interactive input and output use binary WebSocket messages. GET /events returns at most 128 events after since_seq with a 512 KiB payload budget. One larger event can occupy a page. X-Sbox-Has-More signals continuation. Binary log/artifact slices emit Content-Range. Web login issues a unique 12-hour cookie. Logout durably revokes its digest and closes its active streams. Worker sbx uses its task socket for status, exec, managed services, board, save and report. The master socket dispatches operations only to its own workers. A model-proxy socket cannot route administrator REST calls.


Clients may request `GET /stream?since_seq=N&format=batch-v1`. A WebSocket frame contains one event or an array of already committed ordered events. No extra batching timer delays delivery. The single-object stream stays available to older clients. A local quota rejection records the blocked request size for both token and USD limits. Admission stays closed until replenishment or an explicit resume with sufficient settled balance. Provider-side 429 responses return `MODEL_RATE_LIMITED` with a sanitized retry window.

## Pi checkpoints and restart recovery
Successful, settled Pi turns on ready L2-only tasks automatically capture the workspace, node RAM and persisted Pi session before admitting new work. Capture verifies the completed assistant message against the archived transcript and records the actual session leaf. Each new checkpoint reflinks the complete active JSONL, which preserves its native parent links and labels. Restores read the recorded session file in existing multi-file archives as well. An active PTY, unavailable node or failed capture leaves a browsable entry and a replayable checkpoint error. The host-only snapshot archive uses a separate XFS project capped at 8 GiB and 500,000 inodes. The Timeline reads native parent-linked entries through `GET /tasks/{id}/session-tree` and offers restore for stored checkpoints. Earlier entries whose RAM was never captured remain browsable.

Restore keeps its staging directory outside the guest export and journals the original and candidate file moves before exposing either tree. If the active XFS project cannot hold both versions, restore uses a second host-managed project with the same hard block and inode limits. It moves the original tree without changing its file inodes, retags the live root, Agent mount anchors and private Pi store, and verifies quota usage before resuming the target. A file in the Pi store linked outside that tree prevents the alternate-project switch. Current Pi v3 archives use the selected leaf's native parent chain and a fresh session UUID to create a synced canonical fork. Pi opens that fork with one native switch. Older archives, labeled archives and archives above 131,072 entries use Pi's native migration and clone. SQLite commits the restore operation ID, checkpoint, exact active Pi session file and replay event together. Startup reaps stale execution domains and uses that ID to retain the committed workspace and Pi fork or move the original workspace back and discard the uncommitted fork. Recovery is idempotent. If the result cannot be determined, the preserved workspace stays unavailable. A normal Pi restart opens the recorded active session. Subsequent successful turns may record a new native session. Daemon restart stops running guests. A subsequent cold restore of a saved checkpoint recreates the selected guest RAM and preserves token and USD accounting.

Managed workspace restore keeps the mount anchors for `/workspace/.sbox/sessions`, `/workspace/AGENTS.md` and `/workspace/CLAUDE.md` in place while exchanging the workspace and its logs. The instructions remain read-only and Pi's session files remain in the private Agent Box bind mount. A project switch retags the preserved anchor inodes along with the live project.

## Live command logs

A real `exec.started` event advertises `live_log`. The browser opens `GET /tasks/{id}/logs/{exec_id}/stream` only for expanded, visible commands. The authenticated WebSocket sends a JSON byte offset followed by binary output frames of up to 8 KiB. A reconnect supplies its next byte offset. The preview can advance to the latest 32 KiB when the unread backlog is larger. The existing `/logs/{exec_id}` byte-range endpoint reads the complete stored log. Both routes pin workspace log descriptors and require a regular file, and the live stream ends on job completion, logout or task workspace replacement.

## Terminal startup

An authenticated terminal WebSocket starts the requested compute node if it is stopped. Startup uses the task's configured runtime, workspace quota and network slot. Its admission is serialized with model startup, configuration changes and restore. A terminal-only task stays idle with its existing token and monetary accounting. Opening a terminal starts no Agent, model proxy or sibling node. An HTTP diagnostic request never starts a node. Logout closes the PTY or serial stream for the revoked cookie. A later authorized connection can reopen the terminal on a healthy node. Interrupt can cancel a pending boot or an active PTY, and a paused task cannot admit a new terminal.


L2 snapshots on Cloud Hypervisor 55+ with a device-state capable virtiofsd retain the enumerated workspace after the guest flushes and unmounts it. Restore binds that device to a fresh, jailed filesystem server. The original and replacement generations share the node quota. The previous generation is joined before success. Older unplugged checkpoints remain readable; `SBOX_CHV_UNPLUG_FS=1` selects that format for new checkpoints. `SBOX_CHV_FILE_RAM=1` selects private, quota-limited XFS guest-memory files.

## 快照、会话和执行接口

下列路径相对于 `/api/v1/tasks/{id}`，沿用任务管理接口的身份验证。

| 操作 | 成功响应与约束 |
|---|---|
| `POST /snapshots` | 201，响应含 `snapshot_id`。Pi 的全部计算节点均为 L2 时支持三元快照。 |
| `GET /snapshots`、`DELETE /snapshots/{id}` | 列出或显式删除快照。当前恢复点受保护，忙碌任务返回 409。 |
| `POST /release` | 204，释放空闲任务资源，保留工作区、快照和会话。活动任务须先中断。 |
| `GET /sessions`、`DELETE /sessions/{filename}` | 返回可管理的 Pi JSONL 文件名列表。删除成功返回 204，当前选中或正在使用的会话受保护。 |
| Agent Box 中 `sbx exec --timeout 90s worker -- make` | 支持 1 ms 至 24 h。结果区分超时、主动取消和退出码，日志超过 64 MiB 时保留前缀、总字节数和末尾预览。 |
| Agent Box 中 `sbx status` | 列出节点以及对应的任务内网地址。前台命令及其后代受相同中断边界约束。 |

Pi 使用原生 JSONL 分支、回合自动快照及全 L2 恢复。Claude 使用 stream-json 中断及任务私有会话目录，恢复会话使用 Claude 自身的继续参数。MCP 提供 `snapshot_list`、`snapshot_create`、`task_patch` 和 `task_resume`。

## Model and orchestration API

Authenticated model profiles live at GET/POST /api/v1/models. PATCH/DELETE /models/{id} update the registry. POST /models/{id}/test makes a single provider request. The profile declares its API, upstream model, input window, output ceiling, optional tariffs, vision and thinking support. The response includes has_key and key_hint. Each model request snapshots the route and tariff together. Pi reads the enabled profiles at launch. Tasks accept model_id and thinking_level. An idle model switch preserves the Pi session; a thinking change uses the running Pi RPC.

POST /tasks/{id}/attachments accepts raw PNG, JPEG or WebP up to 10 MiB. GET /tasks/{id}/attachments/{aid} serves authenticated bytes. Prompt, steer and follow-up resolve IDs within the task. Inline image reservations use pixel dimensions, with 256 to 4096 tokens per image. The proxy accepts inline media only.

GET/PATCH /settings controls concurrency, master idle timeout and release after a report. At capacity, a worker prompt returns HTTP 202 with its request persisted. FIFO scheduling includes pending launches in the slot count. The master receives combined child reports, failures and budget pauses through master_inbox. The scheduler waits 1.5 seconds for an idle master and checks at the end of an active turn. The idle timeout releases its Pi process while retaining session history.

Worker sbx supports bg start/stop/list/logs, board set/get, save and report. Master sbx task supports create, import, prompt, steer, interrupt, resume, list, status, board, report, deliverables, deliverable-read and delete. Each guest supervises up to eight named services with bounded in-memory logs. Stage-bin copies the program to guest tmpfs and starts it in /tmp.

GET /tasks/{id}/{board,reports,deliverables,files} lists persisted records or workspace entries. POST /tasks/{id}/import accepts one multipart file or archive. Archive paths must stay within src. GET /tasks/{id}/deliverables/{did} supports bounded byte reads and download=1. Deliverables retain their identity and digest across checkpoint restore. DELETE /tasks/{id} releases the worker, clears its files and quota registrations and retires its database rows.

GET /workbench supplies the initial boards, inbox count and global cursor. The /events/global WebSocket resumes from since_seq and carries task state, board and unread updates. One-hertz telemetry uses sequence zero on live task streams. Persisted event cursors always advance with positive sequences.

MCP exposes task_events, task_board, task_report, deliverable_list, deliverable_read, task_delete and model_list alongside task creation, configuration, messaging and snapshots.
