# Spike results — MyGo v0.11.1 five checks (issue #4)

Fill this in while running `spike/mygo` on a real desktop. Do not mark a check
pass from a headless test or a successful build; the five checks are visual and
interactive. Keep `SPIKE.md`'s pass criteria unchanged.

## Environment

| Field | Value |
|---|---|
| Date / operator | |
| Commit (spike/mygo-4) | |
| OS and version | |
| Desktop session | Wayland / X11 / macOS / Windows |
| GPU and driver | |
| IME and version | (e.g. fcitx5 5.1.9 + pinyin, ibus-libpinyin, macOS 简体拼音, 微软拼音) |
| Go version | `go version` |
| MyGo version | v0.11.1 |
| Build command | `GOWORK=off go run .` / `go tool mygo dev` / packaged binary |
| Window size / scale | |

## Results

Use **Pass**, **Fail** or **Blocked**, and one line of what you saw. Attach
screenshots or recordings beside this file if useful.

| # | Check | Result | Notes / what was observed |
|---|---|---|---|
| 1 | Chinese IME in multiline field | | |
| 1 | Chinese IME in code editor | | |
| 1 | Escape cancels composition, one undo per composition | | |
| 2 | Drag across columns | | |
| 2 | Drag within a column (insert before a card) | | |
| 2 | Fast scroll while dragging; counts stay 250 | | |
| 3 | 5,000-line diff scrolls smoothly | | |
| 3 | Collapse/expand hunks, Next change | | |
| 3 | Syntax highlighting and +/- markers | | |
| 4 | Streaming Markdown at ~50 tokens/s | | |
| 4 | Focused input keeps caret and characters | | |
| 4 | Pause/Resume, code fence and table render | | |
| 5 | Cmd/Ctrl+V pastes a clipboard image | | |
| 5 | Byte count, dimensions and preview shown | | |
| 5 | File-picker fallback works | | |

## Platform matrix

Add one row per platform actually tested.

| OS | Version | Session | Result (5/5?) | Notes |
|---|---|---|---|---|
| | | | | |
| | | | | |
| | | | | |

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

```
(paste here)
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

- [ ] All five checks pass on at least one desktop platform.
- [ ] Some checks fail; the fallbacks in `SPIKE.md` are acceptable.
- [ ] The spike is inconclusive; another round is needed.

Summary for `docs/architecture/roadmap.md`:

```
(paste the one-paragraph conclusion here)
```
