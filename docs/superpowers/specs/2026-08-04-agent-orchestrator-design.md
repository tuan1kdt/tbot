# tbot — Agent Orchestrator Desktop App: Design v1

**Ngày:** 2026-08-04
**Trạng thái:** Đã duyệt thiết kế, chờ implementation plan

## 1. Mục tiêu

Ứng dụng cá nhân wrap các coding agent CLI hiện có. Mỗi session, người dùng chọn một
harness làm **orchestrator** (v1: Claude Code) và gắn các **worker profile** (v1: Cursor).
Orchestrator được cấp tool để giao việc (explore, code, test, audit...) xuống worker,
theo dõi kết quả, gửi follow-up vào cùng worker session hoặc tạo worker session mới.
Người dùng chat với orchestrator và xem live transcript của từng worker.

**Kịch bản nghiệm thu v1:** Đăng ký project trỏ vào một repo, tạo session trong
project đó với profile "Cursor Explorer" →
chat "tìm hiểu auth flow của repo này" → Claude dispatch xuống Cursor → transcript Cursor
chạy live trên panel phải → Claude tổng hợp báo cáo lại → người dùng hỏi tiếp →
Claude gửi follow-up vào đúng worker session cũ (cùng chatId).

## 2. Các quyết định đã chốt

| Quyết định | Lựa chọn |
|---|---|
| Đối tượng | Tool cá nhân, chạy trên máy dev của người dùng |
| Harness v1 | Claude Code = orchestrator duy nhất; Cursor = worker duy nhất |
| Trải nghiệm | Chat với orchestrator + live view transcript worker |
| Nền tảng | Client-server: engine Node.js + web UI React, v1 chạy browser thuần (không desktop shell) — sẵn đường cho mobile client sau này (mobile chỉ là remote client, agent luôn chạy trên máy dev) |
| Định nghĩa đội hình | Worker profiles tự do (name + harness + description), tái dùng giữa các session |
| Permissions | Full-auto (YOLO) cho cả orchestrator lẫn worker |
| Cơ chế giao việc | MCP server inject vào orchestrator (Approach A) |
| Quản lý project | Project là thực thể hạng nhất (name + dir + defaultProfileIds); sidebar nhóm session theo project |

Phiên bản CLI trên máy tại thời điểm thiết kế: `claude` 2.1.220, `cursor-agent` 2026.07.09.

## 3. Kiến trúc tổng thể

```
┌─────────────┐   WebSocket + HTTP   ┌──────────────────────────────────┐
│  Browser UI  │ ◄──────────────────► │        Engine (Node daemon)       │
│ React + Vite │                      │                                    │
└─────────────┘                      │  ┌────────────────────────────┐   │
                                     │  │ Orchestrator Runner         │   │
                                     │  │ (Claude Agent SDK → claude) │   │
                                     │  │   └─ MCP tools in-process:  │   │
                                     │  │      dispatch_task,          │   │
                                     │  │      worker_status           │   │
                                     │  └──────────┬─────────────────┘   │
                                     │             │ spawn               │
                                     │  ┌──────────▼─────────────────┐   │
                                     │  │ Worker Manager              │   │
                                     │  │  └─ CursorAdapter →         │   │
                                     │  │     cursor-agent -p (yolo)  │   │
                                     │  └────────────────────────────┘   │
                                     │  Store: files trong ~/.tbot/       │
                                     └──────────────────────────────────┘
```

Engine là daemon Node.js chạy trên máy dev — nơi duy nhất spawn agent CLI.
UI là web app nói chuyện với engine qua HTTP (CRUD) và WebSocket (stream event).
Mọi client tương lai (desktop shell, mobile/PWA) đều dùng chung API này.

## 4. Data model

Bốn thực thể, lưu file phẳng (không database — dễ đọc, dễ debug, không migration):

```
~/.tbot/
├── projects.json                     # Project[]
├── profiles.json                     # WorkerProfile[]
└── sessions/<sessionId>/
    ├── session.json                  # Session + WorkerSession[] metadata
    ├── orchestrator.jsonl            # transcript orchestrator (mỗi dòng 1 event)
    └── workers/<workerSessionId>.jsonl  # transcript từng worker
```

```ts
interface Project {
  id: string
  name: string                 // "tbot", "scanner"...
  dir: string                  // đường dẫn gốc — cwd cho orchestrator và mọi worker
  defaultProfileIds: string[]  // đội hình pre-tick khi tạo session mới trong project
}

interface WorkerProfile {
  id: string
  name: string                 // "Cursor Explorer"
  harness: 'cursor'            // v1 chỉ cursor; union mở rộng sau
  description: string          // Claude đọc để quyết định giao việc gì
  model?: string               // truyền --model nếu có
}

interface Session {
  id: string
  title: string
  projectId: string            // engine resolve → Project.dir khi spawn
  orchestrator: 'claude'       // v1 cố định
  profileIds: string[]
  claudeSessionId?: string     // bắt từ event init của SDK, dùng để resume
  // running = runner đang xử lý một lượt; idle = không có lượt đang chạy
  // (kể cả khi runner chưa được nạp); failed = runner chết vì lỗi
  status: 'running' | 'idle' | 'failed'
  createdAt: string            // ISO
}

interface WorkerSession {
  id: string
  sessionId: string            // parent
  profileId: string
  cursorChatId?: string        // bắt từ event init của cursor-agent, dùng cho --resume
  status: 'running' | 'idle' | 'failed'   // idle = nhận được follow-up
  createdAt: string
}
```

