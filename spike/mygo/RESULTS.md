# Spike results — MyGo v0.11.1 five checks (issue #4)

> **Linux — PASS (5/5), 2026-12-08.** User visual verification on the
> development Linux host (Wayland/X11/IME/GPU details to be filled on request).
> **macOS — NOT RUN. Windows — NOT RUN.**

> **CI matrix (2026-12-11) — automated checks only: PASS on macOS/Windows/Linux.**
> The `desktop-spike` workflow (run `48725290651`) passed `go build`, `go vet`,
> headless UI tests, native cross-builds and the Linux Xvfb launch smoke on
> `ubuntu-latest`, `macos-15-intel` and `windows-latest`. **This is not the
> five-check visual verification: the human visual checklist on macOS and
> Windows remains PENDING.** Do not mark checks 1–5 as PASS from CI.

Fill this in while running `spike/mygo` on a real desktop. Do not mark a check
pass from a headless test or a successful build; the five checks are visual and
interactive. Keep `SPIKE.md`'s pass criteria unchanged.

## Environment

| Field | Value |
|---|---|
| Date / operator | 2026-12-08 · user |
| Commit (spike/mygo-4) | `2b64433` (harness commit; PR #34) |
| OS and version | Linux — development host, distribution/version on request |
| Desktop session | Linux — Wayland/X11 details on request |
| GPU and driver | on request |
| IME and version | Chinese IME — engine/version on request |
| Go version | on request |
| MyGo version | v0.11.1 |
| Build command | `GOWORK=off go run .` / `go tool mygo dev` / packaged binary |
| Window size / scale | on request |

## Results

Use **Pass**, **Fail** or **Blocked**, and one line of what you saw. Attach
screenshots or recordings beside this file if useful.

Linux was verified by the user on 2026-12-08 (see the note at the top). The
notes below stay short on purpose: the per-item observations and the
Wayland/X11/IME/GPU details are available on request.

| # | Check | Result | Notes / what was observed |
|---|---|---|---|
| 1 | Chinese IME in multiline field | PASS (Linux) | user-verified 2026-12-08 |
| 1 | Chinese IME in code editor | PASS (Linux) | user-verified 2026-12-08 |
| 1 | Escape cancels composition, one undo per composition | PASS (Linux) | user-verified 2026-12-08 |
| 2 | Drag across columns | PASS (Linux) | user-verified 2026-12-08 |
| 2 | Drag within a column (insert before a card) | PASS (Linux) | user-verified 2026-12-08 |
| 2 | Fast scroll while dragging; counts stay 250 | PASS (Linux) | user-verified 2026-12-08 |
| 3 | 5,000-line diff scrolls smoothly | PASS (Linux) | user-verified 2026-12-08 |
| 3 | Collapse/expand hunks, Next change | PASS (Linux) | user-verified 2026-12-08 |
| 3 | Syntax highlighting and +/- markers | PASS (Linux) | user-verified 2026-12-08 |
| 4 | Streaming Markdown at ~50 tokens/s | PASS (Linux) | user-verified 2026-12-08 |
| 4 | Focused input keeps caret and characters | PASS (Linux) | user-verified 2026-12-08 |
| 4 | Pause/Resume, code fence and table render | PASS (Linux) | user-verified 2026-12-08 |
| 5 | Cmd/Ctrl+V pastes a clipboard image | PASS (Linux) | user-verified 2026-12-08 |
| 5 | Byte count, dimensions and preview shown | PASS (Linux) | user-verified 2026-12-08 |
| 5 | File-picker fallback works | PASS (Linux) | user-verified 2026-12-08 |

## Platform matrix

Add one row per platform actually tested.

| OS | Version | Session | Result (5/5?) | Notes |
|---|---|---|---|---|
| Linux | on request | Wayland/X11 (details on request) | **5/5 PASS** | 2026-12-08 — User visual verification on the development Linux host (Wayland/X11/IME/GPU details to be filled on request) |
| macOS | — | — | PENDING / NOT RUN | CI matrix passed 2026-12-11 (build/vet/headless tests only); human visual checklist still pending |
| Windows | — | — | PENDING / NOT RUN | CI matrix passed 2026-12-11 (build/vet/headless tests only); human visual checklist still pending |

## Build and test log

Paste the output of:

```sh
cd spike/mygo
GOWORK=off gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test ./...
GOWORK=off go build .
GOWORK=off GOOS=windows GOARCH=amd64 go build -o /tmp/spike.exe .
GOWORK=off GOOS=darwin  GOARCH=arm64 go build -o /tmp/spike .
```

Recorded on the development host (2026-12-08), not part of the visual check:

```
gofmt -l .                          clean
go vet ./...                        pass
go test ./...                       ok  .../spike/mygo            0.157s
                                    ok  .../spike/mygo/internal/spike  0.005s
go build .                          pass, 19 MB (linux/amd64)
GOOS=windows GOARCH=amd64           pass, 21 MB
GOOS=darwin  GOARCH=arm64           pass, 18 MB
go tool mygo vet .                  pass
go tool mygo build -platform linux/amd64   pass (binary, .desktop, .deb, .rpm, .tar.gz)
```

## Gaps found

List anything the harness had to approximate, and whether it blocks the
desktop MVP. Cross-check against `SPIKE.md` → "Missing or approximated
capabilities".

| Capability | v0.11.1 behaviour seen | Blocks MVP? | Fallback chosen |
|---|---|---|---|
| | | | |
| | | | |

## Verdict

- [x] All five checks pass on at least one desktop platform.
- [ ] Some checks fail; the fallbacks in `SPIKE.md` are acceptable.
- [ ] The spike is inconclusive; another round is needed.

Summary for `docs/architecture/roadmap.md`:

```
Linux: PASS for all five checks (user visual verification, 2026-12-08,
development Linux host; Wayland/X11/IME/GPU details to be filled on request).
macOS and Windows: NOT RUN — still need a human at a real desktop. Issue #4
stays open. No fallback was needed on Linux.
```
