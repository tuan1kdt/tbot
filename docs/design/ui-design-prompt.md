# Prompt thiết kế UI — tbot Agent Orchestrator

> Paste toàn bộ phần dưới đây cho Claude Design.

---

Hãy thiết kế UI cho **tbot** — web app cá nhân chạy local (mở trong browser, desktop-first) để điều phối các coding agent CLI. Người dùng duy nhất là một developer.

## Mô hình sản phẩm (đọc kỹ — quyết định mọi bố cục)

- Người dùng **chat với orchestrator** (Claude Code) — agent chính của mỗi session.
- Orchestrator **dispatch việc** xuống các **worker** (Cursor agent chạy headless): explore code, viết code, chạy test, audit...
- Mỗi lần dispatch tạo mới hoặc tiếp tục một **worker session**; transcript của worker **stream live** lên UI song song với chat chính.
- Nhiều worker có thể **chạy song song** trong một lượt của orchestrator.
- Session được tổ chức theo **project** (mỗi project trỏ vào một repo trên máy). Mỗi project có sẵn "đội hình" worker profile mặc định.
- Mọi thứ chạy full-auto (YOLO) — **không tồn tại approval dialog** ở bất kỳ đâu.

## Khái niệm dữ liệu (đặt tên đúng các khái niệm này trong UI)

- **Project**: `name`, `dir` (đường dẫn repo), `defaultProfileIds`
- **WorkerProfile**: `name` (vd "Cursor Explorer"), `harness` (vd cursor), `description` (chuyên môn), `model?`
- **Session**: `title`, thuộc một project, `status: running | idle | failed`
- **WorkerSession**: thuộc một session, gắn một profile, `status: running | idle | failed`, có transcript riêng

## Các màn hình cần thiết kế

**1. Layout chính — 3 khu vực:**
- **Sidebar trái:** sessions nhóm theo project (collapse/expand từng project), status dot trên từng session, nút New Session.
- **Khung giữa — chat orchestrator:** text markdown streaming; tool call thường hiển thị dạng chip gọn (thứ cấp, không ồn); riêng dispatch hiển thị thành **dispatch card** nổi bật: "→ Cursor Explorer: *tìm hiểu auth flow*" — bấm card thì focus panel worker tương ứng. Composer input ở đáy (Enter gửi).
- **Panel phải — workers:** mỗi worker session một tab; live transcript auto-scroll; phân biệt rõ text của agent (chính) vs tool events (gọn, mờ hơn, monospace); badge trạng thái trên tab.

**2. New Session** (bạn quyết modal hay view riêng): chọn project từ danh sách hoặc đăng ký project mới ngay tại chỗ (name + dir); worker profiles được pre-tick theo default của project, chỉnh được trước khi tạo.

**3. Trang cấu hình:** CRUD projects (name, dir, default profiles) và CRUD worker profiles (name, harness, description, model).

**4. Empty states:** chưa có project nào (first-run), session mới chưa có message, panel phải khi chưa có worker nào.

## Trạng thái & tương tác phải cover

- Status 3 mức: `running` / `idle` / `failed` — dot + badge, phải phân biệt được từ xa.
- Streaming: text đang gõ dần ở cả chat chính lẫn worker transcript.
- Dispatch card 3 trạng thái: đang chạy (spinner + thời gian trôi), xong (tóm tắt report, bấm xem worker), lỗi (đỏ, mở được tail log).
- 2+ worker chạy song song: tab nào đang chạy phải thấy ngay (pulse/indicator).
- Banner "reconnecting…" khi WebSocket đứt.
- Follow-up vào worker cũ vs worker mới: trong transcript worker, ngăn cách rõ các lượt dispatch nối tiếp nhau.

## Hướng thẩm mỹ

- Developer tool: mật độ thông tin cao nhưng bình tĩnh, không trang trí thừa — tinh thần Linear / Warp / Zed.
- **Dark theme mặc định** (light làm sau, không cần thiết kế).
- Monospace cho transcript worker + tool events; sans-serif cho chat và UI chrome.
- Desktop-first (≥1280px), nhưng bố cục nên co giãn được (panel phải collapse) vì sau này sẽ có mobile client.
- UI copy tiếng Anh.

## Dữ liệu giả cho mockup (dùng đúng kịch bản hero này)

Project "tbot" (`~/tbot`), session "Auth flow investigation" đang running. Trong chat: người dùng hỏi "tìm hiểu auth flow của repo này", orchestrator dispatch 2 việc song song — "Cursor Explorer: map the auth modules" (đã xong, có report) và "Cursor Explorer: trace login endpoint" (đang chạy). Panel phải mở 2 tab tương ứng. Thêm 1 session cũ "Fix flaky tests" (idle) và project thứ hai "scanner" (collapsed) để sidebar có chiều sâu.

## Deliverables

1. **Direction ngắn:** concept một đoạn + design tokens (palette dark, type scale, spacing, radius).
2. **Mockup HTML tĩnh** (một file, được phép dùng Tailwind CDN, không JS framework) cho: layout chính với dữ liệu giả ở trên, New Session, trang cấu hình, và các empty states.
3. **Ghi chú interaction states:** hover/active/streaming/failed cho các thành phần chính.

Ràng buộc: không dùng component library nặng; mọi thứ phải map thẳng sang React + Tailwind khi implement thật.