## 5. Engine

### 5.1 HTTP + WebSocket server

Hono + `ws`, mặc định port **4700**, chỉ bind localhost.

REST:
- `GET/POST/PUT/DELETE /api/projects` — CRUD Project (validate `dir` tồn tại khi tạo/sửa)
- `GET/POST/PUT/DELETE /api/profiles` — CRUD WorkerProfile
- `GET /api/sessions`, `POST /api/sessions` (body: title, projectId, profileIds), `DELETE /api/sessions/:id`
- `POST /api/sessions/:id/messages` (body: text) — đẩy message người dùng vào orchestrator; tự khởi động/resume runner nếu session chưa chạy
- `GET /api/sessions/:id/transcript?scope=orchestrator|worker&workerSessionId=...&after=<seq>` — đọc lại transcript (UI dùng khi mở session cũ hoặc sau khi WS đứt)

WebSocket `/ws?session=<id>` — engine đẩy:
```ts
{ scope: 'orchestrator', event: OrchestratorEvent, seq: number }
{ scope: 'worker', workerSessionId: string, event: WorkerEvent, seq: number }
{ scope: 'status', session?: Session, workerSession?: WorkerSession }
```
Mọi event đều ghi JSONL trước khi broadcast (đĩa là source of truth, WS chỉ là notify).
`seq` là số thứ tự tăng dần **trong từng file transcript** (orchestrator.jsonl hoặc
workers/<id>.jsonl) — UI dùng `after=<seq>` để đọc bù đúng phần hụt của từng scope.

### 5.2 Orchestrator Runner

Mỗi session đang mở = một vòng `query()` của `@anthropic-ai/claude-agent-sdk`:

- **Streaming input mode:** input là AsyncIterable; message mới từ REST được push vào
  queue → hội thoại nhiều lượt trong cùng một process.
- Options: `cwd: <Project.dir>` (resolve từ `session.projectId`), `permissionMode: 'bypassPermissions'`,
  `resume: claudeSessionId` (khi mở lại session), `mcpServers: { tbot: <in-process server> }`,
  `systemPrompt: { type: 'preset', preset: 'claude_code', append: <ORCHESTRATOR BRIEF> }`.
- Bắt `session_id` từ system init message → lưu vào `session.json`.
- Mọi SDK message (assistant text, tool_use, tool_result, result) → map thành
  OrchestratorEvent, ghi JSONL, broadcast WS.

**ORCHESTRATOR BRIEF** (render từ profiles đã gắn):

```
Bạn là orchestrator. Bạn có đội worker sau, giao việc qua tool mcp__tbot__dispatch_task:

- "cursor-explorer": Chuyên explore codebase và trả lời câu hỏi về cấu trúc code...
- "cursor-coder": ...

Nguyên tắc:
- Việc khớp chuyên môn của worker → dispatch thay vì tự làm.
- Giữ worker_session_id trả về; hỏi tiếp cùng ngữ cảnh thì truyền lại nó.
  Việc mới độc lập thì bỏ trống để tạo worker session mới.
- Các việc độc lập nhau: gọi dispatch_task nhiều lần trong cùng một lượt để chạy song song.
- Worker báo lỗi: đọc report, tự quyết retry / tạo session mới / tự làm.
```

### 5.3 MCP dispatch server

In-process qua `createSdkMcpServer` (không cần process riêng). Đúng 2 tools:

- **`dispatch_task({ profile, task, worker_session_id? })`** — blocking.
  - `profile` = **name** của WorkerProfile đúng như liệt kê trong brief (không phải id).
  - Không có `worker_session_id` → tạo WorkerSession mới.
  - Có → resume đúng `cursorChatId` của WorkerSession đó.
  - Trả `{ report: string, worker_session_id: string }` khi worker chạy xong
    (report = phần text kết quả cuối của worker).
  - Claude gọi nhiều tool trong một lượt → nhiều worker chạy song song tự nhiên.
- **`worker_status({ worker_session_id })`** — trạng thái + tail transcript,
  dùng khi cần kiểm tra worker chạy dài.

Set `MCP_TOOL_TIMEOUT` (và `MCP_TIMEOUT`) đủ cao trong env của runner để tool
blocking nhiều phút không bị cắt (xem mục 9 — verify đầu implementation).

### 5.4 Worker adapters

```ts
interface WorkerAdapter {
  run(opts: {
    task: string
    projectDir: string
    resumeChatId?: string
    model?: string
  }): AsyncIterable<WorkerEvent>
}

type WorkerEvent =
  | { kind: 'init'; chatId: string }
  | { kind: 'text'; text: string }
  | { kind: 'tool'; name: string; detail: string }
  | { kind: 'done'; report: string }
  | { kind: 'error'; message: string; tail?: string }
```

**CursorAdapter (v1):** spawn
`cursor-agent -p <task> --output-format stream-json --stream-partial-output --force --trust --workspace <projectDir> [--model <m>] [--resume <chatId>]`,
parse NDJSON từ stdout thành WorkerEvent, bắt `chatId` từ event khởi tạo.
Exit code ≠ 0 hoặc stream đứt → `error` kèm tail stderr/stdout.

Mô hình: **process ngắn hạn, hội thoại dài hạn** — mỗi dispatch là một process `-p`
chạy xong rồi thoát; mạch hội thoại giữ bằng `chatId` + `--resume`.

Timeout mềm mặc định **20 phút**/dispatch: quá hạn → kill process, trả `error`
với partial transcript để Claude tự quyết.

## 6. UI

React + Vite + Tailwind. Ba khu vực:

- **Sidebar trái:** session nhóm theo project (collapse/expand, status dot) + New Session:
  chọn project từ danh sách (hoặc đăng ký project mới ngay tại form — name + dir),
  worker profiles pre-tick theo `defaultProfileIds` của project, chỉnh được trước khi tạo.
- **Khung giữa — chat orchestrator:** markdown streaming; tool call hiển thị chip gọn;
  riêng `dispatch_task` hiển thị card "→ Cursor Explorer: <task>" bấm vào focus panel worker.
- **Panel phải — workers:** mỗi WorkerSession một tab; live transcript auto-scroll
  (text + tool events); badge trạng thái running/idle/failed.
- **Trang cấu hình:** CRUD projects (name, dir, default profiles) + CRUD worker profiles.

WS đứt → tự reconnect, fetch lại phần transcript hụt qua REST (`after=<seq>`).

## 7. Xử lý lỗi

| Tình huống | Hành vi |
|---|---|
| Worker exit lỗi / crash / timeout | `dispatch_task` trả report lỗi + tail output; Claude tự quyết bước tiếp; UI badge đỏ |
| Engine restart | Orchestrator process chết theo; mở lại session → resume bằng `claudeSessionId`; worker đang chạy dở đánh dấu `failed`; transcript nguyên vẹn trên đĩa |
| WS đứt | UI reconnect + đọc bù transcript qua REST |
| CLI không tồn tại / chưa login | Engine kiểm tra `command -v` khi khởi động session, báo lỗi rõ trên UI |
| Project.dir không còn tồn tại | Engine kiểm tra khi khởi động session, báo lỗi rõ trên UI |

## 8. Testing

- **Unit:** parser stream-json của cursor (fixtures ghi từ run thật), renderer
  ORCHESTRATOR BRIEF, store đọc/ghi JSONL.
- **Integration (chủ lực):** script `fake-cursor-agent` giả lập NDJSON output →
  chạy trọn pipeline dispatch → transcript → report, không tốn API, không cần mạng.
  Tương tự có thể fake orchestrator bằng SDK mock ở tầng runner.
- **Smoke test thật:** script end-to-end 1 session với cursor thật, chạy tay.

## 9. Điểm cần verify ngay đầu implementation (không đoán)

1. Schema chính xác của `cursor-agent --output-format stream-json`
   (event nào chứa chatId, format text delta / tool event) — chạy thật 1 lần trong
   scratch dir, ghi fixture.
2. Hành vi timeout của MCP tool in-process trong Claude Agent SDK với tool blocking
   nhiều phút — xác nhận `MCP_TOOL_TIMEOUT` có tác dụng hay SDK không giới hạn.
3. Cách bắt `session_id` để resume qua SDK (`resume` option) hoạt động với
   streaming input mode.

## 10. Cấu trúc repo

pnpm workspace:

```
tbot/
├── packages/
│   ├── shared/    # types dùng chung (WorkerProfile, Session, events...)
│   ├── engine/    # daemon: server, runner, MCP tools, adapters, store
│   └── ui/        # React + Vite + Tailwind
├── docs/superpowers/specs/
└── package.json   # pnpm dev = engine (4700) + Vite dev server
```

## 11. Ngoài scope v1

- Desktop shell (Tauri/Electron) và mobile client — kiến trúc đã sẵn, làm sau.
- Orchestrator khác Claude Code; worker khác Cursor (interface adapter đã chừa sẵn).
- Approval UI cho permissions (đã chọn YOLO).
- Đa người dùng, auth cho engine (chỉ bind localhost).
- Cost tracking, usage dashboard.
